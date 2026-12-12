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
	"strconv"
	"sync/atomic"
	"testing"
)

func TestStatRewindVersions(t *testing.T) {
	const (
		at       = "--rewind=2026-01-03T00:00:00Z"
		latest   = `<Version><Key>key</Key><VersionId>latest</VersionId><LastModified>2026-01-04T00:00:00Z</LastModified><Size>9</Size></Version>`
		versions = `<Version><Key>key</Key><VersionId>new</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified><Size>2</Size></Version>
<Version><Key>key</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>5</Size></Version>`
		slash = `<Version><Key>sub/</Key><VersionId>null</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>0</Size></Version>`
	)
	type row struct {
		key, id string
		size    int64
		rev     string
	}
	newer := row{"key", "new", 2, "second"}
	older := row{"key", "old", 5, "first"}
	folder := row{"sub/", "null", 0, "initial"}

	for _, tc := range []struct {
		name            string
		flags           []string
		target, listing string
		want            []row
	}{
		{"all before cutoff", []string{"--versions", at}, "key", latest + versions, []row{newer, older}},
		{"all as of now", []string{"--versions", "--rewind", "0s"}, "key", versions, []row{newer, older}},
		{"rewind only", []string{at}, "key", latest + versions, []row{newer}},
		{"versions only", []string{"--versions"}, "key", versions, []row{newer, older}},
		{"recursive", []string{"--recursive", at}, "", latest + versions + slash, []row{newer, folder}},
		{"recursive versions", []string{"--recursive", "--versions", at}, "", latest + versions + slash, []row{newer, older, folder}},
		{"explicit", []string{"--version-id=old"}, "key", "", []row{older}},
		{"explicit trailing slash", []string{"--version-id=null"}, "sub/", "", []row{folder}},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
					if i >= len(tc.want) || r.URL.Path != "/bucket/"+tc.want[i].key || q.Get("versionId") != tc.want[i].id {
						t.Errorf("unexpected HEAD %s", r.URL)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					v := tc.want[i]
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
			if result.exitCode != 0 || lists.Load() != wantLists || int(heads.Load()) != len(tc.want) {
				t.Fatalf("exit=%d lists=%d heads=%d, want 0/%d/%d; stdout=%s stderr=%s", result.exitCode, lists.Load(), heads.Load(), wantLists, len(tc.want), result.stdout, result.stderr)
			}
			dec := json.NewDecoder(bytes.NewReader(result.stdout))
			for _, want := range tc.want {
				var msg statMessage
				if err := dec.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				if msg.Status != "success" || msg.VersionID != want.id || msg.Size != want.size || msg.Metadata["X-Amz-Meta-Rev"] != want.rev {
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
