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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7/pkg/set"
)

func TestMirrorPrunesOnlyObsoleteLocalDirectories(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(src, "empty"), filepath.Join(dst, "empty"), filepath.Join(dst, "old/deep/tree"), filepath.Join(dst, "old.bak")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"empty/stale", "old/deep/tree/last"} {
		if err := os.WriteFile(filepath.Join(dst, name), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	empty, err := os.Stat(filepath.Join(dst, "empty"))
	if err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--exclude", "*.bak", src, dst)
	after, err := os.Stat(filepath.Join(dst, "empty"))
	if r.exitCode != 0 || err != nil || !os.SameFile(empty, after) {
		t.Fatalf("exit=%d dir=%v err=%v: %s", r.exitCode, after, err, r.stdout)
	}
	if _, err := os.Stat(filepath.Join(dst, "old")); !os.IsNotExist(err) {
		t.Fatalf("orphan survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "old.bak")); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorRemappedBucketOrder(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ZEBRA", "alpha"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "zebra")); os.IsNotExist(err) {
		t.Skip("requires a case-insensitive volume")
	}
	entries, err := readDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := useBucketNames(dir, entries, set.CreateStringSet("zebra", "alpha")); err != nil {
		t.Fatal(err)
	}
	if entries[0].Name() != "alpha" || entries[1].Name() != "zebra" {
		t.Fatalf("object listing order: %v, %v", entries[0].Name(), entries[1].Name())
	}
}

func TestMirrorSkippedEntryChangesDuringScan(t *testing.T) {
	root := t.TempDir()
	recovery := filepath.Join(root, lostFoundDir)
	if err := os.Mkdir(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(recovery, "fresh")
	if err := os.WriteFile(fresh, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(root, ".DS_Store")
	if err := os.WriteFile(leaf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := fsNew(root + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	var scan mirrorScan
	for c := range client.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true, mirrorScan: &scan}) {
		if c.Err != nil {
			t.Fatal(c.Err)
		}
	}
	requireUnreadableMirrorDir(t, recovery, fresh, 0)
	if hidden, err := scan.hides(client.GetURL(), "lost+found/stale"); err != nil || !hidden {
		t.Fatalf("revoked directory: hidden=%t err=%v", hidden, err)
	}
	if runtime.GOOS == "darwin" {
		if err := os.Remove(leaf); err != nil {
			t.Fatal(err)
		}
		if hidden, err := scan.hides(client.GetURL(), ".DS_Store"); err != nil || !hidden {
			t.Fatalf("disappeared metadata: hidden=%t err=%v", hidden, err)
		}
	}
}

// Serve a sorted S3 listing independently of the host volume's filename rules.
func mirrorObjectServer(t *testing.T, keys []string) *httptest.Server {
	t.Helper()
	keys = slices.Sorted(slices.Values(keys))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			_, _ = io.WriteString(w, "<ListBucketResult>")
			for _, k := range keys {
				fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size></Contents>", k, len("remote-"+k))
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			k := strings.TrimPrefix(r.URL.Path, "/bucket/")
			if !slices.Contains(keys, k) {
				t.Errorf("unexpected key: %s", k)
				w.WriteHeader(404)
				return
			}
			http.ServeContent(w, r, k, time.Unix(1, 0), strings.NewReader("remote-"+k))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestMirrorRemoveLocalNameCollisions(t *testing.T) {
	for _, tc := range []struct {
		name, local string
		keys        []string
	}{
		{"upper source first", "a.txt", []string{"A.txt"}},
		{"lower source last", "A.txt", []string{"a.txt"}},
		{"two sources and existing file", "A.txt", []string{"A.txt", "a.txt"}},
		{"two new sources", "", []string{"A.txt", "a.txt"}},
		{"directory spelling", "lost+found/saved", []string{"LOST+FOUND/saved"}},
	} {
		for _, overwrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/overwrite=%t", tc.name, overwrite), func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "probe"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := os.Stat(filepath.Join(root, "PROBE"))
				folds := err == nil
				if err := os.Remove(filepath.Join(root, "probe")); err != nil {
					t.Fatal(err)
				}
				keys := append(slices.Clone(tc.keys), "M1", "M2", "M3")
				server := mirrorObjectServer(t, keys)
				var old os.FileInfo
				local := filepath.Join(root, tc.local)
				if tc.local != "" {
					if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(local, []byte("original"), 0o600); err != nil {
						t.Fatal(err)
					}
					old, err = os.Stat(local)
					if err != nil {
						t.Fatal(err)
					}
				}
				args := []string{"--json", "mirror", "--remove", "--summary", "--max-workers", "1"}
				if overwrite {
					args[len(args)-1] = "4"
					args = append(args, "--overwrite")
				}
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket", root)...)
				if folds {
					excluded := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--exclude", "*", "b4/bucket", root)
					if excluded.exitCode != 0 {
						t.Fatalf("fully excluded collision: %s", excluded.stdout)
					}
				}
				if folds {
					if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same local entry")) {
						t.Fatalf("exit=%d out=%s err=%s", r.exitCode, r.stdout, r.stderr)
					}
					if tc.local == "" {
						if _, err := os.Stat(filepath.Join(root, tc.keys[0])); !os.IsNotExist(err) {
							t.Fatalf("ambiguous new file: %v", err)
						}
					} else {
						got, err := os.ReadFile(local)
						now, statErr := os.Stat(local)
						if err != nil || statErr != nil || !os.SameFile(old, now) || string(got) != "original" {
							t.Fatalf("original changed: %q, %v, %v", got, err, statErr)
						}
					}
				} else if r.exitCode != 0 {
					t.Fatalf("distinct names failed: %s %s", r.stdout, r.stderr)
				}
				for i := 1; i <= 3; i++ {
					k := "M" + strconv.Itoa(i)
					got, err := os.ReadFile(filepath.Join(root, k))
					if err != nil || string(got) != "remote-"+k {
						t.Fatalf("healthy %s: %q, %v", k, got, err)
					}
				}
			})
		}
	}
}

// Exercise the actual test volume. Some kernels expose the operation but
// the backing filesystem declines it.
func testMirrorExclusiveDirectory(t *testing.T) bool {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("src", 0o700); err != nil {
		t.Fatal(err)
	}
	err = mirrorRenameExclusive(root, "src", root, "dst")
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func TestMirrorReplaceFileWithDirectory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("unreadable=", fail), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(src, "tree"), 0o700); err != nil {
				t.Fatal(err)
			}
			leaf := filepath.Join(src, "tree", "file")
			if err := os.WriteFile(leaf, []byte("incoming"), 0o600); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "darwin" {
				if err := os.WriteFile(filepath.Join(src, "tree", ".DS_Store"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if fail {
				if err := os.Chmod(leaf, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadFile(leaf); !os.IsPermission(err) {
					t.Skip("requires an unprivileged user")
				}
			}
			target := filepath.Join(dst, "tree")
			if err := os.WriteFile(target, []byte("previous"), 0o600); err != nil {
				t.Fatal(err)
			}
			old, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--overwrite", "--skip-errors", src, dst)
			if fail || !testMirrorExclusiveDirectory(t) {
				got, err := os.ReadFile(target)
				now, statErr := os.Stat(target)
				if r.exitCode != 1 || err != nil || statErr != nil || !os.SameFile(old, now) || string(got) != "previous" {
					t.Fatalf("failed replacement: exit=%d %q %v %v", r.exitCode, got, err, statErr)
				}
			} else if got, err := os.ReadFile(filepath.Join(target, "file")); r.exitCode != 0 || err != nil || string(got) != "incoming" {
				t.Fatalf("replacement: exit=%d %q %v: %s", r.exitCode, got, err, r.stdout)
			}
			entries, err := os.ReadDir(dst)
			if err != nil || len(entries) != 1 {
				t.Fatalf("staging entries: %v %v", entries, err)
			}
		})
	}
}

func TestMirrorFinishesIndependentReplacements(t *testing.T) {
	dst := t.TempDir()
	var keys []string
	for i := range 8 {
		name := fmt.Sprintf("tree-%02d", i)
		if err := os.WriteFile(filepath.Join(dst, name), []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, name+"/first", name+"/second")
	}
	objects := mirrorObjectServer(t, keys)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && !r.URL.Query().Has("list-type") {
			stages, err := filepath.Glob(filepath.Join(dst, mirrorStagePrefix+"*"))
			if err != nil || len(stages) > 2 {
				t.Errorf("one worker holds %d replacement stages: %v", len(stages), err)
			}
		}
		objects.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--max-workers", "1", "b4/bucket/", dst)
	if result.exitCode != 0 {
		t.Fatalf("mirror exit %d: %s", result.exitCode, result.stdout)
	}
	for _, key := range keys {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(key)))
		if err != nil || string(got) != "remote-"+key {
			t.Fatalf("%s: %q, %v", key, got, err)
		}
	}
}

func TestMirrorReplacementRechecksTarget(t *testing.T) {
	for _, when := range []string{"after listing", "after staging", "canceled"} {
		t.Run(when, func(t *testing.T) {
			dst := t.TempDir()
			name := filepath.Join(dst, "tree")
			if err := os.WriteFile(name, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			listed, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			repl := mirrorDirReplacement{target: &ClientContent{LocalID: testMirrorID(t, name, listed), URL: *newClientURL(name), Time: listed.ModTime(), Size: listed.Size()}}
			update := func() {
				t.Helper()
				if err := os.WriteFile(name, []byte("concurrent write"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want := "concurrent write"
			switch when {
			case "after listing":
				update()
				if _, err := repl.destination("child"); err == nil {
					t.Fatal("staged a changed target")
				}
			default:
				if _, err := repl.destination("child"); err != nil {
					t.Fatal(err)
				}
				if when == "after staging" {
					update()
					if err := repl.finish(true); err == nil {
						t.Fatal("published over a concurrent write")
					}
				} else {
					want = "old"
					if err := repl.finish(false); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := os.ReadFile(name)
			entries, listErr := os.ReadDir(dst)
			after, statErr := os.Stat(name)
			if err != nil || string(got) != want || listErr != nil || len(entries) != 1 || statErr != nil || !os.SameFile(listed, after) {
				t.Fatalf("target=%q entries=%v read=%v list=%v stat=%v", got, entries, err, listErr, statErr)
			}
		})
	}
}

func TestMirrorReplacementRequiresCompleteSource(t *testing.T) {
	for _, name := range []string{"denied", lostFoundDir} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			denied := filepath.Join(src, "tree", "z-last", name)
			for _, dir := range []string{denied, filepath.Join(src, "tree-other")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// Several children can be queued before the walker reaches z-last.
			for i := range 64 {
				if err := os.WriteFile(filepath.Join(src, "tree", fmt.Sprintf("leaf-%02d", i)), []byte("visible"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			child := filepath.Join(denied, "child")
			original := filepath.Join(dst, "tree")
			for path, data := range map[string]string{
				child: "recovered", original: "previous backup", filepath.Join(dst, "tree-other"): "old sibling",
				filepath.Join(src, "tree-other", "ok"): "new sibling",
			} {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(original)
			if err != nil {
				t.Fatal(err)
			}
			requireUnreadableMirrorDir(t, denied, child, 0)
			args := []string{"--json", "mirror", "--remove", "--overwrite", "--skip-errors", "--summary", src, dst}
			r := runCLI(t, "http://localhost", nil, args...)
			after, err := os.Stat(original)
			got, readErr := os.ReadFile(original)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(`"status":"failure"`)) || err != nil || readErr != nil || !os.SameFile(before, after) || string(got) != "previous backup" {
				t.Fatalf("incomplete replacement: exit=%d old=%q stat=%v read=%v: %s", r.exitCode, got, err, readErr, r.stdout)
			}
			if !testMirrorExclusiveDirectory(t) {
				if got, err := os.ReadFile(filepath.Join(dst, "tree-other")); err != nil || string(got) != "old sibling" {
					t.Fatalf("unsupported publication lost sibling: %q, %v", got, err)
				}
				return
			}
			if got, err := os.ReadFile(filepath.Join(dst, "tree-other", "ok")); err != nil || string(got) != "new sibling" {
				t.Fatalf("unrelated replacement: %q, %v", got, err)
			}
			if entries, err := os.ReadDir(dst); err != nil || len(entries) != 2 {
				t.Fatalf("staging entries left: %v %v", entries, err)
			}
			if err := os.Chmod(denied, 0o700); err != nil {
				t.Fatal(err)
			}
			r = runCLI(t, "http://localhost", nil, args...)
			got, err = os.ReadFile(filepath.Join(original, "z-last", name, "child"))
			if r.exitCode != 0 || err != nil || string(got) != "recovered" {
				t.Fatalf("retry: exit=%d child=%q err=%v: %s", r.exitCode, got, err, r.stdout)
			}
		})
	}
}

func TestMirrorReplacementWithConflictingChildren(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(dst, "tree")
	if err := os.WriteFile(old, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	// S3 may contain both a regular object and an object below that key.
	server := mirrorObjectServer(t, []string{"tree/a-good", "tree/clash", "tree/clash/leaf", "tree-other/healthy"})
	for _, workers := range []string{"1", "4"} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--summary", "--max-workers", workers, "b4/bucket", dst)
		got, readErr := os.ReadFile(old)
		after, err := os.Stat(old)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("both a file and a directory")) || readErr != nil || err != nil || !os.SameFile(before, after) || string(got) != "backup" {
			t.Fatalf("workers=%s exit=%d old=%q stat=%v read=%v: %s", workers, r.exitCode, got, err, readErr, r.stdout)
		}
		if got, err := os.ReadFile(filepath.Join(dst, "tree-other", "healthy")); err != nil || string(got) != "remote-tree-other/healthy" {
			t.Fatalf("independent copy: %q, %v", got, err)
		}
	}
}

func TestMirrorExcludedSourceNames(t *testing.T) {
	server := mirrorObjectServer(t, []string{"A.txt", "a.txt", "tree/omitted", "unrelated"})
	for _, exclude := range []string{"A.txt", "a.txt"} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("exclude=%s/existing=%t", exclude, existing), func(t *testing.T) {
				dst := t.TempDir()
				kept := "a.txt"
				if exclude == kept {
					kept = "A.txt"
				}
				old := filepath.Join(dst, exclude)
				var before os.FileInfo
				alias := false
				if existing {
					if err := os.WriteFile(old, []byte("protected"), 0o600); err != nil {
						t.Fatal(err)
					}
					var err error
					before, err = os.Stat(old)
					if err != nil {
						t.Fatal(err)
					}
					_, err = os.Stat(filepath.Join(dst, kept))
					alias = err == nil
				}
				if err := os.WriteFile(filepath.Join(dst, "tree"), []byte("keep tree"), 0o600); err != nil {
					t.Fatal(err)
				}
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", exclude, "--exclude", "tree/*", "b4/bucket", dst)
				if alias {
					if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same local entry")) {
						t.Fatalf("expected protected target conflict: exit=%d %s", r.exitCode, r.stdout)
					}
				} else if got, err := os.ReadFile(filepath.Join(dst, kept)); r.exitCode != 0 || err != nil || string(got) != "remote-"+kept {
					t.Fatalf("included spelling: exit=%d file=%q err=%v %s", r.exitCode, got, err, r.stdout)
				}
				if existing {
					got, readErr := os.ReadFile(old)
					after, err := os.Stat(old)
					if readErr != nil || err != nil || !os.SameFile(before, after) || string(got) != "protected" {
						t.Fatalf("excluded target changed: %q %v %v", got, readErr, err)
					}
				}
				for path, want := range map[string]string{"tree": "keep tree", "unrelated": "remote-unrelated"} {
					if got, err := os.ReadFile(filepath.Join(dst, path)); err != nil || string(got) != want {
						t.Fatalf("%s: %q, %v", path, got, err)
					}
				}
			})
		}
	}
}

func TestMirrorExcludedAliasKeepsExistingFile(t *testing.T) {
	for _, tc := range []struct{ name, key string }{{"file", "Tree"}, {"directory", "Tree/omitted"}} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			local := filepath.Join(dst, "tree")
			if err := os.WriteFile(local, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(filepath.Join(dst, "Tree"))
			folds := err == nil
			server := mirrorObjectServer(t, []string{tc.key, "unrelated"})
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", tc.key, "b4/bucket", dst)
			got, err := os.ReadFile(local)
			if r.exitCode != 0 || (folds && (err != nil || string(got) != "keep")) || (!folds && !os.IsNotExist(err)) {
				t.Fatalf("excluded alias: folds=%t exit=%d file=%q err=%v %s", folds, r.exitCode, got, err, r.stdout)
			}
		})
	}
}

func TestMirrorExcludedAliasProtectsExactMatch(t *testing.T) {
	for _, tc := range []struct{ local, excluded, alias, selected string }{
		{"tree", "Tree", "Tree", "tree"},
		{"tree", "Tree", "Tree", "tree/child"},
		{"tree", "Tree/*", "Tree/omitted", "tree/child"},
		{"caf\u00e9", "cafe\u0301", "cafe\u0301", "caf\u00e9/child"},
		{"A/b", "a/*", "a/omitted", "A/b/child"},
	} {
		t.Run(tc.alias+"-"+tc.selected, func(t *testing.T) {
			dst := t.TempDir()
			local := filepath.Join(dst, tc.local)
			if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(local, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			first, _, _ := strings.Cut(tc.alias, "/")
			if _, err := os.Lstat(filepath.Join(dst, first)); os.IsNotExist(err) {
				t.Skip("volume distinguishes these names")
			}
			before, err := os.Lstat(local)
			if err != nil {
				t.Fatal(err)
			}
			server := mirrorObjectServer(t, []string{tc.alias, tc.selected, "unrelated"})
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", tc.excluded, "b4/bucket", dst)
			data, err := os.ReadFile(local)
			after, statErr := os.Lstat(local)
			if r.exitCode != 1 || err != nil || statErr != nil || !os.SameFile(before, after) || string(data) != "old" {
				t.Fatalf("backup after conflict: exit=%d data=%q err=%v stat=%v: %s", r.exitCode, data, err, statErr, r.stdout)
			}
			if data, err := os.ReadFile(filepath.Join(dst, "unrelated")); err != nil || string(data) != "remote-unrelated" {
				t.Fatalf("independent copy: %q, %v", data, err)
			}
		})
	}
}

func TestMirrorExcludedDirectoryAliasKeepsBackups(t *testing.T) {
	dst := t.TempDir()
	dir := filepath.Join(dst, "tree")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "backup")
	for _, f := range []string{old, filepath.Join(dst, "stale")} {
		if err := os.WriteFile(f, []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, statErr := os.Stat(filepath.Join(dst, "Tree"))
	folds := statErr == nil
	server := mirrorObjectServer(t, []string{"Tree/omitted", "tree/selected", "unrelated"})
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", "Tree/*", "b4/bucket", dst)
	data, err := os.ReadFile(old)
	if r.exitCode != 0 || (folds && (err != nil || string(data) != "saved")) || (!folds && !os.IsNotExist(err)) {
		t.Fatalf("backup: folds=%t exit=%d data=%q err=%v: %s", folds, r.exitCode, data, err, r.stdout)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "selected")); err != nil || string(data) != "remote-tree/selected" {
		t.Fatalf("selected copy: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "stale")); !os.IsNotExist(err) {
		t.Fatalf("unrelated stale file: %v", err)
	}
}

func TestMirrorFilteredSourceKeepsExistingDirectorySpelling(t *testing.T) {
	dst := t.TempDir()
	dir := filepath.Join(dst, "Tree")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dst, "tree"))
	folds := err == nil
	server := mirrorObjectServer(t, []string{"Tree/omitted", "tree/new", "unrelated"})
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", "Tree/*", "b4/bucket", dst)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("excluded local directory changed: entries=%v err=%v", entries, err)
	}
	if folds {
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same local entry")) {
			t.Fatalf("expected directory spelling conflict: exit=%d %s", r.exitCode, r.stdout)
		}
	} else if got, err := os.ReadFile(filepath.Join(dst, "tree", "new")); r.exitCode != 0 || err != nil || string(got) != "remote-tree/new" {
		t.Fatalf("distinct directory: exit=%d file=%q err=%v %s", r.exitCode, got, err, r.stdout)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "unrelated")); err != nil || string(got) != "remote-unrelated" {
		t.Fatalf("independent copy: %q, %v", got, err)
	}
}

func TestMirrorFailedRecoveryCopyKeepsBackupAfterPermissionRestored(t *testing.T) {
	oldLoad := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Cleanup(func() { loadMcConfig = oldLoad })
	src, dst := t.TempDir(), t.TempDir()
	for _, dir := range []string{src, dst} {
		if err := os.Mkdir(filepath.Join(dir, lostFoundDir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fresh := filepath.Join(src, lostFoundDir, "fresh")
	backup := filepath.Join(dst, lostFoundDir, "stale")
	if err := os.WriteFile(fresh, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("last good copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	// Finish the real initial listing before revoking access.
	srcClient, pErr := fsNew(src + string(filepath.Separator))
	if pErr != nil {
		t.Fatal(pErr)
	}
	opts := mirrorOptions{isRemove: true, skipErrors: true, scan: &mirrorScan{}}
	var entry *ClientContent
	for c := range srcClient.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true, mirrorScan: opts.scan}) {
		if c.Err != nil {
			t.Fatal(c.Err)
		}
		if filepath.Clean(c.URL.Path) == fresh {
			entry = c
		}
	}
	if entry == nil {
		t.Fatal("fresh file missing from initial scan")
	}
	requireUnreadableMirrorDir(t, filepath.Dir(fresh), fresh, 0)
	results := make(chan URLs, 2)
	parallel := newParallelManager(results, 1)
	parallel.startWorkers()
	defer parallel.stopAndWait()
	status := NewQuietStatus(parallel)
	defer status.(*QuietStatus).Stat()
	job := &mirrorJob{opts: opts, sourceRoot: srcClient.GetURL(), targetRoot: *newClientURL(dst), parallel: parallel, status: status}
	p := mirrorPass{job: job, opts: opts, deferDeletes: true}
	p.schedule(t.Context(), URLs{SourceContent: entry, TargetContent: &ClientContent{URL: *newClientURL(filepath.Join(dst, lostFoundDir, "fresh"))}})
	if result := <-results; result.Error == nil {
		t.Fatal("copy unexpectedly succeeded")
	}
	p.pending.Wait()
	if err := os.Chmod(filepath.Dir(fresh), 0o700); err != nil {
		t.Fatal(err)
	}
	p.schedule(t.Context(), URLs{TargetContent: &ClientContent{URL: *newClientURL(backup), Time: before.ModTime(), Size: before.Size(), Type: before.Mode()}})
	if result := <-results; result.Error != nil {
		t.Fatal(result.Error)
	}
	got, err := os.ReadFile(backup)
	after, statErr := os.Stat(backup)
	if err != nil || statErr != nil || !os.SameFile(before, after) || string(got) != "last good copy" {
		t.Fatalf("old backup after failed copy: %q %v %v", got, err, statErr)
	}
}

func TestMirrorSkipUnreadableDirectoryContinuesWithSibling(t *testing.T) {
	s, d := t.TempDir(), t.TempDir()
	for _, root := range []string{s, d} {
		if err := os.Mkdir(filepath.Join(root, "denied"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	local := filepath.Join(s, "denied", "file")
	for name, data := range map[string]string{local: "private", filepath.Join(d, "denied", "backup"): "saved", filepath.Join(s, "z-after"): "healthy"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	requireUnreadableMirrorDir(t, filepath.Dir(local), local, 0)
	r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--summary", "--skip-errors", s, d)
	if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(`"status":"failure"`)) {
		t.Fatalf("exit=%d stdout=%s", r.exitCode, r.stdout)
	}
	for name, want := range map[string]string{"denied/backup": "saved", "z-after": "healthy"} {
		got, err := os.ReadFile(filepath.Join(d, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
	}
}

func TestMirrorDistinctHardLinkNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "A"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "A"), filepath.Join(dir, "a")); err != nil {
		t.Skipf("volume does not support two differently cased hard-link entries: %v", err)
	}
	if same, err := mirrorNamesAlias(dir, "A", "a", false); same || err != nil {
		t.Fatalf("distinct entries: same=%t err=%v", same, err)
	}
}

func TestMirrorSourceNormalization(t *testing.T) {
	const nfd, nfc = "a\u0308.txt", "\u00e4.txt"
	source := t.TempDir()
	for _, key := range []string{nfd, "backup.txt", "zebra.txt"} {
		name := key
		if key == nfd {
			name = nfc
		}
		if err := os.WriteFile(filepath.Join(source, key), []byte("remote-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(source, nfc)); os.IsNotExist(err) {
		t.Skip("volume distinguishes Unicode normalization forms")
	}
	env := []string{"MC_REGION=us-east-1"}
	for _, both := range []bool{false, true} {
		keys := []string{nfc, "backup.txt", "zebra.txt"}
		if both {
			keys = append(keys, nfd)
		}
		server := mirrorObjectServer(t, keys) // any write or delete fails the test
		r := runCLI(t, server.URL, env, "--json", "mirror", "--remove", "--overwrite", source, "b4/bucket")
		if (!both && r.exitCode != 0) || (both && (r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same local source entry")))) {
			t.Fatalf("both spellings=%t exit=%d: %s", both, r.exitCode, r.stdout)
		}
	}
}

func TestMirrorRemoteListingBeforeMutation(t *testing.T) {
	for _, failedBucket := range []string{"source", "target"} {
		t.Run(failedBucket, func(t *testing.T) {
			var failedPage atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bucket := strings.Trim(r.URL.Path, "/")
				switch {
				case r.Method == http.MethodHead:
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					if r.URL.Query().Has("continuation-token") {
						failedPage.Store(true)
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>page two denied</Message></Error>")
						return
					}
					fmt.Fprint(w, "<ListBucketResult>")
					if bucket == failedBucket {
						fmt.Fprint(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>")
					}
					if bucket == "source" {
						fmt.Fprint(w, "<Contents><Key>a</Key><Size>1</Size></Contents><Contents><Key>z</Key><Size>2</Size></Contents>")
					} else {
						fmt.Fprint(w, "<Contents><Key>b-backup</Key><Size>4</Size></Contents>")
					}
					fmt.Fprint(w, "</ListBucketResult>")
				default:
					t.Errorf("unexpected operation on an incomplete comparison: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--skip-errors", "b4/source", "b4/target")
			if r.exitCode != 1 || !failedPage.Load() || !bytes.Contains(r.stdout, []byte("page two denied")) {
				t.Fatalf("failed page=%t exit=%d: %s", failedPage.Load(), r.exitCode, r.stdout)
			}
		})
	}
}

func TestMirrorNormalization(t *testing.T) {
	const composed, decomposed = "caf\u00e9", "cafe\u0301"
	t.Run("unlisted subtree and its parent marker", func(t *testing.T) {
		dst := t.TempDir()
		opaque := filepath.Join(dst, decomposed, "hidden")
		if err := os.MkdirAll(opaque, 0o700); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(opaque)
		if err != nil {
			t.Fatal(err)
		}
		alt, err := os.Stat(filepath.Join(dst, composed, "hidden"))
		aliases := err == nil && os.SameFile(info, alt)
		if !aliases {
			if err := os.MkdirAll(filepath.Join(dst, composed, "hidden"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		var scan mirrorScan
		scan.record(opaque, info)
		for _, name := range []string{composed + "/", composed + "/hidden/item"} {
			hidden, err := scan.hides(*newClientURL(dst), name)
			if err != nil || hidden != aliases {
				t.Fatalf("hidden %q = %v, aliases=%v err=%v", name, hidden, aliases, err)
			}
		}
	})
	for _, swap := range []bool{false, true} {
		src, actual := composed, decomposed
		if swap {
			src, actual = actual, src
		}
		t.Run(fmt.Sprintf("swap=%t", swap), func(t *testing.T) {
			dst := t.TempDir()
			dir := filepath.Join(dst, actual)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			aliasInfo, aliasErr := os.Stat(filepath.Join(dst, src))
			dirInfo, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			aliases := aliasErr == nil && os.SameFile(dirInfo, aliasInfo)
			menu := filepath.Join(dir, "menu")
			if err := os.WriteFile(menu, []byte("remote-"+src+"/menu"), 0o600); err != nil {
				t.Fatal(err)
			}
			old, err := os.Stat(menu)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"stale", "keep"} {
				if err := os.WriteFile(filepath.Join(dir, k), []byte("backup"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			keys := []string{src + "/menu", src + "/new", src + "/keep", "cag", "can", "z"}
			server := mirrorObjectServer(t, keys)
			args := []string{"--json", "mirror", "--remove", "--exclude", actual + "/keep", "b4/bucket", dst}
			for range 2 {
				run := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
				if run.exitCode != 0 {
					t.Fatalf("exit=%d %s %s", run.exitCode, run.stdout, run.stderr)
				}
				got, err := os.ReadFile(filepath.Join(dst, src, "new"))
				if err != nil || string(got) != "remote-"+src+"/new" {
					t.Fatalf("new=%q %v", got, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "stale")); !os.IsNotExist(err) {
					t.Fatalf("stale removal: %v", err)
				}
				if keep, err := os.ReadFile(filepath.Join(dir, "keep")); err != nil || string(keep) != "backup" {
					t.Fatalf("excluded physical name=%q %v", keep, err)
				}
				if _, err := os.Stat(filepath.Join(dst, "can")); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.Stat(filepath.Join(dst, src, "menu"))
			if err != nil || aliases && !os.SameFile(old, got) {
				t.Fatalf("unchanged file identity: aliases=%v err=%v", aliases, err)
			}
			if err := os.WriteFile(filepath.Join(dst, src, "menu"), []byte("prior"), 0o600); err != nil {
				t.Fatal(err)
			}
			run := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--exclude", actual+"/keep", "b4/bucket", dst)
			menuData, err := os.ReadFile(filepath.Join(dst, src, "menu"))
			if run.exitCode != 0 || err != nil || string(menuData) != "remote-"+src+"/menu" {
				t.Fatalf("updated file=%q exit=%d err=%v", menuData, run.exitCode, err)
			}
		})
	}
	t.Run("nested aliases and independent case conflict", func(t *testing.T) {
		dst := t.TempDir()
		parent := filepath.Join(dst, decomposed)
		nested := filepath.Join(parent, "re\u0301sume\u0301")
		if err := os.MkdirAll(nested, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dst, composed, "r\u00e9sum\u00e9")); os.IsNotExist(err) {
			t.Skip("requires normalization-insensitive lookup")
		}
		upper := filepath.Join(parent, "FOO")
		if err := os.WriteFile(upper, []byte("case backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		fold := true
		if _, err := os.Stat(filepath.Join(parent, "foo")); os.IsNotExist(err) {
			fold = false
		}
		key := composed + "/r\u00e9sum\u00e9/child"
		server := mirrorObjectServer(t, []string{key, composed + "/foo", "healthy"})
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "--skip-errors", "b4/bucket", dst)
		got, err := os.ReadFile(filepath.Join(nested, "child"))
		if (r.exitCode != 0) != fold || err != nil || string(got) != "remote-"+key {
			t.Fatalf("nested alias: exit=%d fold=%v data=%q err=%v %s", r.exitCode, fold, got, err, r.stdout)
		}
		if fold {
			got, err = os.ReadFile(upper)
			if err != nil || string(got) != "case backup" {
				t.Fatalf("nested case conflict: %q %v", got, err)
			}
		}
	})
	t.Run("two source spellings", func(t *testing.T) {
		dst := t.TempDir()
		file := filepath.Join(dst, composed)
		if err := os.WriteFile(file, []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dst, decomposed)); os.IsNotExist(err) {
			t.Skip("requires a normalization-insensitive filesystem")
		}
		server := mirrorObjectServer(t, []string{composed, decomposed, "can", "z"})
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "b4/bucket", dst)
		after, err := os.Stat(file)
		b, readErr := os.ReadFile(file)
		if r.exitCode != 1 || err != nil || readErr != nil || !os.SameFile(before, after) || string(b) != "backup" {
			t.Fatalf("collision exit=%d content=%q %v %v", r.exitCode, b, err, readErr)
		}
	})
}

func TestMirrorQueueSpill(t *testing.T) {
	for _, size := range []int{50, mirrorQueueMemory + 32} {
		var q mirrorQueue
		t.Cleanup(func() {
			if err := q.close(); err != nil {
				t.Error(err)
			}
		})
		u := URLs{TargetContent: &ClientContent{URL: ClientURL{Path: strings.Repeat("x", size)}}}
		if err := q.add(u); err != nil {
			t.Fatal(err)
		}
		if (q.file != nil) != (size > mirrorQueueMemory) {
			t.Fatalf("unexpected spill with payload %d", size)
		}
		if err := q.flush(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			count := 0
			if err := q.replay(t.Context(), func(got URLs) {
				count++
				if got.TargetContent.URL.Path != u.TargetContent.URL.Path {
					t.Errorf("replayed incorrect target")
				}
			}); err != nil || count != 1 {
				t.Fatalf("replay count=%d err=%v", count, err)
			}
		}
	}
}

func TestMirrorInterruptedReplacementRecovery(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	stage, err := os.MkdirTemp(dst, ".mcli-replace-")
	if err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(stage, "original")
	if err := os.WriteFile(original, []byte("only surviving copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "restore-target"), []byte(mirrorRestoreMagic+"tree"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{}, {"--skip-errors"}} {
		args := append([]string{"--json", "mirror", "--remove", "--overwrite"}, flags...)
		r := runCLI(t, "http://localhost", nil, append(args, src, dst)...)
		b, err := os.ReadFile(original)
		if r.exitCode != 1 || err != nil || string(b) != "only surviving copy" || !bytes.Contains(r.stdout, []byte("recover it before retrying")) {
			t.Fatalf("exit=%d bytes=%q err=%v %s", r.exitCode, b, err, r.stdout)
		}
	}
	// Earlier local candidates did not record the original target's name.
	if err := os.Remove(filepath.Join(stage, "restore-target")); err != nil {
		t.Fatal(err)
	}
	run := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", src, dst)
	data, err := os.ReadFile(original)
	if run.exitCode != 1 || err != nil || string(data) != "only surviving copy" || !bytes.Contains(run.stdout, []byte("inspect it before retrying")) {
		t.Fatalf("unmarked original: exit=%d content=%q err=%v %s", run.exitCode, data, err, run.stdout)
	}
}

func TestMirrorIgnoresActiveReplacement(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	target := filepath.Join(dst, "tree")
	if err := os.WriteFile(target, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	r := mirrorDirReplacement{target: &ClientContent{LocalID: testMirrorID(t, target, info), URL: *newClientURL(target), Size: info.Size(), Time: info.ModTime()}}
	staged, err := r.destination("child")
	if err != nil {
		t.Fatal(err)
	}
	defer r.finish(false)
	if err := os.WriteFile(staged, []byte("in flight"), 0o600); err != nil {
		t.Fatal(err)
	}
	ordinary, err := os.MkdirTemp(dst, ".mcli-replace-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ordinary, "notes"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--exclude", "tree", src, dst)
	data, err := os.ReadFile(staged)
	if run.exitCode != 0 || err != nil || string(data) != "in flight" {
		t.Fatalf("active stage changed: exit=%d data=%q err=%v", run.exitCode, data, err)
	}
	if _, err := os.Stat(ordinary); !os.IsNotExist(err) {
		t.Fatalf("ordinary directory survived: %v", err)
	}
}

func TestMirrorPlanWithoutTemp(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "absent")
	env := []string{"MC_REGION=us-east-1", "TMPDIR=" + bad, "TMP=" + bad, "TEMP=" + bad}
	for _, size := range []int{1, 3000} {
		keys := make([]string, size)
		for i := range keys {
			keys[i] = fmt.Sprintf("a-file-%04d", i)
		}
		server := mirrorObjectServer(t, keys)
		dst := t.TempDir()
		backup := filepath.Join(dst, "stale")
		if err := os.WriteFile(backup, []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := runCLI(t, server.URL, env, "--json", "mirror", "--remove", "--summary", "b4/bucket", dst)
		if size == 1 {
			got, err := os.ReadFile(filepath.Join(dst, keys[0]))
			if r.exitCode != 0 || err != nil || string(got) != "remote-"+keys[0] {
				t.Fatalf("small plan: exit=%d %q %v", r.exitCode, got, err)
			}
			continue
		}
		got, err := os.ReadFile(backup)
		dir, listErr := os.ReadDir(dst)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("spill mirror plan")) || err != nil || string(got) != "saved" || listErr != nil || len(dir) != 1 {
			t.Fatalf("spill failure: exit=%d data=%q entries=%d err=%v %v %s", r.exitCode, got, len(dir), err, listErr, r.stdout)
		}
	}
}

func TestMirrorUploadLocalAliases(t *testing.T) {
	for _, tc := range []struct {
		local    string
		keys     []string
		conflict bool
	}{
		{"\u2126.txt", []string{"\u03a9.txt"}, false},
		{"\u03a9.txt", []string{"\u2126.txt"}, false},
		{"Report", []string{"report", "Report"}, true},
		{"\u212a.txt", []string{"K.txt", "k.txt"}, true},
	} {
		t.Run(fmt.Sprintf("%+q", tc.local), func(t *testing.T) {
			src := t.TempDir()
			if err := os.WriteFile(filepath.Join(src, tc.local), []byte("different length"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, key := range tc.keys {
				if _, err := os.Stat(filepath.Join(src, key)); os.IsNotExist(err) {
					t.Skip("source volume distinguishes the spellings")
				}
			}
			listed := mirrorObjectServer(t, tc.keys)
			if err := os.WriteFile(filepath.Join(src, "new"), []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			var uploaded atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && r.URL.Path == "/bucket/new" {
					uploaded.Store(true)
					w.Header().Set("ETag", "\"0123456789abcdef0123456789abcdef\"")
					return
				}
				listed.Config.Handler.ServeHTTP(w, r) // rejects mutations of the existing keys
			}))
			defer server.Close()
			args := []string{"--json", "mirror", "--remove"}
			if tc.conflict {
				args = append(args, "--overwrite") // even authorized writes must be unambiguous
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, src, "b4/bucket/")...)
			if (r.exitCode != 0) != tc.conflict || !uploaded.Load() {
				t.Fatalf("exit=%d independent upload=%t: %s", r.exitCode, uploaded.Load(), r.stdout)
			}
		})
	}
}

func testMirrorID(t *testing.T, name string, info os.FileInfo) *mirrorFileID {
	t.Helper()
	id, err := listedMirrorID(name, info)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
