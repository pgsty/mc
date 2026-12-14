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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCopyMetadataStream(t *testing.T) {
	const rewind = "--rewind=2026-01-04T00:00:00Z"
	for _, tc := range []struct {
		name     string
		args     []string
		wantTags string
	}{
		{"move", []string{"mv"}, "env=blue"},
		{"checksum", []string{"cp", "--checksum=SHA256"}, "env=blue"},
		{"hold override", []string{"cp", "--legal-hold=off"}, "env=blue"},
		{"retention override", []string{"cp", "--retention-mode=compliance", "--retention-duration=7d"}, "env=blue"},
		{"attribute", []string{"mv", "--attr=X-Amz-Meta-Content-Type=note"}, "env=blue"},
		{"override", []string{"cp", "-a", "--tags=env=green"}, "env=green"},
		{"clear", []string{"mv", "--tags="}, ""},
		{"missing tags", []string{"mv"}, "env=blue"},
		{"recursive", []string{"cp", "-r", "-a", rewind}, "env=blue"},
		{"plain recursive", []string{"cp", "-r"}, ""},
		{"missing tags after HEAD", []string{"mv", "-r", "-a"}, "env=blue"},
		{"download", []string{"cp"}, ""},
		{"download preserve", []string{"cp", "-a"}, "env=blue"},
		{"download missing tags", []string{"mv", "-a"}, "env=blue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && slices.Contains(tc.args, "-a") {
				t.Skip("--preserve is not supported on Windows")
			}
			var mu sync.Mutex
			var heads, gets, writes, deletes int
			version := ""
			if tc.name == "recursive" {
				version = "old"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case q.Has("object-lock"):
					_, _ = io.WriteString(w, "<ObjectLockConfiguration/>")
				case q.Has("versions"):
					_, _ = io.WriteString(w, `<ListVersionsResult>
						<Version><Key>dir/doc</Key><VersionId>new</VersionId><LastModified>2026-01-05T00:00:00Z</LastModified><Size>7</Size></Version>
						<Version><Key>dir/doc</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>5</Size></Version>
					</ListVersionsResult>`)
				case q.Has("list-type"):
					_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>dir/doc</Key><ETag>source</ETag><Size>5</Size></Contents></ListBucketResult>")
				case r.Method == http.MethodHead && r.URL.Path == "/target/":
				case r.URL.Path == "/source/dir/doc" && (r.Method == http.MethodHead || r.Method == http.MethodGet):
					if q.Get("versionId") != version {
						t.Errorf("wrong version: %s %s", r.Method, r.URL)
					}
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "5")
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("ETag", `"source"`)
					w.Header().Set("X-Amz-Version-Id", version)
					w.Header().Set(AmzObjectLockLegalHold, "ON")
					w.Header().Set(AmzObjectLockMode, "GOVERNANCE")
					w.Header().Set(AmzObjectLockRetainUntilDate, "2039-01-01T00:00:00Z")
					w.Header().Set("X-Amz-Tagging-Count", "1")
					if tc.name != "attribute" && tc.name != "checksum" {
						w.Header().Set("X-Amz-Meta-Content-Type", "note")
					}
					if r.Method == http.MethodHead {
						heads++
						if r.Header.Get("X-Amz-Tagging-Directive") == "ACCESS" && !strings.Contains(tc.name, "missing tags") {
							w.Header().Set("X-Amz-Tagging", "env=blue")
						}
						return
					}
					gets++
					access := r.Header.Get("X-Amz-Tagging-Directive") == "ACCESS"
					if access != (tc.wantTags == "env=blue") {
						t.Errorf("unexpected tag access: %v", access)
					}
					if tc.name == "missing tags after HEAD" {
						w.Header().Del("X-Amz-Tagging-Count")
					}
					if access && !strings.Contains(tc.name, "missing tags") {
						w.Header().Set("X-Amz-Tagging", "env=blue")
					}
					_, _ = io.WriteString(w, "bytes")
				case r.Method == http.MethodPut && r.URL.Path == "/target/doc":
					writes++
					checkCopyLock(t, r.Header, tc.args)
					if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
						if tc.name != "plain recursive" {
							t.Errorf("unexpected COPY from %s", src)
						}
						_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
						return
					}
					var body io.Reader = r.Body
					if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
						body = httputil.NewChunkedReader(body)
					}
					if data, err := io.ReadAll(body); err != nil || string(data) != "bytes" {
						t.Errorf("body = %q, %v", data, err)
					}
					custom := "note"
					if tc.name == "checksum" {
						custom = ""
						if !strings.EqualFold(r.Header.Get("X-Amz-Trailer"), "X-Amz-Checksum-Sha256") && r.Header.Get("X-Amz-Checksum-Sha256") == "" {
							t.Error("missing SHA256 checksum")
						}
					}
					for key, want := range map[string]string{
						"Content-Type": "image/png", "X-Amz-Meta-Content-Type": custom,
						"X-Amz-Tagging": tc.wantTags, "X-Amz-Meta-X-Amz-Tagging-Count": "",
					} {
						if got := r.Header.Get(key); got != want {
							t.Errorf("%s = %q, want %q", key, got, want)
						}
					}
				case r.Method == http.MethodDelete && r.URL.Path == "/source/dir/doc" && r.Header.Get("If-Match") == `"source"`:
					deletes++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			src := "b4/source/dir/doc"
			if strings.HasSuffix(tc.name, "recursive") || tc.name == "missing tags after HEAD" {
				src = "b4/source/dir/"
			}
			dst := "b4/target/"
			download := strings.HasPrefix(tc.name, "download")
			if download {
				dst = filepath.Join(t.TempDir(), "file")
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(tc.args, src, dst)...)
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(tc.name, "missing tags") {
				if download {
					if _, err := os.Stat(dst); !os.IsNotExist(err) {
						t.Fatal("unexpected local write")
					}
				}
				if r.exitCode != 1 || gets != 1 || writes != 0 || deletes != 0 {
					t.Fatalf("missing tags: exit=%d gets=%d writes=%d deletes=%d %s %s", r.exitCode, gets, writes, deletes, r.stdout, r.stderr)
				}
				return
			}
			if download {
				data, err := os.ReadFile(dst)
				if err != nil || r.exitCode != 0 || gets != 1 || string(data) != "bytes" {
					t.Fatalf("download: exit=%d gets=%d data=%q err=%v %s %s", r.exitCode, gets, data, err, r.stdout, r.stderr)
				}
				return
			}
			wantReads := 1
			if tc.name == "plain recursive" {
				wantReads = 0
			}
			wantHeads := wantReads
			if tc.args[0] == "mv" {
				wantHeads++ // current-key check before delete
			}
			if r.exitCode != 0 || writes != 1 || gets != wantReads || heads != wantHeads || (deletes == 1) != (tc.args[0] == "mv") {
				t.Fatalf("exit=%d heads=%d gets=%d writes=%d deletes=%d %s %s", r.exitCode, heads, gets, writes, deletes, r.stdout, r.stderr)
			}
		})
	}
}

func TestMirrorTaggedMetadataConverges(t *testing.T) {
	// Echo copied metadata in the next listing, just as SILO does. A leaked
	// tagging count would appear as an extra user attribute on every pass.
	for _, custom := range []string{"", "mine"} {
		t.Run("custom="+custom, func(t *testing.T) {
			var mu sync.Mutex
			var writes int
			var copied string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				const key = "X-Amz-Meta-X-Amz-Tagging-Count"
				switch {
				case r.Method == http.MethodHead && r.URL.Path == "/source/":
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					value := custom
					if r.URL.Path == "/target/" {
						if writes == 0 {
							_, _ = io.WriteString(w, "<ListBucketResult/>")
							return
						}
						value = copied
					}
					_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>doc</Key><Size>5</Size><UserMetadata><Content-Type>image/png</Content-Type>")
					if value != "" {
						_, _ = fmt.Fprintf(w, "<%s>%s</%s>", key, value, key)
					}
					_, _ = io.WriteString(w, "</UserMetadata></Contents></ListBucketResult>")
				case r.Method == http.MethodHead && r.URL.Path == "/source/doc":
					w.Header().Set("Content-Length", "5")
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("ETag", `"source"`)
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("X-Amz-Tagging-Count", "1")
					if custom != "" {
						w.Header().Set(key, custom)
					}
				case r.Method == http.MethodPut && r.URL.Path == "/target/doc":
					writes++
					copied = r.Header.Get(key)
					if r.Header.Get("X-Amz-Copy-Source") == "" || r.Header.Get("X-Amz-Tagging-Directive") != "" {
						t.Error("expected server-side copy with implicit tags")
					}
					_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			for range 2 {
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "-a", "--overwrite", "b4/source/", "b4/target/")
				if r.exitCode != 0 {
					t.Fatalf("exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if writes != 1 || copied != custom {
				t.Fatalf("writes=%d user count=%q, want one write with %q", writes, copied, custom)
			}
		})
	}
}

// ComposeObject starts a fresh multipart upload. Neither tags nor standard
// headers are inherited by the part copies, even for a single part.
func TestCopyMultipartMetadata(t *testing.T) {
	const threshold = 64 << 20
	for _, tc := range []struct {
		name     string
		size     int64
		args     []string
		wantTags string
	}{
		{"small", threshold - 1, []string{"cp", "-r"}, ""},
		{"disabled", threshold, []string{"cp", "-r", "--disable-multipart"}, ""},
		{"copy hold", threshold - 1, []string{"cp", "-r", "--legal-hold=off"}, ""},
		{"copy retention", threshold - 1, []string{"cp", "-r", "--retention-mode=compliance", "--retention-duration=7d"}, ""},
		{"multipart hold", threshold, []string{"cp", "-r", "--legal-hold=off"}, "env=blue"},
		{"multipart retention", threshold, []string{"cp", "-r", "--retention-mode=compliance", "--retention-duration=7d"}, "env=blue"},
		{"recursive", threshold, []string{"cp", "-r"}, "env=blue"},
		{"move", threshold + 1, []string{"mv"}, "env=blue"},
		{"replace single", threshold, []string{"cp", "--tags=env=green"}, "env=green"},
		{"untagged single", threshold, []string{"cp"}, ""},
		{"missing tags", threshold, []string{"mv"}, ""},
		{"replace", threshold, []string{"cp", "-r", "--tags=env=green"}, "env=green"},
		{"clear", threshold, []string{"cp", "-r", "--tags="}, ""},
		{"rewind", 5<<30 + 1, []string{
			"cp", "-r", "-a", "--rewind=2026-01-04T00:00:00Z",
			"--attr=cAcHe-cOnTrOl=no-cache;X-aMz-MeTa-CoNtEnT-TyPe=custom;tEaM=new",
		}, "env=blue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "rewind" && runtime.GOOS == "windows" {
				t.Skip("--preserve is not supported on Windows")
			}
			single := tc.size < threshold || slices.Contains(tc.args, "--disable-multipart")
			missing := tc.name == "missing tags"
			move := tc.args[0] == "mv"
			exact := move || strings.HasSuffix(tc.name, " single")
			src, version, copySource := "b4/source/dir/", "", "source/dir/doc"
			if exact {
				src += "doc"
			}
			if tc.name == "rewind" {
				version = "old"
				copySource += "?versionId=old"
			}
			var mu sync.Mutex
			var heads, access, copies, uploads, parts, completes, deletes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case q.Has("object-lock"):
					_, _ = io.WriteString(w, "<ObjectLockConfiguration/>")
				case q.Has("versions"):
					_, _ = fmt.Fprintf(w, `<ListVersionsResult><Version><Key>dir/doc</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>%d</Size></Version></ListVersionsResult>`, tc.size)
				case q.Has("list-type"):
					_, _ = fmt.Fprintf(w, "<ListBucketResult><Contents><Key>dir/doc</Key><ETag>source</ETag><Size>%d</Size></Contents></ListBucketResult>", tc.size)
				case r.Method == http.MethodHead && r.URL.Path == "/target/":
				case r.Method == http.MethodHead && r.URL.Path == "/source/dir/doc":
					heads++
					if q.Get("versionId") != version {
						t.Errorf("wrong version: %s", r.URL)
					}
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", fmt.Sprint(tc.size))
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("ETag", `"source"`)
					w.Header().Set("Cache-Control", "private")
					if !move {
						w.Header().Set("X-Amz-Meta-Content-Type", "personal")
					}
					w.Header().Set(AmzObjectLockLegalHold, "ON")
					w.Header().Set(AmzObjectLockMode, "GOVERNANCE")
					w.Header().Set(AmzObjectLockRetainUntilDate, "2039-01-01T00:00:00Z")
					w.Header().Set("X-Amz-Meta-Team", "original")
					if tc.name != "untagged single" && (!missing || heads == 1) {
						w.Header().Set("X-Amz-Tagging-Count", "1")
					}
					if r.Header.Get("X-Amz-Tagging-Directive") == "ACCESS" {
						access++
						if !missing && tc.name != "untagged single" {
							w.Header().Set("X-Amz-Tagging", "env=blue")
						}
					}
				case r.Method == http.MethodPost && q.Has("uploads"):
					uploads++
					checkCopyLock(t, r.Header, tc.args)
					want := map[string]string{
						"Content-Type": "image/png", "Cache-Control": "private", "X-Amz-Meta-Content-Type": "personal",
						"X-Amz-Meta-Team": "original", "X-Amz-Tagging": tc.wantTags, "X-Amz-Meta-X-Amz-Tagging-Count": "",
					}
					if move {
						want["X-Amz-Meta-Content-Type"] = ""
					}
					if version != "" {
						want["Cache-Control"], want["X-Amz-Meta-Content-Type"], want["X-Amz-Meta-Team"] = "no-cache", "custom", "new"
					}
					for key, value := range want {
						if got := r.Header.Get(key); got != value {
							t.Errorf("%s = %q, want %q", key, got, value)
						}
					}
					_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>test</UploadId></InitiateMultipartUploadResult>")
				case r.Method == http.MethodPut && r.URL.Path == "/target/doc":
					if got := r.Header.Get("X-Amz-Copy-Source"); got != copySource {
						t.Errorf("copy source = %q, want %q", got, copySource)
					}
					if got := r.Header.Get("X-Amz-Copy-Source-If-Match"); got != `"source"` {
						t.Errorf("copy condition = %q", got)
					}
					if q.Get("uploadId") == "test" {
						parts++
						_, _ = io.WriteString(w, `<CopyPartResult><ETag>"part"</ETag></CopyPartResult>`)
					} else {
						copies++
						checkCopyLock(t, r.Header, tc.args)
						_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
					}
				case r.Method == http.MethodPost && q.Get("uploadId") == "test":
					completes++
					_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>target</Bucket><Key>doc</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
				case r.Method == http.MethodDelete && r.URL.Path == "/source/dir/doc" && r.Header.Get("If-Match") == `"source"`:
					deletes++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(tc.args, src, "b4/target/")...)
			mu.Lock()
			defer mu.Unlock()
			if single {
				if r.exitCode != 0 || heads != 0 || copies != 1 || uploads != 0 {
					t.Fatalf("exit=%d heads=%d copies=%d uploads=%d", r.exitCode, heads, copies, uploads)
				}
				return
			}
			if missing {
				if r.exitCode != 1 || access != 1 || copies+uploads+deletes != 0 {
					t.Fatalf("exit=%d access=%d copies=%d uploads=%d deletes=%d", r.exitCode, access, copies, uploads, deletes)
				}
				return
			}
			wantParts := 1
			if tc.size > 5<<30 {
				wantParts = 2
			}
			if r.exitCode != 0 || copies != 0 || uploads != 1 || parts != wantParts || completes != 1 || (deletes == 1) != move {
				t.Fatalf("exit=%d copies=%d uploads=%d parts=%d completes=%d deletes=%d %s %s", r.exitCode, copies, uploads, parts, completes, deletes, r.stdout, r.stderr)
			}
			// The SDK always performs its own HEAD. Only a tagged single
			// object needs both the initial stat and a tag-aware HEAD.
			wantAccess, maxHeads := 0, 2
			if tc.wantTags == "env=blue" {
				wantAccess = 1
				if exact {
					maxHeads++
				}
			}
			if move {
				maxHeads++
				wantAccess++
			}
			if access != wantAccess || heads > maxHeads {
				t.Errorf("unexpected source reads: heads=%d access=%d", heads, access)
			}
		})
	}
}

func checkCopyLock(t *testing.T, headers http.Header, args []string) {
	t.Helper()
	mode, hold := "", ""
	if slices.Contains(args, "--legal-hold=off") {
		hold = "OFF"
	}
	if slices.Contains(args, "--retention-mode=compliance") {
		mode = "COMPLIANCE"
	}
	for key, want := range map[string]string{AmzObjectLockMode: mode, AmzObjectLockLegalHold: hold} {
		if got := headers.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	until := headers.Get(AmzObjectLockRetainUntilDate)
	if mode == "" {
		if until != "" {
			t.Errorf("unexpected retention deadline %q", until)
		}
		return
	}
	end, err := time.Parse(time.RFC3339, until)
	if err != nil || time.Until(end) < 6*24*time.Hour || time.Until(end) > 8*24*time.Hour {
		t.Errorf("expected 7 days of retention, got %q", until)
	}
}

func TestCopyLockHeaders(t *testing.T) {
	for _, kind := range []ClientURLType{fileSystem, objectStorage} {
		source := &ClientContent{URL: ClientURL{Type: kind}, Metadata: map[string]string{
			"x-amz-object-lock-legal-hold": "ON", AmzObjectLockMode: "GOVERNANCE",
			AmzObjectLockRetainUntilDate:       "2039-01-01T00:00:00Z",
			copyMetaPrefix + AmzObjectLockMode: "user value",
		}}
		m := copyMetadata(source, &ClientContent{})
		if len(m) != 1 || m[copyMetaPrefix+AmzObjectLockMode] != "user value" {
			t.Errorf("source lock mixed with user data: %v", m)
		}
	}
}

func TestCopyReplacementHeaders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  ClientContent
		replace bool
	}{
		{"plain", ClientContent{}, false},
		{"policy and tags", ClientContent{Metadata: map[string]string{
			AmzObjectLockMode: "GOVERNANCE", AmzObjectLockRetainUntilDate: "2031-01-01T00:00:00Z",
			AmzObjectLockLegalHold: "ON", "X-Amz-Tagging": "a=b",
		}}, false},
		{"attribute", ClientContent{UserMetadata: map[string]string{"note": "ok"}}, true},
		{"storage class", ClientContent{StorageClass: "STANDARD"}, true},
		{"mirror time", ClientContent{Metadata: map[string]string{activeActiveSourceModTimeKey: "now"}}, true},
	} {
		if replacesCopyMetadata(&tc.target) != tc.replace {
			t.Errorf("%s: wrong metadata replacement decision", tc.name)
		}
	}
}
