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
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/mc/pkg/probe"
)

func TestLegalHoldRewind(t *testing.T) {
	const (
		at      = "--rewind=2026-01-04T00:00:00Z"
		latest  = `<Version><Key>dir/key</Key><VersionId>latest</VersionId><IsLatest>true</IsLatest><LastModified>2026-01-05T00:00:00Z</LastModified></Version>`
		deleted = `<DeleteMarker><Key>dir/key</Key><VersionId>deleted</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified></DeleteMarker>`
		old     = `<Version><Key>dir/key</Key><VersionId>old</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified></Version>`
		older   = `<Version><Key>dir/key</Key><VersionId>older</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>`
		sibling = `<Version><Key>dir/key-extra</Key><VersionId>sibling</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>`
		future  = `<Version><Key>dir/key</Key><VersionId>new</VersionId><LastModified>2099-01-01T00:00:00Z</LastModified></Version>`
		undated = `<Version><Key>dir/key</Key><VersionId>null</VersionId></Version>`
	)

	for _, op := range []struct {
		name, method, status string
	}{
		{"set", http.MethodPut, "ON"},
		{"clear", http.MethodPut, "OFF"},
		{"info", http.MethodGet, "ON"},
	} {
		for _, tc := range []struct {
			name     string
			flags    []string
			versions string
			wantIDs  []string
		}{
			{"rewind", []string{at}, latest + old + older + sibling, []string{"old"}},
			{"missing", []string{at}, "", nil},
			{"too new", []string{at}, latest, nil},
			{"deleted", []string{at}, latest + deleted + old, nil},
			{"sibling only", []string{at}, sibling, nil},
			{"missing ID", []string{at}, strings.Replace(old, "<VersionId>old</VersionId>", "", 1), nil},
			{"plain", nil, "", []string{""}},
			{"explicit", []string{"--version-id=chosen"}, "", []string{"chosen"}},
			{"versions", []string{at, "--versions"}, latest + old + older + sibling, []string{"old", "older"}},
			{"no implicit cutoff", []string{"--versions"}, future + deleted + old + sibling, []string{"new", "old"}},
			{"undated", []string{"--versions"}, undated, []string{"null"}},
			{"missing version ID", []string{"--versions"}, "<Version><Key>dir/key</Key></Version>", nil},
			{"sibling only versions", []string{"--versions"}, sibling, nil},
			{"marker only versions", []string{"--versions"}, deleted, nil},
			{"empty versions", []string{"--versions"}, "", nil},
			{"recursive", []string{at, "--recursive"}, latest + old + older + sibling, []string{"old", "sibling"}},
		} {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				var lists, holds atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					q := r.URL.Query()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && q.Has("object-lock"):
						_, _ = fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
					case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && q.Has("versions") && q.Get("prefix") == "dir/key":
						lists.Add(1)
						_, _ = fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.versions)
					case r.Method == op.method && q.Has("legal-hold"):
						i := int(holds.Add(1)) - 1
						if i >= len(tc.wantIDs) {
							t.Errorf("unexpected legal hold request: %s %s", r.Method, r.URL)
							return
						}
						id := tc.wantIDs[i]
						path := "/bucket/dir/key"
						if id == "sibling" {
							path += "-extra"
						}
						if r.URL.Path != path || q.Get("versionId") != id || q.Has("versionId") != (id != "") {
							t.Errorf("got %s, want %s with version ID %q", r.URL, path, id)
						}
						if r.Method == http.MethodGet {
							_, _ = fmt.Fprint(w, `<LegalHold><Status>ON</Status></LegalHold>`)
							return
						}
						var body struct{ Status string }
						if err := xml.NewDecoder(r.Body).Decode(&body); err != nil || body.Status != op.status {
							t.Errorf("PUT status=%q, want %q, err=%v", body.Status, op.status, err)
						}
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
				defer server.Close()

				args := append([]string{"--json", "legalhold", op.name}, tc.flags...)
				result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/dir/key")...)
				var wantLists int32
				if slices.Contains(tc.flags, at) || slices.Contains(tc.flags, "--versions") {
					wantLists = 1
				}
				wantExit := 0
				if tc.wantIDs == nil {
					wantExit = 1
				}
				if result.exitCode != wantExit || lists.Load() != wantLists || int(holds.Load()) != len(tc.wantIDs) {
					t.Fatalf("exit=%d lists=%d holds=%d, want %d/%d/%d; stdout=%s stderr=%s",
						result.exitCode, lists.Load(), holds.Load(), wantExit, wantLists, len(tc.wantIDs), result.stdout, result.stderr)
				}
				if tc.wantIDs == nil {
					if bytes.Count(result.stdout, []byte(`"status":"error"`)) != 1 || bytes.Contains(result.stdout, []byte(`"status":"success"`)) ||
						slices.Contains(tc.flags, at) && !bytes.Contains(result.stdout, []byte("--rewind")) {
						t.Fatalf("unexpected failure diagnostic: %s", result.stdout)
					}
					return
				}
				dec := json.NewDecoder(bytes.NewReader(result.stdout))
				for _, id := range tc.wantIDs {
					var msg legalHoldCmdMessage
					if err := dec.Decode(&msg); err != nil {
						t.Fatal(err)
					}
					key := "key"
					if id == "sibling" {
						key = "key-extra"
					}
					if msg.Status != "success" || msg.VersionID != id || string(msg.LegalHold) != op.status ||
						msg.Key != key || msg.URLPath != server.URL+"/bucket/dir/"+key {
						t.Fatalf("unexpected legal hold result: %s", result.stdout)
					}
				}
				if dec.More() {
					t.Fatalf("extra legal hold output: %s", result.stdout)
				}
			})
		}
	}
}

func TestLegalHoldVersionFailures(t *testing.T) {
	for _, op := range []string{"info", "set", "clear"} {
		t.Run(op, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && q.Has("object-lock"):
					fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
				case r.Method == http.MethodGet && q.Has("versions") && q.Get("prefix") == "dir/key/" && q.Get("delimiter") == "":
					fmt.Fprint(w, `<ListVersionsResult>
<Version><Key>dir/key/</Key><VersionId>denied</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified></Version>
<Version><Key>dir/key/</Key><VersionId>older</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>
</ListVersionsResult>`)
				case r.URL.Path == "/bucket/dir/key/" && q.Has("legal-hold") && q.Get("versionId") == "denied":
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>hold rejected</Message></Error>`)
				case r.URL.Path == "/bucket/dir/key/" && q.Has("legal-hold") && q.Get("versionId") == "older":
					if op == "info" {
						fmt.Fprint(w, `<LegalHold><Status>ON</Status></LegalHold>`)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			args := []string{"legalhold", op, "--versions", "b4/bucket/dir/key/"}
			env := []string{"MC_REGION=us-east-1", "MC_NO_COLOR=1"}
			r := runCLI(t, server.URL, env, append([]string{"--json"}, args...)...)
			if r.exitCode != 1 || bytes.Count(r.stdout, []byte(`"status":"error"`)) != 1 ||
				!bytes.Contains(r.stdout, []byte("hold rejected")) || !bytes.Contains(r.stdout, []byte("version-id=denied")) ||
				!bytes.Contains(r.stdout, []byte(`"key":"key/"`)) ||
				bytes.Count(r.stdout, []byte(`"status":"success"`)) != 1 || !bytes.Contains(r.stdout, []byte(`"versionID":"older"`)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			r = runCLI(t, server.URL, env, args...)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("older")) || !bytes.Contains(r.stderr, []byte("hold rejected")) {
				t.Fatalf("text exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestLegalHoldInfoClientFailure(t *testing.T) {
	oldNew, oldLoad := S3New, loadMcConfig
	defer func() { S3New, loadMcConfig = oldNew, oldLoad }()
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Setenv("MC_HOST_holdfail", "http://access:secret@localhost")
	calls := 0
	S3New = func(*Config) (Client, *probe.Error) {
		calls++
		if calls == 1 {
			return legalHoldListClient{}, nil
		}
		return nil, probe.NewError(errors.New("cannot construct hold client"))
	}
	out := captureCommandJSON(t, func() {
		if err := showLegalHoldInfo(t.Context(), "holdfail/bucket/", "", time.Time{}, false, true); err == nil {
			t.Error("legalhold info swallowed client creation error")
		}
	})
	if strings.Count(out, `"status":"error"`) != 1 || !strings.Contains(out, "cannot construct hold client") {
		t.Fatalf("wrong client diagnostic: %s", out)
	}
}

func TestLegalHoldInvalidVersionFlags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid flags reached S3: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	for _, flags := range [][]string{
		{"--rewind="},
		{"--version-id="},
		{"--vid="},
		{"--rewind=", "--version-id=v1"},
		{"--vid=", "--rewind=1d"},
		{"--version-id=v1", "--rewind=1d"},
		{"--version-id=v1", "--versions"},
		{"--vid=v1", "--recursive"},
	} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			args := slices.Concat([]string{"--json", "legalhold", "set"}, flags, []string{"b4/bucket/dir/key"})
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			wantFlag := "--version-id"
			if flags[0] == "--rewind=" {
				wantFlag = "--rewind"
			}
			if result.exitCode != 1 || !strings.Contains(string(result.stdout), wantFlag) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
		})
	}
}
