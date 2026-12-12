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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTagVersionSelection(t *testing.T) {
	const at = "--rewind=2026-01-02T00:00:00Z"
	for _, op := range []struct{ name, method string }{
		{"set", http.MethodPut},
		{"remove", http.MethodDelete},
		{"list", http.MethodGet},
	} {
		for _, tc := range []struct {
			name      string
			flags     []string
			wantError string
			wantCalls int32
			wantID    string
		}{
			{"recursive ID", []string{"--recursive", "--version-id", "old"}, "--version-id", 0, ""},
			{"short recursive ID", []string{"--vid=old", "-r"}, "--version-id", 0, ""},
			{"versions ID", []string{"--versions", "--version-id=old"}, "--version-id", 0, ""},
			{"rewind ID", []string{"--vid=old", at}, "--version-id", 0, ""},
			{"empty ID", []string{"--version-id="}, "--version-id", 0, ""},
			{"empty vid", []string{"--vid="}, "--version-id", 0, ""},
			{"empty rewind", []string{"--rewind="}, "--rewind", 0, ""},
			{"plain", nil, "", 1, ""},
			{"explicit ID", []string{"--version-id=old"}, "", 1, "old"},
			{"vid", []string{"--vid=old"}, "", 1, "old"},
			{"recursive", []string{"-r"}, "", 2, ""},
			{"versions", []string{"--versions"}, "", 2, "listed"},
			{"rewind", []string{at}, "", 2, "listed"},
			{"recursive versions rewind", []string{"--recursive", "--versions", at}, "", 2, "listed"},
		} {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				var calls, tagging atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					q := r.URL.Query()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && q.Has("versions"):
						_, _ = io.WriteString(w, `<ListVersionsResult><Version><Key>key</Key><VersionId>listed</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version></ListVersionsResult>`)
					case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && q.Get("prefix") == "key":
						_, _ = io.WriteString(w, `<ListBucketResult><Contents><Key>key</Key></Contents></ListBucketResult>`)
					case r.Method == op.method && r.URL.Path == "/bucket/key" && q.Has("tagging"):
						tagging.Add(1)
						if q.Get("versionId") != tc.wantID || q.Has("versionId") != (tc.wantID != "") {
							t.Errorf("got %s, want version ID %q", r.URL, tc.wantID)
						}
						switch r.Method {
						case http.MethodGet:
							_, _ = io.WriteString(w, `<Tagging><TagSet><Tag><Key>team</Key><Value>old</Value></Tag></TagSet></Tagging>`)
						case http.MethodDelete:
							w.WriteHeader(http.StatusNoContent)
						}
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
				defer server.Close()

				args := append([]string{"--json", "tag", op.name}, tc.flags...)
				args = append(args, "b4/bucket/key")
				if op.name == "set" {
					args = append(args, "team=old")
				}
				result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
				wantExit, wantTagging := 0, int32(1)
				if tc.wantError != "" {
					wantExit, wantTagging = 1, 0
				}
				if result.exitCode != wantExit || calls.Load() != tc.wantCalls || tagging.Load() != wantTagging ||
					!strings.Contains(string(result.stdout), tc.wantError) {
					t.Fatalf("exit=%d calls=%d tagging=%d, want %d/%d/%d; stdout=%s stderr=%s",
						result.exitCode, calls.Load(), tagging.Load(), wantExit, tc.wantCalls, wantTagging, result.stdout, result.stderr)
				}
			})
		}
	}
}
