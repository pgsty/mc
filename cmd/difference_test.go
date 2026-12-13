// Copyright (c) 2015-2022 MinIO, Inc.
//
// This file is part of MinIO Object Storage stack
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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var testCases = []struct {
	pattern []string

	srcSuffix string

	match bool

	typ ClientURLType
}{
	{nil, "testfile", false, objectStorage},
	{[]string{"test*"}, "testfile", true, objectStorage},
	{[]string{"file*"}, "file/abc/bcd/def", true, objectStorage},
	{[]string{"*"}, "file/abc/bcd/def", true, objectStorage},
	{[]string{""}, "file/abc/bcd/def", false, objectStorage},
	{[]string{"abc*"}, "file/abc/bcd/def", false, objectStorage},
	{[]string{"abc*", "*abc/*"}, "file/abc/bcd/def", true, objectStorage},
	{[]string{"*.txt"}, "file/abc/bcd/def.txt", true, objectStorage},
	{[]string{".*"}, ".sys", true, objectStorage},
	{[]string{"*."}, ".sys.", true, objectStorage},
	{nil, "testfile", false, fileSystem},
	{[]string{"test*"}, "testfile", true, fileSystem},
	{[]string{"file*"}, "file/abc/bcd/def", true, fileSystem},
	{[]string{"*"}, "file/abc/bcd/def", true, fileSystem},
	{[]string{""}, "file/abc/bcd/def", false, fileSystem},
	{[]string{"abc*"}, "file/abc/bcd/def", false, fileSystem},
	{[]string{"abc*", "*abc/*"}, "file/abc/bcd/def", true, fileSystem},
	{[]string{"abc*", "*abc/*"}, "/file/abc/bcd/def", true, fileSystem},
	{[]string{"*.txt"}, "file/abc/bcd/def.txt", true, fileSystem},
	{[]string{"*.txt"}, "/file/abc/bcd/def.txt", true, fileSystem},
	{[]string{".*"}, ".sys", true, fileSystem},
	{[]string{"*."}, ".sys.", true, fileSystem},
}

func TestExcludeOptions(t *testing.T) {
	for _, test := range testCases {
		if matchExcludeOptions(test.pattern, test.srcSuffix, test.typ) != test.match {
			t.Fatalf("Unexpected result %t, with pattern %s and srcSuffix %s \n", !test.match, test.pattern, test.srcSuffix)
		}
	}
}

func TestMirrorMetadataDifferences(t *testing.T) {
	const team = "X-Amz-Meta-Team"
	type fields = map[string]string
	for _, tc := range []struct {
		name                     string
		src, dst, headers, attrs fields
		want                     differType
	}{
		{"user", fields{team: "one"}, fields{team: "two"}, nil, nil, differInMetadata},
		{"header", nil, fields{"content-type": "text/plain"}, fields{"Content-Type": "image/png"}, nil, differInMetadata},
		{"empty versus absent", fields{team: ""}, nil, nil, nil, differInMetadata},
		{"remove", nil, fields{team: "two"}, nil, nil, differInMetadata},
		{"case and representation", nil, fields{"x-amz-meta-team": "two"}, fields{team: "two"}, nil, differInNone},
		{"override", fields{team: "one"}, fields{team: "two"}, nil, fields{"Team": "two"}, differInNone},
		{"wire whitespace", fields{team: "one"}, fields{team: "two words"}, nil, fields{"Team": "  two words\t"}, differInNone},
		{"new override", fields{team: "one"}, fields{team: "one"}, nil, fields{"Team": "two"}, differInMetadata},
		{"empty type", fields{"Content-Type": "text/css"}, fields{"content-type": "application/octet-stream"}, nil, fields{"Content-Type": ""}, differInNone},
		{"empty optional", fields{"Cache-Control": "private"}, nil, nil, fields{"Cache-Control": ""}, differInNone},
		{"missing optional", nil, fields{"Content-Language": ""}, nil, nil, differInNone},
		{"not listed", nil, nil, nil, fields{"Expires": "Tue, 12 Jan 2038 00:00:00 GMT"}, differInNone},
		{"custom extension", nil, nil, nil, fields{"X-Amz-Custom": "value"}, differInMetadata},
		{"custom extension copied", nil, fields{"X-Amz-Meta-X-Amz-Custom": "value"}, nil, fields{"X-Amz-Custom": "value"}, differInNone},
		{"reserved", fields{"x-amz-storage-class": "STANDARD", activeActiveSourceModTimeKey: "2025-01-01T00:00:00Z"}, fields{"x-amz-server-side-encryption": "AES256"}, fields{"X-Amz-Object-Lock-Mode": "GOVERNANCE"}, nil, differInNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const src, dst = "https://src.test/bucket/", "https://dst.test/bucket/"
			in, out := make(chan *ClientContent, 1), make(chan *ClientContent, 1)
			in <- &ClientContent{URL: *newClientURL(src + "key"), UserMetadata: tc.src, Metadata: tc.headers}
			out <- &ClientContent{URL: *newClientURL(dst + "key"), UserMetadata: tc.dst}
			close(in)
			close(out)
			results := make(chan diffMessage, 2)
			if err := differenceInternal(src, in, dst, out, mirrorOptions{isMetadata: true, isOverwrite: true, userMetadata: tc.attrs}, true, results); err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 {
				t.Fatalf("got %d differences", len(results))
			}
			if got := (<-results).Diff; got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMirrorMetadataScope(t *testing.T) {
	src := &ClientContent{URL: *newClientURL("https://src.test/bucket/key"), UserMetadata: map[string]string{"X-Amz-Meta-Team": "one"}}
	dst := &ClientContent{URL: *newClientURL("https://dst.test/bucket/key"), UserMetadata: map[string]string{"X-Amz-Meta-Team": "two"}}
	if mirrorMetadataDiffers(src, dst, mirrorOptions{}) {
		t.Fatal("plain mirror requested a metadata copy")
	}
	if mirrorMetadataDiffers(src, dst, mirrorOptions{isMetadata: true, activeActive: true}) {
		t.Fatal("metadata alone must not reverse active-active time ordering")
	}
	local := &ClientContent{URL: *newClientURL("file")}
	if mirrorMetadataDiffers(src, local, mirrorOptions{isMetadata: true}) || mirrorMetadataDiffers(local, dst, mirrorOptions{isMetadata: true}) {
		t.Fatal("local listing cannot represent arbitrary S3 metadata")
	}
}

func TestMirrorMetadataOverrideConverges(t *testing.T) {
	for _, short := range []string{"Team", "X-Amz-Custom"} {
		full := "X-Amz-Meta-" + short
		for _, attrs := range []map[string]string{
			{short: "custom"},
			{full: "custom"},
			{short: "short", full: "custom"},
		} {
			// Uploads can have a short alias as well as the wire name.
			headers := map[string]string{short: "stale", full: "one"}
			mergeCopyAttributes(headers, attrs)
			if len(headers) != 1 || headers[full] != "custom" {
				t.Fatalf("conflicting upload headers for %v: %v", attrs, headers)
			}
			src := &ClientContent{UserMetadata: map[string]string{full: "one"}}
			m := make(map[string]string)
			collectMirrorMetadata(m, src, attrs)
			if len(m) != 1 || m[full] != "custom" {
				t.Fatalf("comparison disagrees with transfer for %v: %v", attrs, m)
			}
		}
	}
}

func TestMirrorMetadataReservedNames(t *testing.T) {
	for _, name := range []string{"Content-Type", "Cache-Control", "Content-Language"} {
		custom := "X-Amz-Meta-" + name
		headers := map[string]string{name: "object"}
		attrs := map[string]string{custom: "user"}
		if needsMetadataStream(headers) || !needsMetadataStream(attrs) || needsMetadataStream(map[string]string{"X-Amz-Meta-Team": "a"}) {
			t.Fatalf("incorrect copy method for %q", name)
		}
		mergeCopyAttributes(headers, attrs)
		if headers[name] != "object" || headers[custom] != "user" {
			t.Errorf("lost standard header for %v", headers)
		}
		mergeCopyAttributes(headers, map[string]string{name: "new"})
		if headers[name] != "new" || headers[custom] != "user" {
			t.Errorf("lost user metadata for %v", headers)
		}
	}
}

func TestMirrorMetadataRejectInvalidAttributes(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "item"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, attr := range []string{"bad name=x", "=missing", "team=ok; foo=bar", "team=line\nbreak"} {
		r := runCLI(t, "", nil, "--json", "mirror", "--attr", attr, "--overwrite", src, dst)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("Invalid mirror attribute")) {
			t.Errorf("attr=%q exit=%d stdout=%s stderr=%s", attr, r.exitCode, r.stdout, r.stderr)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("target created with invalid attribute %q: %v", attr, err)
		}
	}
}

type replicaListing struct {
	Client
	base string
	item ClientContent
}

func (l replicaListing) GetURL() ClientURL { return *newClientURL(l.base) }
func (l replicaListing) List(_ context.Context, opts ListOptions) <-chan *ClientContent {
	if !opts.WithMetadata {
		l.item.UserMetadata = nil
	}
	key := "item"
	if l.item.Type.IsDir() {
		key = "dir/"
	}
	l.item.URL = *newClientURL(l.base + key)
	ch := make(chan *ClientContent, 1)
	ch <- &l.item
	close(ch)
	return ch
}

func TestMirrorActiveScan(t *testing.T) {
	original := time.Date(2026, 1, 1, 0, 0, 0, 123000000, time.UTC)
	local := ClientContent{Time: original, Size: 5}
	copyOf := func(origin time.Time, lag time.Duration) ClientContent {
		return ClientContent{Time: origin.Add(lag), Size: 5, UserMetadata: map[string]string{activeActiveSourceModTimeKey: origin.Format(time.RFC3339Nano)}}
	}
	replica := copyOf(original, time.Second)
	marker := func(item ClientContent, size int64) ClientContent {
		item.Type, item.Size = os.ModeDir, size
		return item
	}
	later := local
	later.Time = original.Add(time.Millisecond)
	shorter := later
	shorter.Size = 0
	ambiguous := local
	ambiguous.Size = 1
	malformed := local
	malformed.UserMetadata = map[string]string{activeActiveSourceModTimeKey: "not-a-time"}
	for _, tc := range []struct {
		name     string
		src, dst ClientContent
		oneWay   bool
		want     differType
	}{
		{"restart", replica, local, false, differInNone},
		{"marker restart", marker(replica, 0), marker(local, 0), false, differInNone},
		{"marker reverse resize", marker(replica, 5), marker(later, 0), false, differInNone},
		{"original", local, replica, false, differInNone},
		{"second hop", copyOf(original, 3*time.Second), replica, false, differInNone},
		{"newer replica", copyOf(later.Time, 0), replica, false, differInAASourceMTime},
		{"newer original", later, replica, false, differInAASourceMTime},
		{"older replica", replica, later, false, differInNone},
		{"resize", shorter, replica, false, differInSize},
		{"reverse resize", replica, shorter, false, differInNone},
		{"one-way resize", replica, shorter, true, differInSize},
		{"one-way copy", replica, local, true, differInAASourceMTime},
		{"tied times with different sizes", ambiguous, local, false, differInAmbiguousTime},
		{"malformed", malformed, local, false, differInAmbiguousTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := replicaListing{base: "https://a.test/source/", item: tc.src}
			target := replicaListing{base: "https://b.test/target/", item: tc.dst}
			var diffs []diffMessage
			for msg := range objectDifference(t.Context(), source, target, mirrorOptions{activeActive: !tc.oneWay}) {
				diffs = append(diffs, msg)
			}
			if tc.want == differInNone && len(diffs) == 0 {
				return
			}
			if len(diffs) != 1 || diffs[0].Diff != tc.want || diffs[0].Error != nil {
				t.Fatalf("got %+v, want %d", diffs, tc.want)
			}
		})
	}
}
