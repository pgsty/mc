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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMirrorDirectoryObjectPayload(t *testing.T) {
	for _, key := range []string{"tree/", "tree/nested/"} {
		t.Run(key, func(t *testing.T) {
			root := t.TempDir()
			old := filepath.Join(root, "tree")
			if err := os.WriteFile(old, []byte("original backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(old)
			if err != nil {
				t.Fatal(err)
			}
			// A successful sibling copy must not authorize publication of the
			// enclosing replacement once a data-bearing marker is seen.
			server := mirrorObjectServer(t, []string{key, "tree/other", "independent"})
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "b4/bucket", root)
			after, err := os.Stat(old)
			if r.exitCode != 1 || err != nil || !os.SameFile(before, after) || !bytes.Contains(r.stdout, []byte("cannot be represented")) {
				t.Fatalf("exit=%d original=%v err=%v %s", r.exitCode, after, err, r.stdout)
			}
			for path, want := range map[string]string{old: "original backup", filepath.Join(root, "independent"): "remote-independent"} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("%s = %q, %v", path, got, err)
				}
			}
		})
	}
}

func TestMirrorConcurrentLocalSave(t *testing.T) {
	for _, which := range []string{"create", "overwrite", "remove", "parent"} {
		t.Run(which, func(t *testing.T) {
			root, work := t.TempDir(), t.TempDir()
			if which == "parent" && runtime.GOOS == "windows" {
				if err := os.Symlink(work, filepath.Join(root, "symlink-control")); err != nil {
					t.Skipf("directory symlink unavailable: %v", err)
				}
				if err := os.Remove(filepath.Join(root, "symlink-control")); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(root, "dir")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "file")
			if which == "remove" {
				path = filepath.Join(root, "stale")
			}
			if which == "overwrite" || which == "remove" {
				if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			body := "remote contents"
			// Change the destination during GET, after the inventories and
			// parent selection, before the copier can publish its bytes.
			mutate := func() error {
				switch which {
				case "parent":
					if err := os.Rename(dir, filepath.Join(root, "moved")); err != nil {
						return err
					}
					return os.Symlink(work, dir)
				case "create":
					return os.WriteFile(path, []byte("new"), 0o600)
				default:
					before, err := os.Stat(path)
					if err != nil {
						return err
					}
					other := filepath.Join(work, "new")
					if err := os.WriteFile(other, []byte("new"), 0o600); err != nil {
						return err
					}
					if err := os.Chtimes(other, before.ModTime(), before.ModTime()); err != nil {
						return err
					}
					return os.Rename(other, path)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Query().Has("list-type"):
					fmt.Fprintf(w, "<ListBucketResult><Contents><Key>dir/file</Key><Size>%d</Size></Contents></ListBucketResult>", len(body))
				case r.Method == http.MethodHead:
				case r.Method == http.MethodGet && r.URL.Path == "/bucket/dir/file":
					if err := mutate(); err != nil {
						t.Error(err)
						http.Error(w, "fixture error", 500)
						return
					}
					http.ServeContent(w, r, "file", time.Unix(1, 0), strings.NewReader(body))
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
			}))
			defer server.Close()
			args := []string{"--json", "mirror", "--remove", "--skip-errors"}
			if which == "overwrite" {
				args = append(args, "--overwrite")
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket", root)...)
			if r.exitCode != 1 {
				t.Fatalf("exit=%d %s", r.exitCode, r.stdout)
			}
			if which == "parent" {
				for _, d := range []string{work, filepath.Join(root, "moved")} {
					entries, err := os.ReadDir(d)
					if err != nil || len(entries) != 0 {
						t.Fatalf("unexpected entries at %s: %v %v", d, entries, err)
					}
				}
			} else if b, err := os.ReadFile(path); err != nil || string(b) != "new" {
				t.Fatalf("concurrent save %q, %v", b, err)
			}
		})
	}
}

func TestMirrorAbandonedStage(t *testing.T) {
	for _, original := range []bool{false, true} {
		root, src := t.TempDir(), t.TempDir()
		parent, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		s, err := newMirrorStage(parent, "file")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.dir.Mkdir("new", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := s.dir.WriteFile("new/partial", make([]byte, 16384), 0o600); err != nil {
			t.Fatal(err)
		}
		if original {
			if err := s.dir.WriteFile("original", []byte("only backup"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Simulate process death: the OS releases handles without running cleanup.
		s.lock.Close()
		s.dir.Close()
		parent.Close()
		run := func(flags ...string) cliResult {
			args := append([]string{"--json", "mirror", "--remove"}, flags...)
			return runCLI(t, "http://localhost", nil, append(args, src, root)...)
		}
		_ = run("--dry-run")
		if _, err := os.Stat(filepath.Join(root, s.name, "new", "partial")); err != nil {
			t.Fatal(err)
		}
		r := run()
		if original {
			b, err := os.ReadFile(filepath.Join(root, s.name, "original"))
			if r.exitCode != 1 || string(b) != "only backup" || err != nil {
				t.Fatalf("original=%q exit=%d err=%v %s", b, r.exitCode, err, r.stdout)
			}
		} else if _, err := os.Stat(filepath.Join(root, s.name)); !os.IsNotExist(err) || r.exitCode != 0 {
			t.Fatalf("abandoned stage: exit=%d err=%v %s", r.exitCode, err, r.stdout)
		}
	}
}

func TestMirrorOrdinaryStageLikeDirectory(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	dir := filepath.Join(src, ".mcli-replace-12345")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "original")
	target := filepath.Join(dst, filepath.Base(dir), "original")
	for _, contents := range []string{"archive", "updated archive"} {
		if err := os.WriteFile(source, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--overwrite", src, dst)
		if got, err := os.ReadFile(target); err != nil || string(got) != contents || r.exitCode != 0 {
			t.Fatalf("archive=%q exit=%d err=%v %s", got, r.exitCode, err, r.stdout)
		}
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", src, dst)
	if _, err := os.Stat(target); !os.IsNotExist(err) || r.exitCode != 0 {
		t.Fatalf("archive removal: exit=%d err=%v %s", r.exitCode, err, r.stdout)
	}
}

func TestMirrorClaimedNameKeepsBothFiles(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "file")
	if err := os.WriteFile(name, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	listed := &ClientContent{URL: *newClientURL(name), LocalID: testMirrorID(t, name, info), Size: info.Size(), Time: info.ModTime(), Type: info.Mode()}
	parent, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	stage, err := newMirrorStage(parent, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.dir.Mkdir("ready", 0o700); err != nil {
		t.Fatal(err)
	}
	// Another editor saves into the public name after the original is moved.
	err = stage.replace(listed, func() error {
		if err := parent.WriteFile("file", []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
		return mirrorRenameExclusive(stage.dir, "ready", parent, "file")
	})
	cleanErr := stage.close()
	if err == nil || cleanErr == nil || !strings.Contains(cleanErr.Error(), "recover it before retrying") {
		t.Fatalf("publish=%v cleanup=%v", err, cleanErr)
	}
	for path, want := range map[string]string{name: "saved", filepath.Join(root, stage.name, "original"): "backup"} {
		b, err := os.ReadFile(path)
		if string(b) != want || err != nil {
			t.Fatalf("%s = %q, %v", path, b, err)
		}
	}
}

func TestMirrorEmptyMarkerAtPublication(t *testing.T) {
	for _, body := range []string{"", "appeared after listing"} {
		dst := t.TempDir()
		target := filepath.Join(dst, "tree")
		if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Query().Has("list-type"):
				fmt.Fprint(w, "<ListBucketResult><Contents><Key>tree/</Key><Size>0</Size></Contents></ListBucketResult>")
			case r.Method == http.MethodHead:
			case r.Method == http.MethodGet && r.URL.Path == "/bucket/tree/":
				http.ServeContent(w, r, "marker", time.Unix(1, 0), strings.NewReader(body))
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			}
		}))
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--overwrite", "b4/bucket", dst)
		server.Close()
		if body == "" {
			if info, err := os.Stat(target); err != nil || !info.IsDir() || r.exitCode != 0 {
				t.Fatalf("empty marker: exit=%d err=%v %s", r.exitCode, err, r.stdout)
			}
		} else if b, err := os.ReadFile(target); err != nil || string(b) != "old" || r.exitCode != 1 {
			t.Fatalf("changed marker: exit=%d data=%q err=%v %s", r.exitCode, b, err, r.stdout)
		}
	}
}

func TestMirrorSpillProcessExit(t *testing.T) {
	const child = "MCLI_TEST_MIRROR_SPILL_EXIT"
	if os.Getenv(child) == "1" {
		var q mirrorQueue
		if _, err := q.Write(make([]byte, mirrorQueueMemory+1)); err != nil {
			t.Fatal(err)
		}
		if err := q.flush(); err != nil {
			t.Fatal(err)
		}
		// Exit without running Go cleanup. This exercises unlink-on-open on
		// Unix and the delete-on-close flag on Windows.
		runtime.KeepAlive(q.file)
		os.Exit(0)
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), exe, "-test.run=^TestMirrorSpillProcessExit$")
	command.Env = append(os.Environ(), child+"=1", "TMPDIR="+dir, "TEMP="+dir, "TMP="+dir)
	if b, err := command.CombinedOutput(); err != nil {
		t.Fatalf("spill subprocess: %v: %s", err, b)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("spill residue %v, %v", entries, err)
	}
}
