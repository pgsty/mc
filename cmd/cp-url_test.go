// Copyright (c) 2026 PGSTY
//
// This file is part of PGSTY SILO mcli
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestCopyMoveLocalDestinationSpellings(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		recursive           bool
	}{
		{"case", "Report", "report", false},
		{"unicode", "café", "cafe\u0301", false},
		{"parent", "Report/sub/item", "report/sub/item", true},
		{"nested", "sub/café/Report", "sub/cafe\u0301/report", true},
	} {
		for _, command := range []string{"cp", "mv"} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				a, b, dest := t.TempDir(), t.TempDir(), t.TempDir()
				first, second := filepath.Join(a, tc.first), filepath.Join(b, tc.second)
				free := filepath.Join(filepath.Dir(second), "free")
				for name, data := range map[string]string{first: "one", second: "two", free: "ok"} {
					if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				// Observe the test volume independently of the destination planner.
				_, err := os.Stat(filepath.Join(a, tc.second))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				aliases := err == nil
				args := []string{"--json", command}
				if tc.recursive {
					args = append(args, "-r", a+string(filepath.Separator), b+string(filepath.Separator))
				} else {
					args = append(args, first, second, free)
				}
				r := runCLI(t, "", nil, append(args, dest)...)
				if aliases && (r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same destination"))) || !aliases && r.exitCode != 0 {
					t.Errorf("aliases=%t exit=%d stdout=%s stderr=%s", aliases, r.exitCode, r.stdout, r.stderr)
				}
				check := func(name, want string, present bool) {
					t.Helper()
					got, err := os.ReadFile(name)
					if present && (err != nil || string(got) != want) || !present && !os.IsNotExist(err) {
						t.Errorf("%s: got %q, %v; want %q present=%t", name, got, err, want, present)
					}
				}
				// Explicit moves must withhold both entries. A recursive move
				// may have already published the first when it discovers the second.
				holdFirst := aliases && !tc.recursive
				check(first, "one", command == "cp" || holdFirst)
				check(second, "two", command == "cp" || aliases)
				check(free, "ok", command == "cp")
				check(filepath.Join(dest, tc.first), "one", !holdFirst)
				if !aliases {
					check(filepath.Join(dest, tc.second), "two", true)
				}
				check(filepath.Join(dest, filepath.Dir(tc.second), "free"), "ok", true)
			})
		}
	}
}

func TestMoveRecursiveLinkedDestinationParents(t *testing.T) {
	for _, tc := range []struct {
		name, real, first, second string
		sources                   []string
	}{
		{"multiple", "dir", "first/dir/new", "second/link/new", []string{"./first/", "./second/"}},
		{"single", "dir", "from/dir/new", "from/link/new", []string{"./from/"}},
		{"link first", "real", "from/link/new", "from/real/new", []string{"./from/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			out := filepath.Join("out", tc.real)
			for _, dir := range []string{tc.first, tc.second, out} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(tc.real, filepath.Join("out", "link")); err != nil {
				t.Skipf("directory symlinks unavailable: %v", err)
			}
			first, second := filepath.Join(tc.first, "item"), filepath.Join(tc.second, "item")
			free := filepath.Join(tc.second, "free")
			for name, value := range map[string]string{first: "first", second: "second", free: "ok"} {
				if err := os.WriteFile(name, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"--json", "mv", "-r"}, tc.sources...)
			r := runCLI(t, "", nil, append(args, "./out/")...)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same destination")) {
				t.Errorf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			for path, want := range map[string]string{filepath.Join(out, "new", "item"): "first", second: "second", filepath.Join(out, "new", "free"): "ok"} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s: got %q, %v; want %q", path, got, err, want)
				}
			}
			for _, path := range []string{first, free} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("moved source %s still present: %v", path, err)
				}
			}
		})
	}
}

func TestCopyMoveRecursiveSinglePrefix(t *testing.T) {
	// A single ordered listing can map two different keys to one local entry.
	// Interleave an unrelated key so comparing just the last result cannot work.
	keys := []string{"prefix/Report", "prefix/middle", "prefix/report"}
	objects := mirrorObjectServer(t, keys)
	for _, op := range []string{"cp", "mv"} {
		t.Run(op, func(t *testing.T) {
			var mu sync.Mutex
			var deleted []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
					objects.Config.Handler.ServeHTTP(w, r)
					return
				}
				var request struct {
					Objects []struct{ Key string } `xml:"Object"`
				}
				if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				mu.Lock()
				defer mu.Unlock()
				fmt.Fprint(w, "<DeleteResult>")
				for _, obj := range request.Objects {
					deleted = append(deleted, obj.Key)
					fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", obj.Key)
				}
				fmt.Fprint(w, "</DeleteResult>")
			}))
			defer server.Close()
			dest := t.TempDir()
			first, second := filepath.Join(dest, "Report"), filepath.Join(dest, "report")
			if err := os.WriteFile(first, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(second)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			aliases := err == nil
			if !aliases {
				// Distinct directory entries may start out sharing an inode.
				if err := os.Link(first, second); err != nil {
					t.Logf("hard links unavailable: %v", err)
				}
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", op, "-r", "b4/bucket/prefix/", dest)
			wantExit := 0
			want := keys
			if aliases {
				wantExit = 1
				want = keys[:2]
			}
			if r.exitCode != wantExit || aliases != bytes.Contains(r.stdout, []byte("same destination")) {
				t.Errorf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			for _, key := range want {
				got, err := os.ReadFile(filepath.Join(dest, filepath.Base(key)))
				if err != nil || string(got) != "remote-"+key {
					t.Errorf("%s: %q %v", key, got, err)
				}
			}
			if op == "cp" {
				want = nil
			}
			mu.Lock()
			defer mu.Unlock()
			slices.Sort(deleted)
			if !slices.Equal(deleted, want) {
				t.Errorf("deleted %v, want %v", deleted, want)
			}
		})
	}
}

func TestCopyDestinationLiteralS3Keys(t *testing.T) {
	var destinations copyDestinations
	for _, key := range []string{"Report", "report", "café", "cafe\u0301", "a//b", "a/b"} {
		source := newClientURL("https://src/bucket/" + key)
		target := newClientURL("https://dst/bucket/" + key)
		if added, err := destinations.add(*source, *target); !added || err != nil {
			t.Errorf("distinct object %q: added=%t err=%v", key, added, err)
		}
	}
	target := newClientURL("https://dst/bucket/a//b")
	if added, err := destinations.add(*newClientURL("https://other/bucket/a//b"), *target); added || err == nil {
		t.Errorf("identical object: added=%t err=%v", added, err)
	}
}

func TestCopyIntoExistingDirectoriesUnderReadOnlyParent(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "out")
	for _, dir := range []string{"a/App", "b/app", "out/App", "out/app"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"a/App/first": "one", "b/app/second": "two"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(out, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(out, 0o700); err != nil {
			t.Error(err)
		}
	})

	// On a case-sensitive volume the two writable directories are distinct.
	// On a folding volume both names denote the same writable directory.
	sep := string(filepath.Separator)
	r := runCLI(t, "", nil, "--json", "cp", "-r", filepath.Join(root, "a")+sep, filepath.Join(root, "b")+sep, out+sep)
	if r.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	for name, want := range map[string]string{"App/first": "one", "app/second": "two"} {
		if got, err := os.ReadFile(filepath.Join(out, name)); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}

	t.Run("linked ancestor", func(t *testing.T) {
		// The absolute link returns through the other spelling below the
		// read-only parent. On folding volumes both paths must conflict.
		linked := filepath.Join(out, "app", "data")
		if err := os.Mkdir(linked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(linked, filepath.Join(out, "App", "link")); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		_, err := os.Stat(filepath.Join(out, "app", "first"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		aliases := err == nil
		var destinations copyDestinations
		add := func(src, dir string) (bool, error) {
			target := filepath.Join(out, "App", dir, "item")
			return destinations.add(*newClientURL(src), *newClientURL(target))
		}
		if added, err := add("first", "data"); err != nil || !added {
			t.Fatalf("first destination: added=%t, err=%v", added, err)
		}
		added, err := add("second", "link")
		if aliases {
			if added || err == nil || !strings.Contains(err.Error(), "same destination") {
				t.Fatalf("missed alias: added=%t, err=%v", added, err)
			}
		} else if err != nil || !added {
			t.Fatalf("distinct destinations: added=%t, err=%v", added, err)
		}
	})
}
