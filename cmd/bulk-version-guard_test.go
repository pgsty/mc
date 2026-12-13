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
	"strings"
	"testing"
)

func TestBulkVersionGuard(t *testing.T) {
	for _, tc := range []struct {
		name, key, diagnostic string
		commands              [][]string
	}{
		{"wrong-prefix", "unrelated", "prefix", [][]string{
			{"rm", "--force", "--versions", "--recursive"},
			{"rm", "--force", "--versions", "--recursive", "--dry-run"},
			{"retention", "set", "--versions", "--recursive", "governance", "1d"},
			{"retention", "info", "--versions", "--recursive"},
			{"legalhold", "set", "--versions", "--recursive"},
			{"legalhold", "info", "--versions", "--recursive"},
			{"undo", "--force", "--recursive"},
			{"undo", "--force", "--recursive", "--dry-run"},
		}},
		{"missing-age-for-marker", "dir/", "modification time", [][]string{
			{"rm", "--force", "--versions", "--newer-than=1d"},
			{"rm", "--force", "--versions", "--newer-than=1d", "--dry-run"},
		}},
	} {
		for _, cmd := range tc.commands {
			t.Run(tc.name+"/"+strings.Join(cmd, "_"), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					w.Header().Set("Content-Type", "application/xml")
					switch {
					case r.Method == http.MethodGet && q.Has("object-lock"):
						fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
					case r.Method == http.MethodGet && q.Has("versioning"):
						fmt.Fprint(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
					case r.Method == http.MethodGet && q.Has("versions") && q.Get("prefix") == "dir/":
						fmt.Fprintf(w, `<ListVersionsResult><Version><Key>%s</Key><VersionId>v1</VersionId></Version></ListVersionsResult>`, tc.key)
					default:
						t.Errorf("unexpected object action: %s %s", r.Method, r.URL)
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()
				args := append([]string{"--json"}, cmd...)
				r := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/dir/")...)
				if r.exitCode != 1 || bytes.Contains(r.stdout, []byte(`"status":"success"`)) || !bytes.Contains(r.stdout, []byte(tc.diagnostic)) {
					t.Errorf("exit=%d output=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
				}
			})
		}
	}
}
