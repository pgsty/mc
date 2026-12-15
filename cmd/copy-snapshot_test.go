// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// Replace the source after planning. The bytes, metadata, deletion guard
// and both receipts must all describe the GET, including a zero-byte GET.
func TestCopyStreamSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, old, body string
		args            []string
		peer            bool
	}{
		{"metadata", "old", "abcdefgh", []string{"cp"}, false},
		{"empty grows", "", "abcdefgh", []string{"mv"}, false},
		{"shrinks", "abcdefgh", "x", []string{"cp"}, true},
		{"becomes empty", "old", "", []string{"mv"}, true},
		{"same size", "old", "new", []string{"mv"}, true},
		{"mirror preserve", "old", "abcdefgh", []string{"mirror", "--preserve"}, false},
		{"mirror older peer", "", "abcdefgh", []string{"mirror"}, false},
		{"mirror cross alias", "abcdefgh", "new", []string{"mirror"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.name == "mirror preserve" {
				t.Skip("--preserve is not supported on Windows")
			}
			mirror := tc.args[0] == "mirror"
			meta := !tc.peer && tc.name != "mirror older peer"
			var mu sync.Mutex
			var gets, puts, deletes int
			body := tc.old
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path, q := r.URL.Path, r.URL.Query()
				switch {
				case q.Has("object-lock"):
					fmt.Fprint(w, "<ObjectLockConfiguration/>")
				case r.Method == "HEAD" && (path == "/source/" || path == "/target/"):
				case q.Has("list-type"):
					fmt.Fprint(w, "<ListBucketResult>")
					if path == "/source/" {
						fmt.Fprintf(w, "<Contents><Key>doc</Key><LastModified>2026-01-01T00:00:00Z</LastModified><ETag>old</ETag><Size>%d</Size></Contents>", len(tc.old))
						body = tc.body
					}
					fmt.Fprint(w, "</ListBucketResult>")
				case r.Method == "HEAD" && path == "/target/doc":
					if meta {
						w.Header().Set("X-Silo-Copy-If-None-Match", "*")
					}
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					w.WriteHeader(http.StatusNotFound)
				case path == "/source/doc" && (r.Method == "HEAD" || r.Method == "GET"):
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Type", "text/plain")
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					w.Header().Set("ETag", `"actual"`)
					if body == tc.old {
						w.Header().Set("ETag", `"old"`)
					}
					if meta {
						w.Header().Set("X-Amz-Meta-Content-Type", "note")
					}
					w.Header().Set("X-Amz-Meta-Revision", "rev-"+body)
					if r.Method == "GET" {
						gets++
						io.WriteString(w, body)
					}
					body = tc.body
				case r.Method == "PUT" && path == "/target/doc":
					puts++
					if r.Header.Get("X-Amz-Copy-Source") != "" || (r.Header.Get("If-None-Match") == "*") != mirror {
						t.Errorf("wrong publish method or destination condition: %v", r.Header)
					}
					var input io.Reader = r.Body
					if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
						input = httputil.NewChunkedReader(input)
					}
					data, err := io.ReadAll(input)
					if err != nil || string(data) != tc.body || r.Header.Get("X-Amz-Meta-Revision") != "rev-"+tc.body {
						t.Errorf("body=%q err=%v metadata=%v", data, err, r.Header)
					}
					if meta && (r.Header.Get("X-Amz-Meta-Content-Type") != "note" || r.Header.Get("Content-Type") != "text/plain") {
						t.Error("lost conflicting user metadata")
					}
					w.Header().Set("ETag", `"written"`)
				case r.Method == "DELETE" && path == "/source/doc" && r.URL.RawQuery == "":
					deletes++
					if r.Header.Get("If-Match") != `"actual"` || puts != 1 || !strings.Contains(r.Header.Get("Authorization"), "if-match") {
						t.Error("delete did not use signed GET identity")
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			src, dst := "b4/source/doc", "b4/target/"
			if mirror {
				src = "b4/source/"
			}
			if tc.peer {
				dst = "peer/target/"
			}
			env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://access:secret@" + strings.TrimPrefix(srv.URL, "http://")}
			args := append([]string{"--json"}, tc.args...)
			r := runCLI(t, srv.URL, env, append(args, src, dst)...)
			mu.Lock()
			defer mu.Unlock()
			if r.exitCode != 0 || gets != 1 || puts != 1 || (deletes == 1) != (tc.args[0] == "mv") {
				t.Fatalf("exit=%d GET=%d PUT=%d DELETE=%d %s %s", r.exitCode, gets, puts, deletes, r.stdout, r.stderr)
			}
			var msg copyMessage
			var stat accountStat
			dec := json.NewDecoder(bytes.NewReader(r.stdout))
			size := int64(len(tc.body))
			if dec.Decode(&msg) != nil || dec.Decode(&stat) != nil || msg.Status != "success" || stat.Status != "success" ||
				msg.Size != size || msg.TotalSize != size || msg.TotalCount != 1 || stat.Total != size || stat.Transferred != size {
				t.Fatalf("receipts for %d bytes: %s", size, r.stdout)
			}
		})
	}
}

// Replacing a version with the same ETag requires a current-key stat.
// Replacing it after that stat requires an atomic condition on DELETE.
func TestMoveSourceGuard(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		stream, versioned     bool
		wantPuts, wantDeletes int
	}{
		{"same length replacement", true, false, 1, 0},
		{"metadata replacement", false, false, 1, 0},
		{"new version same ETag", true, true, 1, 0},
		{"source disappeared", false, true, 1, 0},
		{"at delete", true, false, 1, 1},
		{"gone at delete", false, false, 1, 1},
		{"at copy", false, false, 1, 0},
		{"no ETag", true, false, 0, 0},
		{"wildcard", false, false, 0, 0},
		{"unknown length", true, false, 0, 0},
		{"partial response", true, false, 0, 0},
		{"wrong version", true, true, 0, 0},
		{"missing version", true, true, 0, 0},
		{"upload denied", true, false, 1, 0},
		{"versioned success", false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var puts, deletes int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path := r.URL.Path
				switch {
				case r.URL.Query().Has("object-lock"):
					fmt.Fprint(w, "<ObjectLockConfiguration/>")
				case r.Method == "HEAD" && path == "/target/":
				case path == "/source/doc" && (r.Method == "GET" || r.Method == "HEAD"):
					if (r.Method == "GET" && tc.versioned) != (r.URL.Query().Get("versionId") == "v1") ||
						r.Method == "HEAD" && r.URL.RawQuery != "" {
						t.Errorf("unexpected version selector: %s %s", r.Method, r.URL)
					}
					w.Header().Set("Content-Type", "text/plain")
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "3")
					w.Header().Set("ETag", `"original"`)
					if tc.versioned {
						w.Header().Set("X-Amz-Version-Id", "v1")
					}
					if tc.name == "wildcard" {
						w.Header().Set("ETag", `"*"`)
					}
					if puts > 0 {
						switch tc.name {
						case "same length replacement":
							w.Header().Set("ETag", `"changed"`)
						case "new version same ETag":
							w.Header().Set("X-Amz-Version-Id", "v2")
						case "metadata replacement":
							w.Header().Set("X-Amz-Meta-New", "yes")
						case "source disappeared":
							w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
							w.WriteHeader(http.StatusNotFound)
						}
					}
					if r.Method == "GET" {
						switch tc.name {
						case "wrong version":
							w.Header().Set("X-Amz-Version-Id", "v2")
						case "missing version":
							w.Header().Del("X-Amz-Version-Id")
						case "no ETag":
							w.Header().Del("ETag")
						case "unknown length":
							w.Header().Del("Content-Length")
							w.(http.Flusher).Flush()
						case "partial response":
							w.Header().Set("Content-Range", "bytes 0-2/8")
							w.WriteHeader(http.StatusPartialContent)
						}
						io.WriteString(w, "abc")
					}
				case r.Method == "PUT" && path == "/target/doc":
					puts++
					io.Copy(io.Discard, r.Body)
					if tc.stream {
						if tc.name == "upload denied" {
							w.WriteHeader(http.StatusForbidden)
							fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
						}
						return
					}
					if r.Header.Get("X-Amz-Copy-Source-If-Match") != `"original"` ||
						strings.HasSuffix(r.Header.Get("X-Amz-Copy-Source"), "?versionId=v1") != tc.versioned {
						t.Errorf("wrong COPY selector: %v", r.Header)
					}
					if tc.name == "at copy" {
						w.WriteHeader(http.StatusPreconditionFailed)
						fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					fmt.Fprint(w, "<CopyObjectResult><ETag>copied</ETag></CopyObjectResult>")
				case r.Method == "DELETE" && path == "/source/doc" && r.URL.RawQuery == "":
					deletes++
					if r.Header.Get("If-Match") != `"original"` || puts != 1 {
						t.Errorf("wrong deletion condition: %v", r.Header)
					}
					switch tc.name {
					case "at delete":
						w.WriteHeader(http.StatusPreconditionFailed)
						fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
					case "gone at delete":
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
					default:
						w.WriteHeader(http.StatusNoContent)
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			dst := "b4/target/"
			if tc.stream {
				dst = "peer/target/"
			}
			env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://access:secret@" + strings.TrimPrefix(srv.URL, "http://")}
			r := runCLI(t, srv.URL, env, "--json", "mv", "b4/source/doc", dst)
			mu.Lock()
			defer mu.Unlock()
			wantSuccess := tc.name == "versioned success"
			if puts != tc.wantPuts || deletes != tc.wantDeletes || (r.exitCode == 0) != wantSuccess ||
				bytes.Contains(r.stdout, []byte(`"status":"success"`)) != wantSuccess ||
				bytes.Contains(r.stdout, []byte(`"status":"error"`)) == wantSuccess {
				t.Fatalf("exit=%d puts=%d deletes=%d stdout=%s stderr=%s", r.exitCode, puts, deletes, r.stdout, r.stderr)
			}
		})
	}
}

func TestMoveLocalSourceChangedDuringUpload(t *testing.T) {
	dir := t.TempDir()
	src, next := filepath.Join(dir, "original"), filepath.Join(dir, "next")
	if err := os.WriteFile(src, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "new"
	if runtime.GOOS == "windows" {
		// Windows disallows replacing the open source. A concurrent writer
		// can still change it, even on filesystems with coarse timestamps.
		want = "new content"
	} else if err := os.WriteFile(next, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("object-lock"):
			fmt.Fprint(w, "<ObjectLockConfiguration/>")
		case r.Method == "HEAD" && r.URL.Path == "/target/":
		case r.Method == "PUT" && r.URL.Path == "/target/original":
			io.Copy(io.Discard, r.Body)
			var err error
			if runtime.GOOS == "windows" {
				err = os.WriteFile(src, []byte(want), 0o600)
			} else {
				err = os.Rename(next, src)
			}
			if err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	r := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, "--json", "mv", src, "b4/target/")
	if data, err := os.ReadFile(src); r.exitCode != 1 || err != nil || string(data) != want || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
		t.Fatalf("exit=%d source=%q err=%v stdout=%s stderr=%s", r.exitCode, data, err, r.stdout, r.stderr)
	}
}

func TestMirrorTransferFailed(t *testing.T) {
	for _, fail := range []string{"source disappeared", "target bucket disappeared", "write rejected"} {
		t.Run(fail, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "HEAD" && (r.URL.Path == "/source/" || r.URL.Path == "/target/"):
				case r.URL.Query().Has("list-type"):
					fmt.Fprint(w, "<ListBucketResult>")
					if r.URL.Path == "/source/" {
						fmt.Fprint(w, "<Contents><Key>doc</Key><Size>3</Size></Contents>")
					}
					fmt.Fprint(w, "</ListBucketResult>")
				case r.Method == "HEAD" && r.URL.Path == "/target/doc":
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					w.WriteHeader(http.StatusNotFound)
				case r.Method == "GET" && r.URL.Path == "/source/doc":
					if fail == "source disappeared" {
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
						return
					}
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					io.WriteString(w, "abc")
				case r.Method == "PUT" && r.URL.Path == "/target/doc":
					io.Copy(io.Discard, r.Body)
					if fail == "write rejected" {
						w.WriteHeader(http.StatusMethodNotAllowed)
						fmt.Fprint(w, "<Error><Code>MethodNotAllowed</Code></Error>")
					} else {
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, "<Error><Code>NoSuchBucket</Code></Error>")
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			r := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--summary", "b4/source/", "b4/target/")
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(`"status":"error"`)) || !bytes.Contains(r.stdout, []byte(`"status":"failure"`)) ||
				!bytes.Contains(r.stdout, []byte(`"transferred":0`)) || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
				t.Fatalf("failed mirror: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestCopyShortRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "HEAD" && r.URL.Path == "/source/doc", r.Method == "GET" && r.URL.Path == "/source/doc":
			w.Header().Set("Content-Length", "8")
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("ETag", `"original"`)
			if r.Method == "GET" {
				io.WriteString(w, "abc")
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	dst := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(dst, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, "--json", "mv", "b4/source/doc", dst)
	if data, err := os.ReadFile(dst); err != nil || string(data) != "keep" || r.exitCode != 1 || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
		t.Fatalf("dst=%q err=%v exit=%d stdout=%s stderr=%s", data, err, r.exitCode, r.stdout, r.stderr)
	}
}

func TestCopyMultipartSourceGuard(t *testing.T) {
	// A changed source at the SDK's second HEAD must never cause
	// completion with a partial or mixed body.
	for _, size := range []int64{0, 64<<20 - 1, 64<<20 + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var mu sync.Mutex
			var heads, parts, aborts int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				q := r.URL.Query()
				switch {
				case q.Has("object-lock"):
					io.WriteString(w, "<ObjectLockConfiguration/>")
				case r.Method == "HEAD" && r.URL.Path == "/target/":
				case r.Method == "HEAD" && r.URL.Path == "/source/doc":
					heads++
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", fmt.Sprint(64<<20))
					w.Header().Set("ETag", `"original"`)
					if heads > 1 {
						w.Header().Set("Content-Length", fmt.Sprint(size))
						w.Header().Set("ETag", `"changed"`)
					}
				case r.Method == "POST" && q.Has("uploads"):
					fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>mine</UploadId></InitiateMultipartUploadResult>")
				case r.Method == "PUT" && q.Has("partNumber"):
					parts++
					if r.Header.Get("X-Amz-Copy-Source-If-Match") != `"original"` || r.Header.Get("X-Amz-Copy-Source-Range") != "bytes=0-67108863" {
						t.Errorf("unbound copy range: %v", r.Header)
					}
					w.WriteHeader(http.StatusPreconditionFailed)
					fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
				case r.Method == "DELETE" && r.URL.Path == "/target/doc" && q.Get("uploadId") == "mine":
					aborts++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			r := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, "--json", "mv", "b4/source/doc", "b4/target/")
			mu.Lock()
			defer mu.Unlock()
			if r.exitCode != 1 || heads != 2 || (parts == 1) != (size > 64<<20) || (aborts > 0) != (parts > 0) || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
				t.Fatalf("exit=%d heads=%d parts=%d aborts=%d stdout=%s stderr=%s", r.exitCode, heads, parts, aborts, r.stdout, r.stderr)
			}
		})
	}
}

func TestMirrorPreserveDirectorySize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--preserve is not supported on Windows")
	}
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "", nil, "--json", "mirror", "--preserve", src, dst)
	if info, err := os.Stat(filepath.Join(dst, "empty")); err != nil || !info.IsDir() || r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(`"size":0`)) {
		t.Fatalf("empty directory: %v, exit=%d stdout=%s stderr=%s", err, r.exitCode, r.stdout, r.stderr)
	}
}

// Site-wide reconciliation may report historical versions and buckets
// before starting object workers. Removals count as actions, never bytes.
func TestMirrorCompletedTotals(t *testing.T) {
	status := NewQuietStatus(http.NoBody).(*QuietStatus)
	status.SetCounts(3)
	out := captureCommandJSON(t, func() {
		status.recordCopy(mirrorMessage{Source: "failed", Size: 12}, false, true)
		status.recordCopy(mirrorMessage{Source: "first", Size: 8}, true, true)
		status.PrintMsg(mirrorMessage{Target: "removed", TotalCount: 12, TotalSize: 19})
		status.recordCopy(mirrorMessage{Source: "second", Size: 2}, true, true)
		status.Finish()
	})
	dec := json.NewDecoder(strings.NewReader(out))
	for i, size := range []int64{8, 8, 10} {
		var msg mirrorMessage
		if err := dec.Decode(&msg); err != nil || msg.TotalCount != int64(i+4) || msg.TotalSize != size {
			t.Fatalf("unexpected action at %d: %v %s", i, err, out)
		}
	}
	var stat accountStat
	if err := dec.Decode(&stat); err != nil || stat.Total != 10 || stat.Transferred != 10 {
		t.Fatalf("unexpected summary: %v %s", err, out)
	}
}

func TestMoveLocalSymlink(t *testing.T) {
	dir := t.TempDir()
	file, link, target := filepath.Join(dir, "file"), filepath.Join(dir, "link"), filepath.Join(dir, "target")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	r := runCLI(t, "", nil, "--json", "mv", link, target)
	if _, err := os.Lstat(link); !os.IsNotExist(err) || r.exitCode != 0 {
		t.Fatalf("link stat=%v exit=%d stdout=%s stderr=%s", err, r.exitCode, r.stdout, r.stderr)
	}
	for _, name := range []string{file, target} {
		if data, err := os.ReadFile(name); err != nil || string(data) != "data" {
			t.Fatalf("file %s data=%q err=%v", name, data, err)
		}
	}
}

// A recursive move may schedule the regular file well before the symlinks
// which still need to open it. Both links must remain readable until then.
func TestMoveSiblingLinks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	payload := bytes.Repeat([]byte("QA.book\n"), 256<<10)
	if err := os.WriteFile(filepath.Join(src, "a"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"z": "a", "y": "z"} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	r := runCLI(t, "", nil, "--json", "mv", "-r", src+string(filepath.Separator), dst)
	if remaining, err := os.ReadDir(src); err != nil || len(remaining) != 0 || r.exitCode != 0 {
		t.Fatalf("remaining=%v err=%v exit=%d stdout=%s stderr=%s", remaining, err, r.exitCode, r.stdout, r.stderr)
	}
	dec := json.NewDecoder(bytes.NewReader(r.stdout))
	for i, name := range []string{"a", "y", "z"} {
		if data, err := os.ReadFile(filepath.Join(dst, name)); err != nil || !bytes.Equal(data, payload) {
			t.Fatalf("target %s size=%d err=%v", name, len(data), err)
		}
		var msg copyMessage
		if err := dec.Decode(&msg); err != nil || msg.Status != "success" || msg.TotalCount != int64(i+1) || msg.TotalSize != int64((i+1)*len(payload)) {
			t.Fatalf("receipt %d err=%v output=%s", i+1, err, r.stdout)
		}
	}
}

func TestCopyVersionIdentity(t *testing.T) {
	const version = "950f925b-144f-49bb-9ad9-4db5644a1f27"
	for _, tc := range []struct {
		request, response string
		same              bool
	}{
		{strings.ToUpper(version), version, true},
		{version, "950f925b-144f-49bb-9ad9-4db5644a1f28", false},
		{"opaque", "opaque", true},
		{"Opaque", "opaque", false},
		{strings.Repeat("Z", 36), strings.Repeat("z", 36), false},
		{"null", "NULL", false},
	} {
		if sameObjectVersion(tc.request, tc.response) != tc.same {
			t.Errorf("wrong version comparison for %q and %q", tc.request, tc.response)
		}
	}
}

// --summary suppresses both the completed copy and the subsequent removal.
func TestMirrorSummaryWithRemoval(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, file := range []string{filepath.Join(src, "doc"), filepath.Join(dst, "obsolete")} {
		if err := os.WriteFile(file, []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := runCLI(t, "", nil, "--json", "mirror", "--summary", "--remove", "--max-workers", "1", src, dst)
	var stat accountStat
	if err := json.Unmarshal(r.stdout, &stat); err != nil || r.exitCode != 0 || stat.Status != "success" || stat.Total != 3 || stat.Transferred != 3 {
		t.Fatalf("summary err=%v exit=%d stdout=%s stderr=%s", err, r.exitCode, r.stdout, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(dst, "obsolete")); !os.IsNotExist(err) {
		t.Fatalf("obsolete entry still present: %v", err)
	}
}

func TestMoveKnownFileWithoutListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix directory permissions")
	}
	dir, dst := t.TempDir(), t.TempDir()
	source := filepath.Join(dir, "book")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	r := runCLI(t, "", nil, "--json", "mv", source, dst)
	if _, err := os.Lstat(source); !os.IsNotExist(err) || r.exitCode != 0 {
		t.Fatalf("source stat=%v exit=%d stdout=%s stderr=%s", err, r.exitCode, r.stdout, r.stderr)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "book")); err != nil || string(data) != "data" {
		t.Fatalf("target data=%q err=%v", data, err)
	}
}
