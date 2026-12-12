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
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestHistoricalWalkRoots(t *testing.T) {
	const (
		old     = "--rewind=2026-01-02T00:00:00Z"
		marker  = "<DeleteMarker><Key>%s</Key><VersionId>deleted</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified></DeleteMarker>"
		version = "<Version><Key>%s</Key><VersionId>first</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>3</Size></Version>"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			if r.URL.Path == "/files/gone" || r.URL.Path == "/files/live" {
				w.Header().Set("Last-Modified", "Mon, 05 Jan 2026 16:00:00 GMT")
				w.Header().Set("Content-Length", "9")
				return
			}
			if r.URL.Path == "/files/key" {
				w.Header().Set("X-Amz-Delete-Marker", "true")
				w.Header().Set("X-Amz-Version-Id", "deleted")
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/files/" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		q := r.URL.Query()
		if !q.Has("versions") {
			_, _ = fmt.Fprint(w, "<ListBucketResult/>")
			return
		}
		if q.Get("prefix") == "denied/" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>access denied</Message></Error>")
			return
		}
		_, _ = fmt.Fprint(w, "<ListVersionsResult>")
		if q.Get("delimiter") == "/" {
			if q.Get("max-keys") != "1" {
				t.Errorf("unbounded history probe: %s", r.URL)
			}
			if q.Get("prefix") == "dir/" {
				_, _ = fmt.Fprint(w, "<CommonPrefixes><Prefix>dir/sub/</Prefix></CommonPrefixes></ListVersionsResult>")
				return
			}
		}
		for _, key := range []string{"dir.txt", "dir/sub/data", "gone/data", "key", "key.bak", "mere-sibling/file"} {
			if strings.HasPrefix(key, q.Get("prefix")) {
				_, _ = fmt.Fprintf(w, marker+version, key, key)
			}
		}
		_, _ = fmt.Fprint(w, "</ListVersionsResult>")
	}))
	defer server.Close()

	for _, target := range []string{"dir", "dir/", "gone", "gone/"} {
		for _, flag := range []string{"--versions", old} {
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "du", flag, "b4/files/"+target)
			rows, err := parseDUJSONOutput(string(r.stdout))
			want := duMessage{Prefix: "files/" + strings.TrimSuffix(target, "/"), Size: 3, Objects: 1, Status: "success", IsVersions: flag == "--versions"}
			if r.exitCode != 0 || err != nil || !slices.Equal(rows, []duMessage{want}) {
				t.Errorf("du %s %s exit=%d err=%v stdout=%s stderr=%s", flag, target, r.exitCode, err, r.stdout, r.stderr)
			}
		}
	}
	for _, target := range []string{"dir", "dir/", "key"} {
		want := "b4/files/dir/sub/data"
		if target == "key" {
			want = "b4/files/key"
		}
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "find", "--versions", "b4/files/"+target)
		rows, err := parseFindJSONOutput(string(r.stdout))
		if r.exitCode != 0 || err != nil || len(rows) != 2 || rows[0].Key != want || rows[1].Key != want ||
			rows[0].VersionID != "deleted" || rows[1].VersionID != "first" {
			t.Errorf("find %s exit=%d err=%v stdout=%s stderr=%s", target, r.exitCode, err, r.stdout, r.stderr)
		}
	}
	for _, target := range []string{"live", "key", "denied"} {
		for _, flag := range []string{"--versions", old} {
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "du", flag, "b4/files/"+target)
			want := "is not a folder"
			if target == "denied" {
				want = "access denied"
			}
			if r.exitCode != 1 || !strings.Contains(strings.ToLower(string(r.stdout)), want) {
				t.Errorf("du %s %s: expected %q, exit=%d stdout=%s stderr=%s", flag, target, want, r.exitCode, r.stdout, r.stderr)
			}
		}
	}
	for _, args := range [][]string{
		{"find", "--versions", "b4/files/mere"},
		{"du", old, "b4/files/mere"},
		{"find", "b4/files/key"},
		{"du", "b4/files/gone"},
	} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
		if r.exitCode != 1 {
			t.Errorf("%v exit=%d stdout=%s stderr=%s", args, r.exitCode, r.stdout, r.stderr)
		}
	}
}
