// Copyright (c) 2026 PGSTY
//
// This file is part of PGSTY SILO mcli
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStatRewindVersions(t *testing.T) {
	const (
		at         = "--rewind=2026-01-03T00:00:00Z"
		latest     = `<Version><Key>key</Key><VersionId>latest</VersionId><LastModified>2026-01-04T00:00:00Z</LastModified><Size>9</Size></Version>`
		second     = `<Version><Key>key</Key><VersionId>new</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified><Size>2</Size></Version>`
		first      = `<Version><Key>key</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>5</Size></Version>`
		versions   = second + first
		deleted    = `<DeleteMarker><Key>key</Key><VersionId>deleted</VersionId><IsLatest>true</IsLatest><LastModified>2026-01-03T00:00:00Z</LastModified></DeleteMarker>`
		prior      = `<DeleteMarker><Key>key</Key><VersionId>prior</VersionId><LastModified>2026-01-01T12:00:00.123Z</LastModified></DeleteMarker>`
		dirDeleted = `<DeleteMarker><Key>dir/sub/</Key><VersionId>gone</VersionId><IsLatest>true</IsLatest><LastModified>2026-01-02T00:00:00Z</LastModified></DeleteMarker>`
		dirVersion = `<Version><Key>dir/sub/</Key><VersionId>null</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>0</Size></Version>`
		slash      = `<Version><Key>sub/</Key><VersionId>null</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>0</Size></Version>`
	)
	type row struct {
		key, id, name string
		size          int64
		rev           string
		deletedAt     string
	}
	newer := row{key: "key", id: "new", size: 2, rev: "second"}
	older := row{key: "key", id: "old", size: 5, rev: "first"}
	folder := row{key: "sub/", id: "null", rev: "initial"}
	marker := row{key: "key", id: "deleted", deletedAt: "2026-01-03T00:00:00Z"}
	previous := row{key: "key", id: "prior", deletedAt: "2026-01-01T12:00:00.123Z"}
	dirMarker := row{key: "dir/sub/", id: "gone", deletedAt: "2026-01-02T00:00:00Z"}

	for _, tc := range []struct {
		name            string
		flags           []string
		target, listing string
		want            []row
	}{
		{"latest marker", []string{"--versions"}, "key", deleted + versions, []row{marker, newer, older}},
		{"marker before cutoff", []string{"--versions", at}, "key", deleted + second + prior + first, []row{newer, previous, older}},
		{"recursive slash marker", []string{"--versions", "--recursive"}, "", dirDeleted + slash, []row{dirMarker, folder}},
		{"exact slash marker", []string{"--versions"}, "dir/sub/", dirDeleted + dirVersion, []row{
			{key: "dir/sub/", name: "sub/", id: dirMarker.id, deletedAt: dirMarker.deletedAt},
			{key: "dir/sub/", name: "sub/", id: folder.id, rev: folder.rev},
		}},
		{"all before cutoff", []string{"--versions", at}, "key", latest + versions, []row{newer, older}},
		{"all as of now", []string{"--versions", "--rewind", "0s"}, "key", versions, []row{newer, older}},
		{"rewind only", []string{at}, "key", latest + versions, []row{newer}},
		{"exact rewind", []string{"--no-list", at}, "key", latest + versions, []row{newer}},
		{"exact slash rewind", []string{"--no-list", at}, "sub/", slash, []row{folder}},
		{"listed slash rewind", []string{at}, "sub/", slash, []row{folder}},
		{"versions only", []string{"--versions"}, "key", versions, []row{newer, older}},
		{"recursive", []string{"--recursive", at}, "", latest + versions + slash, []row{newer, folder}},
		{"recursive versions", []string{"--recursive", "--versions", at}, "", latest + versions + slash, []row{newer, older, folder}},
		{"explicit", []string{"--version-id=old"}, "key", "", []row{older}},
		{"explicit trailing slash", []string{"--version-id=null"}, "sub/", "", []row{folder}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wantHeads []row
			for _, v := range tc.want {
				if v.deletedAt == "" {
					wantHeads = append(wantHeads, v)
				}
			}
			var lists, heads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && q.Has("versions") && q.Get("prefix") == tc.target:
					lists.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					_, _ = fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.listing)
				case r.Method == http.MethodHead:
					i := int(heads.Add(1)) - 1
					if i >= len(wantHeads) || r.URL.Path != "/bucket/"+wantHeads[i].key || q.Get("versionId") != wantHeads[i].id {
						t.Errorf("unexpected HEAD %s", r.URL)
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					v := wantHeads[i]
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", strconv.FormatInt(v.size, 10))
					w.Header().Set("X-Amz-Meta-Rev", v.rev)
					w.Header().Set("X-Amz-Version-Id", v.id)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			args := append([]string{"--json", "stat"}, tc.flags...)
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/"+tc.target)...)
			var wantLists int32
			if tc.listing != "" {
				wantLists = 1
			}
			if result.exitCode != 0 || lists.Load() != wantLists || int(heads.Load()) != len(wantHeads) {
				t.Fatalf("exit=%d lists=%d heads=%d, want 0/%d/%d; stdout=%s stderr=%s", result.exitCode, lists.Load(), heads.Load(), wantLists, len(wantHeads), result.stdout, result.stderr)
			}
			dec := json.NewDecoder(bytes.NewReader(result.stdout))
			for _, want := range tc.want {
				var msg statMessage
				if err := dec.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				if msg.Status != "success" || msg.VersionID != want.id || msg.DeleteMarker != (want.deletedAt != "") {
					t.Fatalf("want %+v, got %s", want, result.stdout)
				}
				name := want.name
				if name == "" {
					name = want.key
				}
				if msg.Key != name {
					t.Fatalf("want listed name %q, got %s", name, result.stdout)
				}
				if msg.DeleteMarker {
					if msg.Date.UTC().Format(time.RFC3339Nano) != want.deletedAt {
						t.Fatalf("want %+v, got %s", want, result.stdout)
					}
				} else if msg.Size != want.size || msg.Metadata["X-Amz-Meta-Rev"] != want.rev {
					t.Fatalf("want %+v, got %s", want, result.stdout)
				}
			}
			if err := dec.Decode(new(statMessage)); err != io.EOF {
				t.Fatalf("unexpected extra output: %s", result.stdout)
			}
		})
	}
}

func TestStatRewindMissingVersionID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !r.URL.Query().Has("versions") || r.URL.Query().Get("prefix") != "key" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, `<ListVersionsResult>
<Version><Key>key</Key><VersionId>latest</VersionId><LastModified>2026-01-04T00:00:00Z</LastModified><Size>9</Size></Version>
<Version><Key>key</Key><LastModified>2026-01-01T00:00:00Z</LastModified><Size>5</Size></Version>
</ListVersionsResult>`)
	}))
	defer server.Close()

	result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "stat", "--rewind=2026-01-03T00:00:00Z", "b4/bucket/key")
	var msg statMessage
	if err := json.Unmarshal(result.stdout, &msg); err != nil || result.exitCode != 0 || msg.VersionID != "" || msg.Size != 5 {
		t.Fatalf("exit=%d err=%v stdout=%s stderr=%s", result.exitCode, err, result.stdout, result.stderr)
	}
}

func TestStatDeleteMarkerErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodGet && q.Has("versions") && q.Get("prefix") == "key":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<ListVersionsResult>
<DeleteMarker><Key>key</Key><VersionId>gone</VersionId><IsLatest>true</IsLatest><LastModified>2026-01-02T00:00:00Z</LastModified></DeleteMarker>
<Version><Key>key</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>
</ListVersionsResult>`)
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/key" && q.Get("versionId") == "old":
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	env := []string{"MC_REGION=us-east-1"}
	result := runCLI(t, server.URL, env, "stat", "--rewind=2026-01-03T00:00:00Z", "b4/bucket/key")
	if result.exitCode != 1 || len(result.stdout) != 0 || !bytes.Contains(result.stderr, []byte("Object did not exist at")) {
		t.Fatalf("rewind: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	result = runCLI(t, server.URL, env, "stat", "--versions", "b4/bucket/key")
	if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte("gone (delete-marker)")) || !bytes.Contains(result.stderr, []byte("Insufficient permissions")) {
		t.Fatalf("versions: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
}

// All exact historical consumers must agree on identity before reading
// a body, reporting a match, or sending a tagging request.
func TestExactRewindSelection(t *testing.T) {
	const (
		at      = "--rewind=2026-01-03T00:00:00Z"
		future  = "<Version><Key>key</Key><VersionId>future</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified></Version>"
		marker  = "<DeleteMarker><Key>key</Key><VersionId>gone</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified></DeleteMarker>"
		body    = "<Version><Key>key</Key><VersionId>null</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>4</Size></Version>"
		sibling = "<Version><Key>key.old</Key><VersionId>other</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>"
	)
	for _, tc := range []struct {
		name, listing string
		found         bool
	}{
		{"future", future + sibling, false},
		{"deleted", future + marker + body + sibling, false},
		{"missing ID", strings.Replace(body, "<VersionId>null</VersionId>", "", 1), false},
		{"missing marker time", strings.Replace(marker, "<LastModified>2026-01-02T00:00:00Z</LastModified>", "", 1) + body, false},
		{"live", future + body + sibling, true},
	} {
		for _, op := range []string{"head", "cat", "stat --no-list", "tag list", "tag set", "tag remove", "cp"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				var lists, actions atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					if r.Method == http.MethodGet && q.Has("versions") && q.Get("prefix") == "key" {
						lists.Add(1)
						w.Header().Set("Content-Type", "application/xml")
						fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.listing)
						return
					}
					actions.Add(1)
					if !tc.found || r.URL.Path != "/bucket/key" || q.Get("versionId") != "null" {
						t.Errorf("unexpected %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if q.Has("tagging") {
						switch r.Method {
						case http.MethodGet:
							w.Header().Set("Content-Type", "application/xml")
							io.WriteString(w, "<Tagging><TagSet><Tag><Key>v</Key><Value>old</Value></Tag></TagSet></Tagging>")
						case http.MethodDelete:
							w.WriteHeader(http.StatusNoContent)
						}
						return
					}
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("X-Amz-Version-Id", "null")
					w.Header().Set("Content-Length", "4")
					if r.Method == http.MethodGet {
						io.WriteString(w, "old\n")
					}
				}))
				defer server.Close()
				args := append(strings.Fields(op), at, "b4/bucket/key")
				if op == "tag set" {
					args = append(args, "v=old")
				}
				if op == "cp" {
					// Windows does not auto-disable progress on redirected stdout.
					args = append([]string{"--quiet"}, args...)
					args = append(args, filepath.Join(t.TempDir(), "copy"))
				}
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
				if (r.exitCode == 0) != tc.found || lists.Load() != 1 {
					t.Fatalf("exit=%d lists=%d stdout=%s stderr=%s", r.exitCode, lists.Load(), r.stdout, r.stderr)
				}
				if !tc.found {
					if actions.Load() != 0 || len(r.stdout) != 0 {
						t.Fatalf("unexpected requests=%d stdout=%s", actions.Load(), r.stdout)
					}
					if op == "cp" {
						if _, err := os.Lstat(args[len(args)-1]); !os.IsNotExist(err) {
							t.Fatalf("unexpected copy destination, stat error: %v", err)
						}
					}
					return
				}
				if op == "cp" {
					copied, err := os.ReadFile(args[len(args)-1])
					if err != nil || string(copied) != "old\n" {
						t.Fatalf("copied %q err=%v", copied, err)
					}
				} else if op == "head" || op == "cat" {
					if string(r.stdout) != "old\n" {
						t.Errorf("wrong body %q", r.stdout)
					}
				} else if !bytes.Contains(r.stdout, []byte("null")) {
					t.Errorf("missing version ID: %s", r.stdout)
				}
			})
		}
	}
}

func TestRewindCopySourceScope(t *testing.T) {
	const at = "--rewind=2026-01-03T00:00:00Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodGet && q.Has("versions"):
			prefix := q.Get("prefix")
			if prefix != "a" && prefix != "b" {
				t.Errorf("unexpected prefix %q", prefix)
			}
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, "<ListVersionsResult><Version><Key>%s/file</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>4</Size></Version></ListVersionsResult>", prefix)
		case r.Method == http.MethodGet && q.Get("versionId") == "old":
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("X-Amz-Version-Id", q.Get("versionId"))
			w.Header().Set("Content-Length", "4")
			io.WriteString(w, "old\n")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	dst := t.TempDir()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "cp", "-r", at, "b4/bucket/a", "b4/bucket/b", dst)
	if r.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	for _, dir := range []string{"a", "b"} {
		data, err := os.ReadFile(filepath.Join(dst, dir, "file"))
		if err != nil || string(data) != "old\n" {
			t.Errorf("source %s copied %q, err=%v", dir, data, err)
		}
	}
	for _, flags := range [][]string{nil, {"-r"}} {
		args := append([]string{"--json", "cp", at}, flags...)
		src := filepath.Join(dst, "a", "file")
		r := runCLI(t, "", nil, append(args, src, t.TempDir())...)
		if r.exitCode == 0 || !bytes.Contains(r.stdout, []byte("--rewind")) {
			t.Errorf("local %q exit=%d stdout=%s", args, r.exitCode, r.stdout)
		}
	}
}

func TestStatNoListSlashKey(t *testing.T) {
	for _, marker := range []bool{true, false} {
		t.Run(fmt.Sprintf("marker=%v", marker), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/bucket/dir/sub/" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if !marker {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Length", "0")
				w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
				w.Header().Set("X-Amz-Meta-Probe", "present")
			}))
			defer server.Close()
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "stat", "--no-list", "b4/bucket/dir/sub/")
			if marker {
				if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(`"name":"sub/"`)) || !bytes.Contains(r.stdout, []byte("present")) {
					t.Errorf("marker: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
				}
			} else if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(`"status":"error"`)) {
				t.Errorf("missing: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}
