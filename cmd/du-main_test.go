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
	"sync/atomic"
	"testing"
)

func TestDuS3Recursion(t *testing.T) {
	const (
		root   = "<Contents><Key>root</Key><Size>2</Size></Contents>"
		marker = "<Contents><Key>nested/</Key><Size>0</Size></Contents>"
		name   = "<Contents><Key>nested/name</Key><Size>3</Size></Contents>"
		item   = "<Contents><Key>nested/deep/item</Key><Size>5</Size></Contents>"
		nested = "<CommonPrefixes><Prefix>nested/</Prefix></CommonPrefixes>"
		deep   = "<CommonPrefixes><Prefix>nested/deep/</Prefix></CommonPrefixes>"
	)
	// A delimited listing includes the marker for nested/ itself. The
	// deeper prefix has no marker and exists only because of its item.
	flat := map[string]string{
		"":             root + marker + name + item,
		"nested/":      marker + name + item,
		"nested/deep/": item,
	}
	dirs := map[string]string{
		"":             root + nested,
		"nested/":      marker + name + deep,
		"nested/deep/": item,
		"/dir//":       "<Contents><Key>/dir//</Key></Contents><CommonPrefixes><Prefix>/dir//child/</Prefix></CommonPrefixes>",
		"/dir//child/": "<Contents><Key>/dir//child/file</Key><Size>7</Size></Contents>",
	}
	const versionMarker = "<Version><Key>nested/</Key><VersionId>marker</VersionId></Version>"
	const history = `<Version><Key>nested/deep/item</Key><VersionId>new</VersionId><Size>5</Size></Version>
		<Version><Key>nested/deep/item</Key><VersionId>old</VersionId><Size>4</Size></Version>
		<DeleteMarker><Key>nested/deep/gone</Key><VersionId>deleted</VersionId></DeleteMarker>`
	flatVersions := map[string]string{"": versionMarker + history, "nested/": versionMarker + history}
	versionDirs := map[string]string{"": nested, "nested/": versionMarker + deep, "nested/deep/": history}

	total := duMessage{Prefix: "files", Size: 10, Objects: 3, Status: "success"}
	child := duMessage{Prefix: "files/nested", Size: 8, Objects: 2, Status: "success"}
	leaf := duMessage{Prefix: "files/nested/deep", Size: 5, Objects: 1, Status: "success"}
	versionTotal := duMessage{Prefix: total.Prefix, Size: 9, Objects: 2, Status: "success", IsVersions: true}
	versionChild := duMessage{Prefix: child.Prefix, Size: 9, Objects: 2, Status: "success", IsVersions: true}
	versionLeaf := duMessage{Prefix: leaf.Prefix, Size: 9, Objects: 2, Status: "success", IsVersions: true}
	for _, tc := range []struct {
		name string
		args []string
		want []duMessage
	}{
		{"default", []string{"b4/files/"}, []duMessage{total}},
		{"depth2", []string{"--depth=2", "b4/files/"}, []duMessage{child, total}},
		{"depth3", []string{"--depth=3", "b4/files/"}, []duMessage{leaf, child, total}},
		{"recursive", []string{"-r", "b4/files/"}, []duMessage{leaf, child, total}},
		{"literal slashes", []string{"-r", "b4/files//dir//"}, []duMessage{
			{Prefix: "files//dir//child", Size: 7, Objects: 1, Status: "success"},
			{Prefix: "files//dir", Size: 7, Objects: 1, Status: "success"},
		}},
		{"versions default", []string{"--versions", "b4/files/"}, []duMessage{versionTotal}},
		{"versions depth2", []string{"--versions", "--depth=2", "b4/files/"}, []duMessage{versionChild, versionTotal}},
		{"versions from alias root", []string{"--versions", "--depth=2", "b4/"}, []duMessage{
			versionTotal,
			{Size: 9, Objects: 2, Status: "success", IsVersions: true},
		}},
		{"rewind from alias root", []string{"--rewind=0s", "--depth=2", "b4/"}, []duMessage{
			{Prefix: "files", Size: 5, Objects: 1, Status: "success"},
			{Size: 5, Objects: 1, Status: "success"},
		}},
		{"versions recursive", []string{"--versions", "-r", "b4/files/"}, []duMessage{versionLeaf, versionChild, versionTotal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Bound even an accidental recursive walk of the marker.
				if requests.Add(1) > 5 {
					t.Errorf("too many requests for %v", tc.args)
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodGet && r.URL.Path == "/" {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = fmt.Fprint(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>files</Name></Bucket></Buckets></ListAllMyBucketsResult>")
					return
				}
				if strings.TrimSuffix(r.URL.Path, "/") != "/files" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodHead {
					return
				}
				q := r.URL.Query()
				listing, delimited, tag := flat, dirs, "ListBucketResult"
				if q.Has("versions") {
					listing, delimited, tag = flatVersions, versionDirs, "ListVersionsResult"
				}
				if q.Get("delimiter") == "/" {
					listing = delimited
				}
				body, ok := listing[q.Get("prefix")]
				if !ok || r.Method != http.MethodGet {
					t.Errorf("unexpected listing %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprintf(w, "<%s>%s</%s>", tag, body, tag)
			}))
			defer server.Close()
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "du"}, tc.args...)...)
			if r.exitCode != 0 {
				t.Fatalf("du %v exited %d: %s%s", tc.args, r.exitCode, r.stdout, r.stderr)
			}
			got, err := parseDUJSONOutput(string(r.stdout))
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("du %v = %+v, err=%v, want %+v", tc.args, got, err, tc.want)
			}
		})
	}
}
