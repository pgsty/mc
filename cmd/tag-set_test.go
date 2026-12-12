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
	"slices"
	"sync"
	"testing"
)

func TestTagSetRecursive(t *testing.T) {
	const objects = `<ListBucketResult>
		<Contents><Key>nested/</Key><Size>0</Size></Contents>
		<Contents><Key>nested/deep/</Key><Size>0</Size></Contents>
		<Contents><Key>nested/deep/empty</Key><Size>0</Size></Contents>
		<Contents><Key>nested/name</Key><Size>1</Size></Contents>
		<Contents><Key>top</Key><Size>1</Size></Contents>
	</ListBucketResult>`
	const versions = `<ListVersionsResult>
		<Version><Key>nested/</Key><VersionId>folder</VersionId></Version>
		<DeleteMarker><Key>nested/name</Key><VersionId>deleted</VersionId></DeleteMarker>
		<Version><Key>nested/name</Key><VersionId>v2</VersionId><Size>1</Size></Version>
		<Version><Key>nested/name</Key><VersionId>v1</VersionId><Size>0</Size></Version>
		<Version><Key>top</Key><VersionId>v3</VersionId><Size>1</Size></Version>
	</ListVersionsResult>`

	for _, tc := range []struct {
		name  string
		flags []string
		want  []string
	}{
		{
			name:  "exclude folders",
			flags: []string{"--exclude-folders"},
			want:  []string{"/files/nested/deep/empty", "/files/nested/name", "/files/top"},
		},
		{
			name: "include folders",
			want: []string{"/files/nested/", "/files/nested/deep/", "/files/nested/deep/empty", "/files/nested/name", "/files/top"},
		},
		{
			name:  "exclude folders with versions",
			flags: []string{"--exclude-folders", "--versions"},
			want:  []string{"/files/nested/name?versionId=v1", "/files/nested/name?versionId=v2", "/files/top?versionId=v3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/files/" && q.Has("versions"):
					_, _ = io.WriteString(w, versions)
				case r.Method == http.MethodGet && r.URL.Path == "/files/" && q.Has("list-type"):
					_, _ = io.WriteString(w, objects)
				case r.Method == http.MethodPut && q.Has("tagging"):
					target := r.URL.Path
					if q.Has("versionId") {
						target += "?versionId=" + q.Get("versionId")
					}
					mu.Lock()
					got = append(got, target)
					mu.Unlock()
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			args := append([]string{"--json", "tag", "set", "--recursive"}, tc.flags...)
			args = append(args, "b4/files/", "type=file")
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			mu.Lock()
			defer mu.Unlock()
			slices.Sort(got)
			if result.exitCode != 0 || !slices.Equal(got, tc.want) {
				t.Fatalf("exit=%d tagging PUTs=%v, want %v; stdout=%s stderr=%s", result.exitCode, got, tc.want, result.stdout, result.stderr)
			}
		})
	}
}
