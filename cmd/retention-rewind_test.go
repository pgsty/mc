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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func runRetentionCLI(t *testing.T, endpoint, op, target string, flags ...string) cliResult {
	t.Helper()
	args := append([]string{"--json", "retention", op}, flags...)
	if op == "set" {
		args = append(args, "governance", "1d")
	}
	return runCLI(t, endpoint, []string{"MC_REGION=us-east-1"}, append(args, target)...)
}

func TestRetentionRewind(t *testing.T) {
	const rewind = "--rewind=2026-01-04T00:00:00Z"
	const history = `<Version><Key>key</Key><VersionId>new</VersionId><IsLatest>true</IsLatest><LastModified>2099-01-05T00:00:00Z</LastModified></Version>
<Version><Key>key</Key><VersionId>old</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified></Version>
<Version><Key>key</Key><VersionId>first</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified></Version>`
	const sibling = `<Version><Key>key-other</Key><VersionId>sibling</VersionId><LastModified>2025-12-31T00:00:00Z</LastModified></Version>`
	for _, op := range []string{"set", "clear", "info"} {
		for _, tc := range []struct {
			name    string
			flags   []string
			listing string
			wantIDs []string
		}{
			{"historical", []string{rewind}, history + sibling, []string{"old"}},
			{"missing", []string{"--rewind=2026-01-01T00:00:00Z"}, history + sibling, nil},
			{"latest", nil, "", []string{""}},
			{"explicit", []string{"--version-id=chosen"}, "", []string{"chosen"}},
			{"versions", []string{"--versions", rewind}, history + sibling, []string{"old", "first"}},
			{"no implicit cutoff", []string{"--versions"}, history + sibling, []string{"new", "old", "first"}},
			{"undated", []string{"--versions"}, "<Version><Key>key</Key><VersionId>null</VersionId></Version>", []string{"null"}},
			{"missing ID", []string{"--versions"}, "<Version><Key>key</Key></Version>", nil},
			{"sibling only", []string{"--versions"}, sibling, nil},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var ids []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					q := r.URL.Query()
					switch {
					case r.Method == http.MethodGet && q.Has("object-lock"):
						fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
					case r.Method == http.MethodGet && q.Has("versions"):
						if q.Get("prefix") != "key" || tc.listing == "" {
							t.Errorf("unexpected listing: %s", r.URL)
						}
						fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.listing)
					case r.URL.Path == "/bucket/key" && q.Has("retention"):
						mu.Lock()
						ids = append(ids, q.Get("versionId"))
						mu.Unlock()
						if op == "info" && r.Method == http.MethodGet {
							fmt.Fprint(w, `<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2030-01-01T00:00:00Z</RetainUntilDate></Retention>`)
							return
						}
						if op == "info" || r.Method != http.MethodPut {
							t.Errorf("unexpected method: %s", r.Method)
						}
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						http.NotFound(w, r)
					}
				}))
				result := runRetentionCLI(t, server.URL, op, "b4/bucket/key", tc.flags...)
				server.Close()
				if !slices.Equal(ids, tc.wantIDs) {
					t.Errorf("retention request version IDs = %q, want %q", ids, tc.wantIDs)
				}
				if tc.wantIDs == nil {
					if result.exitCode != 1 || bytes.Count(result.stdout, []byte(`"status":"error"`)) != 1 ||
						tc.name == "missing" && !bytes.Contains(result.stdout, []byte("Object did not exist")) {
						t.Fatalf("missing version: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
					}
					return
				}
				if result.exitCode != 0 {
					t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
				}
				for _, id := range tc.wantIDs {
					if !bytes.Contains(result.stdout, []byte(`"versionID":"`+id+`"`)) {
						t.Errorf("missing version ID %q in %s", id, result.stdout)
					}
				}
			})
		}
	}
}

func TestRetentionVersionFlags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid flags sent %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	defer server.Close()
	for _, op := range []string{"set", "clear", "info"} {
		for _, flags := range [][]string{
			{"--version-id="},
			{"--vid="},
			{"--rewind="},
			{"--rewind", ""},
			{"--rewind=1d", "--version-id=chosen"},
			{"--versions", "--vid=chosen"},
			{"--recursive", "--version-id=chosen"},
			{"--default", "--rewind=1d"},
		} {
			result := runRetentionCLI(t, server.URL, op, "b4/bucket/key", flags...)
			flag, _, _ := strings.Cut(flags[0], "=")
			if flag == "--vid" {
				flag = "--version-id"
			}
			if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(flag)) {
				t.Errorf("%s %v: exit=%d stdout=%s stderr=%s", op, flags, result.exitCode, result.stdout, result.stderr)
			}
		}
	}
}

func TestRetentionBucketDefaults(t *testing.T) {
	for _, tc := range []struct {
		op         string
		flags      []string
		wantWrites int32
	}{
		{"set", []string{"--default"}, 1},
		{"clear", []string{"--default"}, 1},
		{"info", []string{"--default"}, 0},
		{"info", nil, 0},
	} {
		t.Run(strings.Join(append([]string{tc.op}, tc.flags...), " "), func(t *testing.T) {
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bucket/" || !r.URL.Query().Has("object-lock") {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodPut {
					writes.Add(1)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule>
<DefaultRetention><Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`)
			}))
			defer server.Close()
			result := runRetentionCLI(t, server.URL, tc.op, "b4/bucket/", tc.flags...)
			if result.exitCode != 0 || writes.Load() != tc.wantWrites || !bytes.Contains(result.stdout, []byte(`"enabled":"Enabled"`)) {
				t.Fatalf("exit=%d writes=%d stdout=%s stderr=%s", result.exitCode, writes.Load(), result.stdout, result.stderr)
			}
		})
	}
}

func TestRetentionBucketVersionID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/bucket/" || !r.URL.Query().Has("object-lock") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
	}))
	defer server.Close()
	for _, target := range []string{"b4/bucket", "b4/bucket/"} {
		for _, flag := range []string{"--vid=chosen", "--version-id=null"} {
			r := runRetentionCLI(t, server.URL, "info", target, flag)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("--version-id")) || bytes.Contains(r.stdout, []byte(`"enabled"`)) {
				t.Errorf("%s %s: exit=%d stdout=%s stderr=%s", flag, target, r.exitCode, r.stdout, r.stderr)
			}
		}
	}
}
