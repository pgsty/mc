// Copyright (c) 2026 Chen Shi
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
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	checkv1 "gopkg.in/check.v1"
)

func (s *TestSuite) TestMirrorListsEmptyDirectoriesAndFiles(c *checkv1.C) {
	sourceRoot, err := os.MkdirTemp(os.TempDir(), "mirror-source-")
	c.Assert(err, checkv1.IsNil)
	defer os.RemoveAll(sourceRoot)

	targetRoot, err := os.MkdirTemp(os.TempDir(), "mirror-target-")
	c.Assert(err, checkv1.IsNil)
	defer os.RemoveAll(targetRoot)

	emptyDir := filepath.Join(sourceRoot, "empty")
	nestedEmptyDir := filepath.Join(sourceRoot, "parent", "nested-empty")
	nonEmptyDir := filepath.Join(sourceRoot, "non-empty")
	for _, dir := range []string{emptyDir, nestedEmptyDir, nonEmptyDir} {
		c.Assert(os.MkdirAll(dir, 0o755), checkv1.IsNil)
	}
	for _, file := range []string{
		filepath.Join(sourceRoot, "empty-file"),
		filepath.Join(nonEmptyDir, "nested-empty-file"),
	} {
		c.Assert(os.WriteFile(file, nil, 0o644), checkv1.IsNil)
	}
	targetOnlyDir := filepath.Join(targetRoot, "target-only-empty")
	c.Assert(os.MkdirAll(targetOnlyDir, 0o755), checkv1.IsNil)

	source, fsErr := fsNew(sourceRoot + string(filepath.Separator))
	c.Assert(fsErr, checkv1.IsNil)
	target, fsErr := fsNew(targetRoot + string(filepath.Separator))
	c.Assert(fsErr, checkv1.IsNil)

	directories := make(map[string]bool)
	files := make(map[string]int64)
	for content := range source.List(globalContext, ListOptions{
		Recursive:        true,
		ShowDir:          DirNone,
		IncludeEmptyDirs: true,
	}) {
		c.Assert(content.Err, checkv1.IsNil)
		if content.Type.IsDir() {
			directories[content.URL.Path] = true
			continue
		}
		if content.Type.IsRegular() {
			files[filepath.Clean(content.URL.Path)] = content.Size
		}
	}
	c.Assert(directories, checkv1.DeepEquals, map[string]bool{
		emptyDir + string(filepath.Separator):       true,
		nestedEmptyDir + string(filepath.Separator): true,
	})
	c.Assert(files, checkv1.DeepEquals, map[string]int64{
		filepath.Join(sourceRoot, "empty-file"):         0,
		filepath.Join(nonEmptyDir, "nested-empty-file"): 0,
	})

	first := make(map[string]bool)
	second := make(map[string]bool)
	for diff := range objectDifference(context.Background(), source, target, mirrorOptions{includeEmptyDirs: true}) {
		c.Assert(diff.Error, checkv1.IsNil)
		switch diff.Diff {
		case differInFirst:
			first[diff.FirstURL] = true
		case differInSecond:
			second[diff.SecondURL] = true
		default:
			c.Fatalf("unexpected mirror difference: %v", diff.Diff)
		}
	}
	c.Assert(first, checkv1.DeepEquals, map[string]bool{
		emptyDir + string(filepath.Separator):           true,
		nestedEmptyDir + string(filepath.Separator):     true,
		filepath.Join(sourceRoot, "empty-file"):         true,
		filepath.Join(nonEmptyDir, "nested-empty-file"): true,
	})
	c.Assert(second, checkv1.DeepEquals, map[string]bool{
		targetOnlyDir + string(filepath.Separator): true,
	})
}

func TestMirrorRemoveWithDirectorySymlink(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(source, "a")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	for _, dir := range []string{source, target} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("same"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(target, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--max-workers", "1", source, target)
	if result.exitCode != 0 || bytes.Contains(result.stdout, []byte("a.txt")) {
		t.Fatalf("mirror must leave the matching file alone: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	data, err := os.ReadFile(filepath.Join(target, "a.txt"))
	if err != nil || string(data) != "same" {
		t.Fatalf("a.txt after mirror: %q, %v", data, err)
	}
}

func TestDiffIgnoresLocalEmptyDirectories(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "diff", source, target)
	if result.exitCode != 0 || len(bytes.TrimSpace(result.stdout)) != 0 {
		t.Fatalf("diff exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
}

func TestMirrorDirectoryKeyOrder(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "a.b", "a0"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := fsNew(filepath.ToSlash(root) + "/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for entry := range client.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true}) {
		if entry.Err != nil {
			t.Fatal(entry.Err)
		}
		keys = append(keys, filepath.ToSlash(strings.TrimPrefix(entry.URL.Path, client.GetURL().Path)))
	}
	if want := []string{"a.b/", "a.txt", "a/", "a0/"}; !slices.Equal(keys, want) {
		t.Fatalf("keys in merge order: got %v, want %v", keys, want)
	}
}

func TestMirrorRemoveKeepsParentOfIncomingFile(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	for _, root := range []string{source, target} {
		if err := os.Mkdir(filepath.Join(root, "parent"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "parent", "child"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--max-workers", "1", source, target)
	if result.exitCode != 0 || bytes.Contains(result.stdout, []byte(`"source":""`)) {
		t.Fatalf("unexpected removal: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	if data, err := os.ReadFile(filepath.Join(target, "parent", "child")); err != nil || string(data) != "data" {
		t.Fatalf("child after mirror: %q, %v", data, err)
	}
}

func TestMirrorAliasRootEmptyBucket(t *testing.T) {
	const bucket = "app"
	const sibling = bucket + "-1"
	var exists, reversed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			buckets := "<Bucket><Name>" + sibling + "</Name></Bucket>"
			if exists.Load() {
				first := "<Bucket><Name>" + bucket + "</Name></Bucket>"
				if reversed.Load() {
					buckets += first
				} else {
					buckets = first + buckets
				}
			}
			_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets>"+buckets+"</Buckets></ListAllMyBucketsResult>")
		case r.Method == http.MethodPut && strings.Trim(r.URL.Path, "/") == bucket:
			if exists.Swap(true) {
				t.Error("attempted to create the existing bucket")
			}
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type") &&
			(strings.Trim(r.URL.Path, "/") == sibling || (strings.Trim(r.URL.Path, "/") == bucket && exists.Load())):
			_, _ = io.WriteString(w, "<ListBucketResult/>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mirror := func(t *testing.T, args ...string) {
		t.Helper()
		result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "mirror"}, args...)...)
		if result.exitCode != 0 {
			t.Fatalf("mirror %v: exit=%d stdout=%s stderr=%s", args, result.exitCode, result.stdout, result.stderr)
		}
	}
	t.Run("upload", func(t *testing.T) {
		source := t.TempDir()
		for _, name := range []string{bucket, sibling} {
			if err := os.Mkdir(filepath.Join(source, name), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		mirror(t, source, "b4")
		if !exists.Load() {
			t.Fatal("empty bucket was not created")
		}
		mirror(t, "--remove", source, "b4/")
		reversed.Store(true)
		mirror(t, "--remove", source, "b4/")
		reversed.Store(false)
	})
	t.Run("download", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		for _, name := range []string{bucket, "orphan"} {
			if err := os.Mkdir(filepath.Join(target, name), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(target, bucket)
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		mirror(t, "--remove", "b4", target)
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("existing bucket directory changed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(target, "orphan")); !os.IsNotExist(err) {
			t.Fatalf("target-only directory survived --remove: %v", err)
		}
		newTarget := filepath.Join(target, "new")
		result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "b4", newTarget)
		if result.exitCode == 0 {
			t.Fatalf("accepted a missing --remove destination: %s", result.stdout)
		}
		mirror(t, "--dry-run", "b4/", newTarget)
		if _, err := os.Stat(newTarget); !os.IsNotExist(err) {
			t.Fatalf("dry run changed the target: %v", err)
		}
		mirror(t, "--exclude-bucket", "*-1", "b4/", newTarget)
		if info, err := os.Stat(filepath.Join(newTarget, bucket)); err != nil || !info.IsDir() {
			t.Fatalf("missing directory for empty bucket: %v", err)
		}
		if _, err := os.Stat(filepath.Join(newTarget, sibling)); !os.IsNotExist(err) {
			t.Fatalf("excluded bucket directory: %v", err)
		}
	})
	t.Run("conflicting local file", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		path := filepath.Join(target, bucket)
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--summary", "b4", target)
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("mkdir failure: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Fatalf("file in place of local bucket directory: %q, %v", data, err)
		}
	})
	t.Run("bucket spelling on the target volume", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		upper := filepath.Join(target, strings.ToUpper(bucket))
		if err := os.Mkdir(upper, 0o750); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(upper)
		if err != nil {
			t.Fatal(err)
		}
		lower := filepath.Join(target, bucket)
		_, err = os.Stat(lower)
		shared := err == nil
		mirror(t, "--remove", "b4", target)
		after, err := os.Stat(lower)
		if err != nil || !after.IsDir() {
			t.Fatalf("bucket directory missing: %v", err)
		}
		if shared {
			if !os.SameFile(before, after) {
				t.Fatal("replaced the existing bucket directory")
			}
		} else if _, err := os.Stat(upper); !os.IsNotExist(err) {
			t.Fatalf("distinct target-only directory survived: %v", err)
		}
	})
	t.Run("source file at a remote bucket path", func(t *testing.T) {
		exists.Store(true)
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, bucket), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--summary", "--exclude-bucket", sibling, source, "b4")
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("unreported bucket conflict: exit=%d stdout=%s", result.exitCode, result.stdout)
		}
	})
	t.Run("object and bucket exclusions", func(t *testing.T) {
		exists.Store(false)
		source, target := t.TempDir(), t.TempDir()
		if err := os.Mkdir(filepath.Join(source, bucket), 0o700); err != nil {
			t.Fatal(err)
		}
		mirror(t, "--exclude", "*", source, "b4")
		if !exists.Load() {
			t.Fatal("object filter suppressed bucket creation on upload")
		}
		orphan := filepath.Join(target, "orphan")
		if err := os.Mkdir(orphan, 0o700); err != nil {
			t.Fatal(err)
		}
		mirror(t, "--remove", "--exclude", "*", "--exclude-bucket", sibling, "b4", target)
		if st, err := os.Stat(filepath.Join(target, bucket)); err != nil || !st.IsDir() {
			t.Fatalf("object filter suppressed bucket creation on download: %v", err)
		}
		for _, missing := range []string{orphan, filepath.Join(target, sibling)} {
			if _, err := os.Stat(missing); !os.IsNotExist(err) {
				t.Fatalf("unexpected bucket directory %s: %v", missing, err)
			}
		}
	})
}

func TestMirrorLostFoundPermissions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   os.FileMode
		hidden bool
	}{
		{"readable", 0o700, false},
		{"neither read nor search", 0, true},
		{"search only", 0o111, true},
		{"read only", 0o400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, target := t.TempDir(), t.TempDir()
			dir := filepath.Join("parent", "nested", lostFoundDir)
			sourceDir, targetDir := filepath.Join(source, dir), filepath.Join(target, dir)
			for _, d := range []string{sourceDir, targetDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(sourceDir, "recovered")
			backup := filepath.Join(targetDir, "backup")
			for path, data := range map[string]string{file: "recovered bytes", backup: "existing backup", filepath.Join(source, "z-keep"): "sibling"} {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hidden {
				requireUnreadableMirrorDir(t, sourceDir, file, tc.mode)
			}
			result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", source, target)
			if result.exitCode != 0 {
				t.Fatalf("mirror failed: %s %s", result.stdout, result.stderr)
			}
			if data, err := os.ReadFile(filepath.Join(target, "z-keep")); err != nil || string(data) != "sibling" {
				t.Fatalf("sibling after recovery directory: %q, %v", data, err)
			}
			copied, copyErr := os.ReadFile(filepath.Join(targetDir, "recovered"))
			saved, backupErr := os.ReadFile(backup)
			if tc.hidden {
				if !os.IsNotExist(copyErr) || backupErr != nil || string(saved) != "existing backup" {
					t.Fatalf("unreadable subtree: copied=%q (%v), backup=%q (%v)", copied, copyErr, saved, backupErr)
				}
			} else if copyErr != nil || string(copied) != "recovered bytes" || !os.IsNotExist(backupErr) {
				t.Fatalf("readable subtree: copied=%q (%v), backup=%q (%v)", copied, copyErr, saved, backupErr)
			}
		})
	}
}

func requireUnreadableMirrorDir(t *testing.T, dir, child string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX directory permissions")
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, readErr := os.ReadDir(dir)
	_, searchErr := os.Stat(child)
	if readErr == nil && searchErr == nil {
		t.Skip("test user can still enumerate and search this directory")
	}
	if !os.IsPermission(readErr) && !os.IsPermission(searchErr) {
		t.Fatalf("failed to establish denied directory access: %v, %v", readErr, searchErr)
	}
}

func TestMirrorRemoveIntoMissingLocalDirectory(t *testing.T) {
	source, parent := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "keep")
	if err := os.WriteFile(sibling, []byte("out of scope"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "new", "nested")
	result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", source, target)
	if result.exitCode != 0 {
		t.Fatalf("missing local destination: %s %s", result.stdout, result.stderr)
	}
	for path, want := range map[string]string{filepath.Join(target, "file"): "data", sibling: "out of scope"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", path, got, err)
		}
	}
}

func TestMirrorReadableRecoveryRespectsOverwrite(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	incoming := filepath.Join(source, "LOST+FOUND", "item")
	existing := filepath.Join(target, lostFoundDir, "item")
	for file, contents := range map[string]string{incoming: "incoming bytes", existing: "original"} {
		if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upper := filepath.Join(target, "LOST+FOUND", "item")
	_, statErr := os.Stat(upper)
	if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatal(statErr)
	}
	for _, overwrite := range []bool{false, true} {
		args := []string{"--json", "mirror"}
		if overwrite {
			args = append(args, "--overwrite")
		}
		result := runChecksumVerifyCLI(t, "http://localhost", nil, append(args, source, target)...)
		if result.exitCode != 0 {
			t.Fatalf("overwrite=%t: %s %s", overwrite, result.stdout, result.stderr)
		}
		wantLower, wantUpper := "original", "incoming bytes"
		if statErr == nil {
			if overwrite {
				wantLower = wantUpper
			} else {
				wantUpper = wantLower
			}
		}
		for file, want := range map[string]string{upper: wantUpper, existing: wantLower} {
			if got, err := os.ReadFile(file); err != nil || string(got) != want {
				t.Fatalf("overwrite=%t %s: got %q, want %q (%v)", overwrite, file, got, want, err)
			}
		}
	}
}

func TestMirrorFinderDirectoryAndFile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin Finder metadata")
	}
	source, target := t.TempDir(), t.TempDir()
	name := filepath.Join("mine.DS_Store", "rescued")
	if err := os.Mkdir(filepath.Join(source, "mine.DS_Store"), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{filepath.Join(source, name): "recovered", filepath.Join(source, ".DS_Store"): "metadata"} {
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	result := runChecksumVerifyCLI(t, "http://localhost", nil, "--json", "mirror", source, target)
	if result.exitCode != 0 {
		t.Fatalf("mirror: %s %s", result.stdout, result.stderr)
	}
	if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != "recovered" {
		t.Fatalf("Finder-named directory content: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(target, ".DS_Store")); !os.IsNotExist(err) {
		t.Fatalf("Finder metadata file was copied: %v", err)
	}
}

func TestMirrorRemoveProtectsIgnoredSubtree(t *testing.T) {
	local := t.TempDir()
	ignored := filepath.Join(local, "dir", "lost+found")
	if err := os.MkdirAll(ignored, 0o700); err != nil {
		t.Fatal(err)
	}
	localCopy := filepath.Join(ignored, "recovered")
	if err := os.WriteFile(localCopy, []byte("local copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireUnreadableMirrorDir(t, ignored, localCopy, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.Trim(r.URL.Path, "/") == "backup" {
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
			_, _ = io.WriteString(w, `<ListBucketResult>
				<Contents><Key>dir/lost+found/recovered</Key><Size>4</Size></Contents>
			</ListBucketResult>`)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	defer server.Close()
	for _, paths := range [][2]string{{local, "b4/backup"}, {"b4/backup", local}} {
		result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", paths[0], paths[1])
		if result.exitCode != 0 {
			t.Fatalf("mirror %v: stdout=%s stderr=%s", paths, result.stdout, result.stderr)
		}
	}
	if err := os.Chmod(ignored, 0o700); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(localCopy); err != nil || string(data) != "local copy" {
		t.Fatalf("ignored local file changed: %q, %v", data, err)
	}
}

func TestMirrorMissingSourceDoesNotRemove(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "saved"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := fsNew(filepath.Join(t.TempDir(), "gone") + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	dest, err := fsNew(target + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	var failed bool
	for diff := range objectDifference(t.Context(), source, dest, mirrorOptions{includeEmptyDirs: true, isRemove: true}) {
		if diff.Error == nil {
			t.Fatalf("incomplete source listing produced a difference: %+v", diff)
		}
		failed = true
	}
	if !failed {
		t.Fatal("missing source was reported as empty")
	}
}

func TestMirrorSkippedEntriesOnVolume(t *testing.T) {
	dir := t.TempDir()
	local := *newClientURL(dir)
	recovery := filepath.Join(dir, lostFoundDir)
	if err := os.Mkdir(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(recovery, "item")
	if err := os.WriteFile(sentinel, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ordinary-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(dir, "LOST+FOUND"))
	shared := statErr == nil
	var scan mirrorScan
	for _, key := range []string{"lost+found/item", "LOST+FOUND/item", "ordinary-file/LOST+FOUND/item", "absent/lost+found/item"} {
		if got, err := scan.hides(local, key); got || err != nil {
			t.Fatalf("visible or absent %q: hidden=%t err=%v", key, got, err)
		}
	}
	requireUnreadableMirrorDir(t, recovery, sentinel, 0)
	client, err := fsNew(dir + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	for entry := range client.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true, mirrorScan: &scan}) {
		if entry.Err != nil {
			t.Fatal(entry.Err)
		}
	}
	// The scan that missed the subtree must protect it until its diff ends.
	if hidden, err := new(mirrorScan).hides(local, "LOST+FOUND/item"); err != nil || hidden != shared {
		t.Fatalf("case variant on this volume: hidden=%t err=%v", hidden, err)
	}
	if err := os.Chmod(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	if hidden, err := scan.hides(local, "lost+found/item"); err != nil || !hidden {
		t.Fatalf("forgot an incomplete listing: hidden=%t err=%v", hidden, err)
	}
	if hidden, err := scan.hides(local, "LOST+FOUND/item"); err != nil || hidden != shared {
		t.Fatalf("forgot volume identity after chmod: hidden=%t err=%v", hidden, err)
	}
	if hidden, err := new(mirrorScan).hides(local, "lost+found/item"); err != nil || hidden {
		t.Fatalf("readable again in next scan: hidden=%t err=%v", hidden, err)
	}
}

func TestMirrorOrphanBucketVersionListing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		denied bool
	}{{"protected versions", false}, {"listing error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var versionLists atomic.Int32
			var removed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/":
					_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>backup</Name></Bucket></Buckets></ListAllMyBucketsResult>")
				case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
					versionLists.Add(1)
					if tc.denied && r.URL.Query().Get("key-marker") == "" {
						_, _ = io.WriteString(w, "<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>mid</NextKeyMarker><NextVersionIdMarker>v1</NextVersionIdMarker><Version><Key>early</Key><VersionId>v1</VersionId></Version></ListVersionsResult>")
						return
					}
					if tc.denied {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>version listing denied</Message></Error>")
						return
					}
					_, _ = io.WriteString(w, `<ListVersionsResult>
						<Version><Key>archive/lost+found/keep.txt</Key><VersionId>previous</VersionId></Version>
						<Version><Key>dir.bak/</Key><Size>27</Size><VersionId>old-marker-bytes</VersionId></Version>
						<DeleteMarker><Key>dir.bak/</Key><VersionId>remove-marker</VersionId></DeleteMarker>
						<Version><Key>archive/lost+found/ordinary</Key><VersionId>stale</VersionId></Version>
						<DeleteMarker><Key>keep.txt</Key><VersionId>marker</VersionId><IsLatest>true</IsLatest></DeleteMarker>
					</ListVersionsResult>`)
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					var request struct {
						Objects []struct {
							Key       string
							VersionID string `xml:"VersionId"`
						} `xml:"Object"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Objects) != 1 ||
						request.Objects[0].Key != "archive/lost+found/ordinary" || request.Objects[0].VersionID != "" {
						t.Errorf("unexpected version deletion: %+v, %v", request.Objects, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					removed.Store(true)
					_, _ = io.WriteString(w, `<DeleteResult><Deleted><Key>archive/lost+found/ordinary</Key></Deleted></DeleteResult>`)
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>archive/lost+found/ordinary</Key><Size>3</Size></Contents></ListBucketResult>")
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--exclude", "*/keep.txt", "--exclude", "*.bak", t.TempDir(), "b4")
			if (result.exitCode != 0) != tc.denied || versionLists.Load() == 0 || (tc.denied && versionLists.Load() < 2) || removed.Load() == tc.denied {
				t.Fatalf("version listing: exit=%d requests=%d removed=%t stdout=%s", result.exitCode, versionLists.Load(), removed.Load(), result.stdout)
			}
		})
	}
}
