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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorDryRun(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	newFile, oldFile := filepath.Join(src, "new"), filepath.Join(dst, "old")
	if err := os.WriteFile(newFile, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldFile, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--dry-run", "--fake"} {
		t.Run(flag, func(t *testing.T) {
			r := runCLI(t, "", nil, "--json", "mirror", flag, "--overwrite", "--remove", src, dst)
			if r.exitCode != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			if data, err := os.ReadFile(oldFile); err != nil || string(data) != "keep me" {
				t.Fatalf("old file changed: %q, %v", data, err)
			}
			if entries, err := os.ReadDir(dst); err != nil || len(entries) != 1 {
				t.Fatalf("destination changed: %v, %v", entries, err)
			}
			checkMirrorDryRun(t, r.stdout, filepath.ToSlash(newFile), filepath.ToSlash(filepath.Join(dst, "new")), filepath.ToSlash(oldFile))
		})
	}

	t.Run("summary", func(t *testing.T) {
		r := runCLI(t, "", nil, "--json", "mirror", "--summary", "--dry-run", "--remove", src, dst)
		var stat accountStat
		if r.exitCode != 0 || json.Unmarshal(r.stdout, &stat) != nil || stat.Status != "success" || !stat.DryRun || stat.Total != 5 || stat.Transferred != 0 {
			t.Fatalf("expected only the dry-run summary, got exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
		}
	})

	t.Run("text", func(t *testing.T) {
		r := runCLI(t, "", nil, "--no-color", "mirror", "--dry-run", "--remove", src, dst)
		for _, want := range []string{"DRYRUN: Copying", "DRYRUN: Removing", "Planned"} {
			if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(want)) {
				t.Fatalf("missing %q: exit=%d %s %s", want, r.exitCode, r.stdout, r.stderr)
			}
		}
	})
}

func checkMirrorDryRun(t *testing.T, out []byte, source, target, removed string) {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("expected two actions and a summary, got %s", out)
	}
	var stat accountStat
	if err := json.Unmarshal(lines[2], &stat); err != nil || stat.Status != "success" || !stat.DryRun || stat.Total != 5 || stat.Transferred != 0 || stat.Speed != 0 {
		t.Errorf("expected five planned bytes and no transfer, got %s", lines[2])
	}
	actions := make(map[string]mirrorMessage)
	for _, line := range lines[:2] {
		var msg mirrorMessage
		if err := json.Unmarshal(line, &msg); err != nil || msg.Status != "success" || !msg.DryRun || msg.TotalSize != 5 {
			t.Fatalf("unexpected preview: %s", line)
		}
		actions[msg.Action] = msg
	}
	if msg := actions["copy"]; msg.Source != source || msg.Target != target || msg.Size != 5 || msg.TotalCount != 1 {
		t.Errorf("unexpected copy preview: %s", out)
	}
	if msg := actions["remove"]; msg.Source != "" || msg.Target != removed || msg.EventType != notification.ObjectRemovedDelete || msg.TotalCount != 2 {
		t.Errorf("unexpected remove preview: %s", out)
	}
}

func TestMirrorDryRunRemote(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/source/":
		case r.Method == http.MethodHead && r.URL.Path == "/source/old//item":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			key := "new//item"
			if r.URL.Path == "/target/" {
				key = "old//item"
			}
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key><Size>5</Size></Contents>"+
				"<Contents><Key>unchanged</Key><Size>12</Size></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--dry-run", "--overwrite", "--remove", "b4/source/", "b4/target/")
	if r.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	checkMirrorDryRun(t, r.stdout, "b4/source/new//item", "b4/target/new//item", "b4/target/old//item")
}

func TestMirrorDryRunWatch(t *testing.T) {
	job := &mirrorJob{opts: mirrorOptions{isFake: true, isWatch: true, isOverwrite: true}, statusCh: make(chan URLs, 2)}
	job.initStatus()
	const when = "2026-12-01T00:00:00Z"
	u := URLs{
		SourceAlias:   "src",
		SourceContent: &ClientContent{URL: *newClientURL("https://src.test/bucket/item"), Size: 5},
		TargetAlias:   "dst",
		TargetContent: &ClientContent{URL: *newClientURL("https://dst.test/bucket/item")},
	}
	out := captureCommandJSON(t, func() {
		job.statusCh <- job.doMirrorWatch(t.Context(), nil, u, EventInfo{Time: when, Type: notification.ObjectCreatedPut})
		u.SourceContent = nil
		job.statusCh <- job.doRemove(t.Context(), u, EventInfo{Time: when, Type: notification.ObjectRemovedDeleteMarkerCreated}, "item")
		close(job.statusCh)
		if job.monitorMirrorStatus(func() {}) {
			t.Fatal("dry-run watch failed")
		}
	})
	dec := json.NewDecoder(bytes.NewBufferString(out))
	for _, want := range []struct {
		action string
		event  notification.EventType
	}{
		{"copy", notification.ObjectCreatedPut},
		{"remove", notification.ObjectRemovedDeleteMarkerCreated},
	} {
		var msg mirrorMessage
		if err := dec.Decode(&msg); err != nil || !msg.DryRun || msg.Action != want.action || msg.EventTime != when || msg.EventType != want.event || msg.Target != "dst/bucket/item" {
			t.Fatalf("unexpected watch %s: %s", want.action, out)
		}
	}
	var stat accountStat
	if err := dec.Decode(&stat); err != nil || stat.Total != 5 || stat.Transferred != 0 || !stat.DryRun {
		t.Fatalf("unexpected watch summary: %s", out)
	}
}

func TestMirrorDryRunFailureSummary(t *testing.T) {
	// A nonempty directory marker cannot be copied to a local directory.
	server := mirrorObjectServer(t, []string{"bad/", "new"})
	dst := t.TempDir()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--dry-run", "--summary", "--skip-errors", "b4/bucket", dst)
	lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
	var stat accountStat
	if r.exitCode != 1 || len(lines) != 2 || !bytes.Contains(lines[0], []byte(`"status":"error"`)) ||
		json.Unmarshal(lines[1], &stat) != nil || stat.Status != "failure" || !stat.DryRun || stat.Total != int64(len("remote-new")) || stat.Transferred != 0 {
		t.Fatalf("expected error and failed dry-run summary: exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
		t.Fatalf("destination changed: %v, %v", entries, err)
	}
}

func TestMirrorDryRunRespectsOverwrite(t *testing.T) {
	// A target-only entry sorts before the new copy. Without --remove it
	// must not even increment the copy's cumulative operation count.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/source/":
		case r.Method == http.MethodHead && r.URL.Path == "/target/new":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			if r.URL.Path == "/source/" {
				_, _ = io.WriteString(w, `<ListBucketResult>
					<Contents><Key>changed</Key><Size>5</Size></Contents>
					<Contents><Key>metadata</Key><Size>1</Size></Contents>
					<Contents><Key>new</Key><Size>3</Size></Contents>
				</ListBucketResult>`)
			} else {
				_, _ = io.WriteString(w, `<ListBucketResult>
					<Contents><Key>backup</Key><Size>7</Size></Contents>
					<Contents><Key>changed</Key><Size>2</Size></Contents>
					<Contents><Key>metadata</Key><Size>1</Size></Contents>
				</ListBucketResult>`)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, flag := range []string{"--dry-run", "--fake"} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", flag, "--attr", "owner=new", "b4/source/", "b4/target/")
		lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
		var stat accountStat
		if r.exitCode != 0 || json.Unmarshal(lines[len(lines)-1], &stat) != nil || !stat.DryRun || stat.Total != 3 || stat.Transferred != 0 {
			t.Fatalf("%s: exit=%d stdout=%s stderr=%s", flag, r.exitCode, r.stdout, r.stderr)
		}
		var actions, skipped int
		for _, line := range lines[:len(lines)-1] {
			if bytes.Contains(line, []byte("Overwrite not allowed")) {
				skipped++
				continue
			}
			var msg mirrorMessage
			if json.Unmarshal(line, &msg) != nil || msg.Action != "copy" || msg.Target != "b4/target/new" || msg.TotalCount != 1 || msg.TotalSize != 3 {
				t.Fatalf("unexpected action: %s", line)
			}
			actions++
		}
		if actions != 1 || skipped != 2 {
			t.Fatalf("expected one copy and two overwrite diagnostics: %s", r.stdout)
		}
	}
}

func TestMirrorSiteRemovalReports(t *testing.T) {
	// Both modes must inventory the same versions. The delete response
	// reverses them and identifies the marker only by its key and ID.
	for _, tc := range []struct {
		name                                                  string
		dry, text, summary, empty, rejectObject, rejectBucket bool
	}{
		{name: "preview", dry: true},
		{name: "removed"},
		{name: "preview text", dry: true, text: true},
		{name: "removed text", text: true},
		{name: "preview empty", dry: true, empty: true},
		{name: "removed empty", empty: true},
		{name: "preview summary", dry: true, summary: true},
		{name: "removed summary", summary: true},
		{name: "object failure", rejectObject: true},
		{name: "bucket failure", rejectBucket: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists, batches, buckets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/":
					io.WriteString(w, "<ListAllMyBucketsResult><Buckets>")
					if buckets.Load() == 0 || tc.rejectBucket {
						io.WriteString(w, "<Bucket><Name>archive</Name></Bucket>")
					}
					io.WriteString(w, "</Buckets></ListAllMyBucketsResult>")
				case r.Method == http.MethodGet && r.URL.Path == "/archive/" && r.URL.Query().Has("versions"):
					lists.Add(1)
					io.WriteString(w, "<ListVersionsResult>")
					if !tc.empty {
						io.WriteString(w, `<DeleteMarker><Key>dir//old</Key><VersionId>v2</VersionId><IsLatest>true</IsLatest></DeleteMarker>
							<Version><Key>dir//old</Key><VersionId>v1</VersionId><Size>4</Size></Version>
							<Version><Key>folder/</Key><VersionId>null</VersionId><IsLatest>true</IsLatest></Version>`)
					}
					io.WriteString(w, "</ListVersionsResult>")
				case r.Method == http.MethodPost && r.URL.Path == "/archive/" && r.URL.Query().Has("delete"):
					batches.Add(1)
					var request struct {
						Keys []string `xml:"Object>Key"`
						IDs  []string `xml:"Object>VersionId"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&request); err != nil ||
						!slices.Equal(request.Keys, []string{"dir//old", "dir//old", "folder/"}) ||
						!slices.Equal(request.IDs, []string{"v2", "v1", "null"}) {
						t.Errorf("unexpected removal: %+v, %v", request, err)
					}
					io.WriteString(w, `<DeleteResult><Deleted><Key>folder/</Key><VersionId>null</VersionId></Deleted>`)
					if tc.rejectObject {
						io.WriteString(w, `<Error><Key>dir//old</Key><VersionId>v1</VersionId><Code>AccessDenied</Code><Message>protected</Message></Error>`)
					} else {
						io.WriteString(w, `<Deleted><Key>dir//old</Key><VersionId>v1</VersionId></Deleted>`)
					}
					io.WriteString(w, `<Deleted><Key>dir//old</Key><VersionId>v2</VersionId></Deleted></DeleteResult>`)
				case r.Method == http.MethodDelete && r.URL.Path == "/archive/":
					buckets.Add(1)
					if tc.rejectBucket {
						w.WriteHeader(http.StatusForbidden)
						io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>protected</Message></Error>")
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					// Re-listing current keys after planning the entire bucket
					// would report folder/ twice.
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			args := []string{"--no-color"}
			if !tc.text {
				args = append(args, "--json")
			}
			args = append(args, "mirror", "--remove")
			if tc.dry {
				args = append(args, "--dry-run")
			}
			if tc.summary {
				args = append(args, "--summary")
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, t.TempDir(), "b4/")...)
			failed := tc.rejectBucket || tc.rejectObject
			var wantBatches, wantBuckets int32
			if !tc.dry && !tc.empty {
				wantBatches = 1
			}
			if !tc.dry && !tc.rejectObject {
				wantBuckets = 1
			}
			if (r.exitCode == 0) == failed || lists.Load() != 1 || batches.Load() != wantBatches || buckets.Load() != wantBuckets {
				t.Fatalf("exit=%d lists=%d batches=%d buckets=%d stdout=%s stderr=%s", r.exitCode, lists.Load(), batches.Load(), buckets.Load(), r.stdout, r.stderr)
			}
			if tc.text {
				verb := "Removed "
				if tc.dry {
					verb = "DRYRUN: Removing "
				}
				for _, target := range []string{"delete marker `b4/archive/dir//old` (versionId=v2)", "`b4/archive/dir//old` (versionId=v1)", "`b4/archive/folder/` (versionId=null)", "bucket `b4/archive`"} {
					if bytes.Count(r.stdout, []byte(verb+target)) != 1 {
						t.Errorf("missing or repeated %q: %s", verb+target, r.stdout)
					}
				}
				return
			}
			lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
			if !failed {
				var stat accountStat
				if json.Unmarshal(lines[len(lines)-1], &stat) != nil || stat.Status != "success" || stat.DryRun != tc.dry || stat.Transferred != 0 || stat.Total != 0 {
					t.Fatalf("unexpected summary: %s", r.stdout)
				}
				lines = lines[:len(lines)-1]
			} else if !bytes.Contains(lines[len(lines)-1], []byte(`"status":"error"`)) {
				t.Fatalf("missing removal error: %s", r.stdout)
			} else {
				lines = lines[:len(lines)-1]
			}
			want := map[string]string{}
			if !tc.summary {
				if !failed {
					want[""] = "b4/archive"
				}
				if !tc.empty {
					want["v2"], want["null"] = "b4/archive/dir//old", "b4/archive/folder/"
					if !tc.rejectObject {
						want["v1"] = "b4/archive/dir//old"
					}
				}
			}
			for i, line := range lines {
				var msg mirrorMessage
				if json.Unmarshal(line, &msg) != nil || msg.Status != "success" || msg.DryRun != tc.dry ||
					(msg.Action == "remove") != tc.dry || msg.TotalCount != int64(i+1) || msg.Target == "" ||
					msg.Target != want[msg.VersionID] || msg.IsDeleteMarker != (msg.VersionID == "v2") {
					t.Fatalf("unexpected action: %s", r.stdout)
				}
				if msg.VersionID == "" {
					if msg.EventType != notification.BucketRemovedAll || i != len(lines)-1 {
						t.Fatalf("expected bucket removal last: %s", r.stdout)
					}
				} else if msg.EventType != notification.ObjectRemovedDelete {
					t.Fatalf("unexpected event: %s", line)
				}
				delete(want, msg.VersionID)
			}
			if len(want) != 0 {
				t.Errorf("missing removals %v: %s", want, r.stdout)
			}
		})
	}
}

func TestMirrorDryRunLocalDirectoryRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, exclude     string
		files, dirs, want []string
	}{
		{name: "excluded file", exclude: "*.txt", files: []string{"parent/keep.txt"}},
		{name: "partial transfer", files: []string{"parent/file.part.minio"}},
		{name: "retained descendant", exclude: "*.txt", files: []string{"parent/inner/keep.txt", "parent/inner/old", "parent/old"}, want: []string{"parent/inner/old", "parent/old"}},
		{name: "excluded directory", exclude: "parent/", dirs: []string{"parent"}},
		{name: "excluded child directory", exclude: "parent/empty", dirs: []string{"parent/empty", "parent/other"}, want: []string{"parent/other/"}},
		{name: "excluded subtree", exclude: "parent/inner/*", files: []string{"parent/inner/keep", "parent/other/old"}, want: []string{"parent/other/", "parent/other/old"}},
		{name: "empty", dirs: []string{"parent/inner"}, want: []string{"parent/", "parent/inner/"}},
		{name: "all selected", files: []string{"a/b/c", "a/b/d", "a/z", "a.b/y", "a.b/z"}, want: []string{"a.b/", "a.b/y", "a.b/z", "a/", "a/b/", "a/b/c", "a/b/d", "a/z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			for _, dir := range tc.dirs {
				if err := os.MkdirAll(filepath.Join(dst, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range tc.files {
				name := filepath.Join(dst, file)
				if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, []byte("backup"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, dry := range []bool{true, false} {
				args := []string{"--json", "mirror", "--remove", "--overwrite", "--max-workers", "4"}
				if dry {
					args = append(args, "--dry-run")
				}
				if tc.exclude != "" {
					args = append(args, "--exclude", tc.exclude)
				}
				r := runCLI(t, "", nil, append(args, src, dst)...)
				if r.exitCode != 0 {
					t.Fatalf("dry=%t exit=%d stdout=%s stderr=%s", dry, r.exitCode, r.stdout, r.stderr)
				}
				var got []string
				dec := json.NewDecoder(bytes.NewReader(r.stdout))
				for dec.More() {
					var msg mirrorMessage
					if err := dec.Decode(&msg); err != nil || msg.Status != "success" || msg.DryRun != dry {
						t.Fatalf("invalid output: %v, %s", err, r.stdout)
					}
					if msg.Target != "" {
						if msg.EventType != notification.ObjectRemovedDelete || (msg.Action == "remove") != dry {
							t.Fatalf("unexpected removal: %s", r.stdout)
						}
						got = append(got, strings.TrimPrefix(filepath.ToSlash(msg.Target), filepath.ToSlash(dst)+"/"))
					}
				}
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("dry=%t removals=%q, want %q", dry, got, tc.want)
				}
				for _, file := range tc.files {
					data, err := os.ReadFile(filepath.Join(dst, file))
					if !dry && slices.Contains(tc.want, file) {
						if !os.IsNotExist(err) {
							t.Fatalf("%q survived removal: %v", file, err)
						}
					} else if err != nil || string(data) != "backup" {
						t.Fatalf("dry=%t %q changed: %q, %v", dry, file, data, err)
					}
				}
				for _, dir := range tc.dirs {
					_, err := os.Stat(filepath.Join(dst, dir))
					if os.IsNotExist(err) != (!dry && slices.Contains(tc.want, dir+"/")) || err != nil && !os.IsNotExist(err) {
						t.Fatalf("dry=%t unexpected directory state for %q: %v", dry, dir, err)
					}
				}
			}
		})
	}
}

func TestMirrorDryRunKeepsParentAfterFailedCheck(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			io.WriteString(w, "<ListBucketResult/>")
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/parent/inner/keep":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	dst := t.TempDir()
	inner := filepath.Join(dst, "parent", "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"keep", "old"} {
		if err := os.WriteFile(filepath.Join(inner, file), []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--dry-run", "--skip-errors", "b4/bucket/", dst)
	if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(`"status":"error"`)) ||
		bytes.Count(r.stdout, []byte(`"action":"remove"`)) != 1 || !bytes.Contains(r.stdout, []byte(`/parent/inner/old"`)) {
		t.Fatalf("expected only the verified child: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	if entries, err := os.ReadDir(inner); err != nil || len(entries) != 2 {
		t.Fatalf("destination changed: %v, %v", entries, err)
	}
}
