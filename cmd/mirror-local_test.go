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

func TestMirrorStageTransitions(t *testing.T) {
	const id = "98ca13c5-1778-48fe-bdf5-45a27658c3b2"
	name := mirrorStagePrefix + id
	src, dst := t.TempDir(), t.TempDir()
	stage := filepath.Join(dst, name)
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	scan := func() {
		t.Helper()
		r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", src, dst)
		if r.exitCode != 0 || bytes.Contains(r.stdout, []byte(name)) {
			t.Fatalf("exposed stage: exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
		}
		if _, err := os.Stat(stage); err != nil {
			t.Fatal(err)
		}
	}
	scan() // after mkdir, before the marker is opened
	marker := filepath.Join(stage, "restore-target")
	root, err := os.OpenRoot(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := root.OpenFile("restore-target", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	scan() // before the writer has locked the empty marker
	if locked, err := tryMirrorLock(f); err != nil || !locked {
		t.Fatalf("writer lock: %t, %v", locked, err)
	}
	if _, err := f.WriteString(mirrorStageMagic + name + "\npayload"); err != nil {
		t.Fatal(err)
	}
	scan() // signed and held by a live writer
	if err := root.Remove("restore-target"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	scan() // after unlinking the marker, before rmdir

	// A public directory of the same spelling can receive its first child.
	if err := os.Mkdir(filepath.Join(src, name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, name, "original"), []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "http://localhost", nil, "--json", "mirror", src, dst)
	if b, err := os.ReadFile(filepath.Join(stage, "original")); err != nil || string(b) != "archive" || r.exitCode != 0 {
		t.Fatalf("ordinary archive=%q err=%v exit=%d %s", b, err, r.exitCode, r.stdout)
	}
	// An empty user file named restore-target beside ordinary contents does
	// not establish ownership of that directory. Neither does an oversized or
	// lock-boundary user file.
	for _, size := range []int{0, mirrorStageMaxMarker, mirrorStageLockByte} {
		if err := os.WriteFile(marker, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		if state, err := inspectMirrorStage(nil, stage, true); err != nil || state != notMirrorStage {
			t.Fatalf("ordinary directory size=%d: state=%v err=%v", size, state, err)
		}
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(src, name)); err != nil {
		t.Fatal(err)
	}
	// Force original to be removed before the empty user marker.
	r = runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--max-workers", "1", src, dst)
	if _, err := os.Stat(stage); !os.IsNotExist(err) || r.exitCode != 0 {
		t.Fatalf("ordinary directory removal: err=%v exit=%d %s", err, r.exitCode, r.stdout)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Mkdir(stage, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stage, 0o700) })
		if state, err := inspectMirrorStage(nil, stage, true); err != nil || state != activeMirrorStage {
			t.Fatalf("unreadable generated stage: state=%v err=%v", state, err)
		}
		scan()
		if err := os.Chmod(stage, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(stage); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stage, []byte("file"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stage, 0o600) })
		if state, err := inspectMirrorStage(nil, stage, true); err != nil || state != notMirrorStage {
			t.Fatalf("unreadable regular file with stage name: state=%v err=%v", state, err)
		}
	}
}

func TestMirrorStageUUID(t *testing.T) {
	const id = "98ca13c5-1778-48fe-bdf5-45a27658c3b2"
	for _, suffix := range []string{id, strings.ReplaceAll(id, "-", ""), "{" + id + "}", "x" + id + "y", strings.ToUpper(id), strings.Replace(id, "-48fe", "-18fe", 1)} {
		if got := isMirrorStageUUID(mirrorStagePrefix + suffix); got != (suffix == id) {
			t.Errorf("generated spelling %q: got %t", suffix, got)
		}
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

// Exit on the second read, after the first chunk has reached the filesystem.
type interruptedMirrorReader struct{ wrote bool }

func (r *interruptedMirrorReader) Read(p []byte) (int, error) {
	if r.wrote {
		os.Exit(23)
	}
	r.wrote = true
	return copy(p, "partial"), nil
}

func TestMirrorInterruptedDownload(t *testing.T) {
	const child = "MCLI_TEST_INTERRUPTED_DOWNLOAD"
	if dst := os.Getenv(child); dst != "" {
		target := filepath.Join(dst, ".env")
		client, perr := fsNew(target)
		if perr != nil {
			t.Fatal(perr)
		}
		local, err := prepareMirrorPublication(nil, &ClientContent{URL: *newClientURL(target)}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		_, perr = client.Put(t.Context(), &interruptedMirrorReader{}, 32, nil, PutOptions{mirrorLocal: local})
		t.Fatalf("writer returned before interruption: %v", perr)
	}

	dst := t.TempDir()
	const userFile = "a9144b40-7012-4b57-8fad-457c60eacf71"
	wantDst := map[string]string{".env": "remote-.env", userFile: "keep"}
	if err := os.WriteFile(filepath.Join(dst, userFile), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		note := fmt.Sprintf(".git-note-%02d", i)
		wantDst[note] = "note"
		if err := os.WriteFile(filepath.Join(dst, note), []byte("note"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMirrorInterruptedDownload$")
	cmd.Env = append(os.Environ(), child+"="+dst)
	if b, err := cmd.CombinedOutput(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 23 {
		t.Fatalf("interrupted writer: %v %s", err, b)
	}
	server := mirrorObjectServer(t, []string{".env"})
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "mirror", "b4/bucket", dst)
	if r.exitCode != 0 {
		t.Fatalf("retry exit=%d: %s %s", r.exitCode, r.stdout, r.stderr)
	}
	for name, want := range wantDst {
		if b, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", name, b, err)
		}
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != len(wantDst) {
		t.Fatalf("after retry: %v, %v", entries, err)
	}
}

func TestMirrorReclaimsStageAndParent(t *testing.T) {
	// Reclaiming an abandoned stage in a subdirectory must not mark that
	// directory as having hidden children during the same pass.
	subDst := t.TempDir()
	if err := os.Mkdir(filepath.Join(subDst, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	subParent, err := os.OpenRoot(filepath.Join(subDst, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	subStage, err := newMirrorStage(subParent, "stale")
	if err != nil {
		t.Fatal(err)
	}
	if err := subStage.dir.WriteFile("new", []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	subStage.lock.Close()
	subStage.dir.Close()
	subParent.Close()
	subServer := mirrorObjectServer(t, []string{"other"})
	r := runCLI(t, subServer.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "b4/bucket", subDst)
	if r.exitCode != 0 {
		t.Fatalf("subdir reclaim exit=%d: %s %s", r.exitCode, r.stdout, r.stderr)
	}
	if b, err := os.ReadFile(filepath.Join(subDst, "other")); err != nil || string(b) != "remote-other" {
		t.Fatalf("other after reclaim: %q, %v", b, err)
	}
	if entries, err := os.ReadDir(subDst); err != nil || len(entries) != 1 {
		t.Fatalf("subdir left behind after reclaim: %v, %v", entries, err)
	}
}

func TestMirrorConcurrentDownloadsAndRemove(t *testing.T) {
	// Concurrent --remove passes must neither remove active/closing stages nor
	// report internal stage directories while another mirror writes into concDst.
	srcA, srcB, concDst := t.TempDir(), t.TempDir(), t.TempDir()
	wantConc := map[string]string{"z-other": "omega"}
	for i := range 160 {
		name, body := fmt.Sprintf("a-%03d", i), fmt.Sprintf("alpha-%03d", i)
		wantConc[name] = body
		if err := os.WriteFile(filepath.Join(srcA, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(srcB, "z-other"), []byte("omega"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := cliCommand(t, "http://localhost", nil, "--json", "mirror", srcA, concDst)
	var writerOut bytes.Buffer
	writer.Stdout, writer.Stderr = &writerOut, &writerOut
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- writer.Wait() }()
	for runs := 0; ; runs++ {
		cr := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--exclude", "a-*", srcB, concDst)
		if cr.exitCode != 0 || bytes.Contains(cr.stdout, []byte(mirrorStagePrefix)) {
			t.Fatalf("concurrent mirror --remove run %d exit=%d: %s %s", runs, cr.exitCode, cr.stdout, cr.stderr)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("background mirror: %v: %s", err, writerOut.String())
			}
			for name, want := range wantConc {
				if b, err := os.ReadFile(filepath.Join(concDst, name)); err != nil || string(b) != want {
					t.Fatalf("concurrent %s = %q, %v", name, b, err)
				}
			}
			if entries, err := os.ReadDir(concDst); err != nil || len(entries) != len(wantConc) {
				t.Fatalf("concurrent entries=%d err=%v", len(entries), err)
			}
			return
		default:
		}
	}
}

func TestMirrorConfiguredTargetRootSymlink(t *testing.T) {
	src, realDst, other := t.TempDir(), t.TempDir(), t.TempDir()
	linkDst := filepath.Join(t.TempDir(), "backups-link")
	if err := os.Symlink(realDst, linkDst); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("directory symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "root.txt"), []byte("root-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "child.txt"), []byte("child-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDst, "stale.txt"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--overwrite", src, linkDst)
	if r.exitCode != 0 {
		t.Fatalf("symlink target root mirror failed: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	for rel, want := range map[string]string{
		"root.txt":         "root-v1",
		"nested/child.txt": "child-v1",
	} {
		got, err := os.ReadFile(filepath.Join(realDst, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", rel, got, err)
		}
	}
	if info, err := os.Stat(filepath.Join(realDst, "empty-dir")); err != nil || !info.IsDir() {
		t.Fatalf("empty-dir missing: %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(realDst, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale.txt still exists: %v", err)
	}

	// Retargeting the configured symlink mid-copy must fail closed without
	// publishing into the swapped destination.
	body := "retargeted"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("list-type"):
			fmt.Fprintf(w, "<ListBucketResult><Contents><Key>swap.txt</Key><Size>%d</Size></Contents></ListBucketResult>", len(body))
		case r.Method == http.MethodHead:
		case r.Method == http.MethodGet && r.URL.Path == "/bucket/swap.txt":
			_ = os.Remove(linkDst)
			if err := os.Symlink(other, linkDst); err != nil {
				t.Error(err)
			}
			http.ServeContent(w, r, "swap.txt", time.Unix(2, 0), strings.NewReader(body))
		}
	}))
	defer server.Close()
	r = runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--skip-errors", "b4/bucket", linkDst)
	if r.exitCode != 1 {
		t.Fatalf("retargeted symlink mirror succeeded: exit=%d %s", r.exitCode, r.stdout)
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatalf("retargeted destination modified: %v %v", entries, err)
	}
}

func TestMirrorLocklessStageLifecycle(t *testing.T) {
	const child = "MCLI_TEST_LOCKLESS_STAGE_CHILD"
	if dst := os.Getenv(child); dst != "" {
		const id = "11111111-2222-4333-8444-555555555555"
		name := mirrorStagePrefix + id
		stageDir := filepath.Join(dst, name)
		if err := os.Mkdir(stageDir, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := fmt.Sprintf("%s%s\n%s\n%d\nfile.txt", mirrorLocklessMagic, name, mirrorStageHostToken(), os.Getpid())
		if err := os.WriteFile(filepath.Join(stageDir, "restore-target"), []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "new"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		if os.Getenv(child+"_WITH_ORIGINAL") == "1" {
			if err := os.WriteFile(filepath.Join(stageDir, "original"), []byte("backup"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(0)
	}

	// 1. Live same-host PID keeps the lockless stage active and hidden.
	liveRoot := t.TempDir()
	const liveID = "22222222-3333-4444-8555-666666666666"
	liveName := mirrorStagePrefix + liveID
	liveDir := filepath.Join(liveRoot, liveName)
	if err := os.Mkdir(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	liveMarker := fmt.Sprintf("%s%s\n%s\n%d\nlive.txt", mirrorLocklessMagic, liveName, mirrorStageHostToken(), os.Getpid())
	if err := os.WriteFile(filepath.Join(liveDir, "restore-target"), []byte(liveMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if state, err := inspectMirrorStage(nil, liveDir, true); err != nil || state != activeMirrorStage {
		t.Fatalf("live lockless stage: state=%v err=%v", state, err)
	}

	// 2. Dead same-host PID without "original" is reclaimed cleanly; with "original" fails closed.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, withOriginal := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("fresh"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMirrorLocklessStageLifecycle$")
		cmd.Env = append(os.Environ(), child+"="+dst)
		if withOriginal {
			cmd.Env = append(cmd.Env, child+"_WITH_ORIGINAL=1")
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child setup failed: %v: %s", err, out)
		}
		stagePath := filepath.Join(dst, mirrorStagePrefix+"11111111-2222-4333-8444-555555555555")
		// Dry-run must not delete the stage.
		_ = runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--dry-run", src, dst)
		if _, err := os.Stat(stagePath); err != nil {
			t.Fatalf("dry-run removed lockless stage: %v", err)
		}
		r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", src, dst)
		if withOriginal {
			got, err := os.ReadFile(filepath.Join(stagePath, "original"))
			if r.exitCode != 1 || err != nil || string(got) != "backup" {
				t.Fatalf("lockless stage with original: exit=%d got=%q err=%v out=%s", r.exitCode, got, err, r.stdout)
			}
		} else {
			got, err := os.ReadFile(filepath.Join(dst, "file.txt"))
			if r.exitCode != 0 || err != nil || string(got) != "fresh" {
				t.Fatalf("lockless stage reclaim failed: exit=%d got=%q err=%v out=%s", r.exitCode, got, err, r.stdout)
			}
			if _, err := os.Stat(stagePath); !os.IsNotExist(err) {
				t.Fatalf("reclaimed lockless stage still exists: %v", err)
			}
		}
	}
}

func TestMirrorExFATPublicationAndOverwrite(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS hdiutil exFAT volume test")
	}
	if _, err := exec.LookPath("hdiutil"); err != nil {
		t.Skip("hdiutil unavailable")
	}
	work := t.TempDir()
	dmg := filepath.Join(work, "exfat.dmg")
	mnt := filepath.Join(work, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "hdiutil", "create", "-size", "16m", "-fs", "ExFAT", "-volname", "MCLIEXFAT", dmg).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create exFAT unavailable: %v (%s)", err, out)
	}
	if out, err := exec.CommandContext(t.Context(), "hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, dmg).CombinedOutput(); err != nil {
		t.Skipf("hdiutil attach exFAT unavailable: %v (%s)", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("hdiutil", "detach", "-force", mnt).Run()
	})

	src := t.TempDir()
	dst := filepath.Join(mnt, "backup")
	if err := os.WriteFile(filepath.Join(src, "sample.txt"), []byte("version-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "http://localhost", nil, "--json", "mirror", src, dst)
	if got, err := os.ReadFile(filepath.Join(dst, "sample.txt")); r.exitCode != 0 || err != nil || string(got) != "version-1" {
		t.Fatalf("exFAT create failed: exit=%d got=%q err=%v out=%s stderr=%s", r.exitCode, got, err, r.stdout, r.stderr)
	}
	if err := os.WriteFile(filepath.Join(src, "sample.txt"), []byte("version-2-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = runCLI(t, "http://localhost", nil, "--json", "mirror", "--overwrite", src, dst)
	if got, err := os.ReadFile(filepath.Join(dst, "sample.txt")); r.exitCode != 0 || err != nil || string(got) != "version-2-longer" {
		t.Fatalf("exFAT overwrite failed: exit=%d got=%q err=%v out=%s stderr=%s", r.exitCode, got, err, r.stdout, r.stderr)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "._") || e.Name() == "sample.txt" {
			continue
		}
		t.Fatalf("unexpected staging residue on exFAT: %s", e.Name())
	}
}
