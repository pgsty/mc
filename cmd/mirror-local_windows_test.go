//go:build windows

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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func TestMirrorWindowsStageDeletionRaces(t *testing.T) {
	t.Run("delete-pending-stage-and-ancestor", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		name := mirrorStagePrefix + uuid.NewString()
		parent, err := os.OpenRoot(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		if err := parent.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		pinned, err := parent.OpenRoot(name)
		if err != nil {
			t.Fatal(err)
		}
		defer pinned.Close()

		// Force classic delete-on-close while pinned holds the directory open,
		// reproducing STATUS_DELETE_PENDING -> ERROR_ACCESS_DENIED deterministically.
		err = withMirrorHandle(parent, name, windows.DELETE, windows.FILE_DIRECTORY_FILE, func(h windows.Handle) error {
			del := byte(1)
			return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1)
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, lstatErr := parent.Lstat(name); !os.IsPermission(lstatErr) && !os.IsNotExist(lstatErr) {
			t.Fatalf("expected delete-pending permission or not-exist error, got %v", lstatErr)
		}

		s := mirrorStage{parent: parent, dir: pinned, name: name}
		_, childErr := pinned.Lstat("restore-target")
		if !s.childGone("restore-target", childErr) {
			t.Fatalf("expected childGone on delete-pending stage, err=%v", childErr)
		}
		if sub, openErr := mirrorOpenDir(nil, filepath.Join(dst, name, "nested"), false); !os.IsNotExist(openErr) {
			if sub != nil {
				sub.Close()
			}
			t.Fatalf("expected not-exist for child under delete-pending ancestor, got %v", openErr)
		}
		if state, err := inspectMirrorStage(nil, filepath.Join(dst, name), true); err != nil || state != cleanedMirrorStage {
			t.Fatalf("inspect delete-pending stage: state=%v err=%v", state, err)
		}
		r := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", src, dst)
		if r.exitCode != 0 || bytes.Contains(r.stdout, []byte(mirrorStagePrefix)) {
			t.Fatalf("mirror --remove over delete-pending stage: exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
		}
	})

	t.Run("deferred-marker-close-backoff", func(t *testing.T) {
		dst := t.TempDir()
		parent, err := os.OpenRoot(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		stage, err := newMirrorStage(parent, "file")
		if err != nil {
			t.Fatal(err)
		}
		reader, err := stage.dir.Open("restore-target")
		if err != nil {
			stage.lock.Close()
			stage.dir.Close()
			t.Fatal(err)
		}

		// Simulate a filesystem without POSIX delete (e.g. FAT32/exFAT) where
		// unlinking the marker defers directory entry removal until reader closes.
		err = withMirrorHandle(stage.dir, "restore-target", windows.DELETE, 0, func(h windows.Handle) error {
			del := byte(1)
			return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1)
		})
		stage.lock.Close()
		stage.dir.Close()
		if err != nil {
			reader.Close()
			t.Fatal(err)
		}
		if rmErr := removeMirrorDirectory(parent, stage.name); !isSysErrNotEmpty(rmErr) {
			reader.Close()
			t.Fatalf("expected directory-not-empty while reader is open, got %v", rmErr)
		}

		go func() {
			time.Sleep(25 * time.Millisecond)
			_ = reader.Close()
		}()
		if err := removeCleanedMirrorStage(parent, stage.name); err != nil {
			t.Fatalf("removeCleanedMirrorStage: %v", err)
		}
		if _, err := parent.Lstat(stage.name); !os.IsNotExist(err) {
			t.Fatalf("stage still present after backoff: %v", err)
		}
	})

	t.Run("live-child-fails-immediately", func(t *testing.T) {
		dst := t.TempDir()
		parent, err := os.OpenRoot(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		name := mirrorStagePrefix + uuid.NewString()
		if err := parent.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, name, "unexpected"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		err = removeCleanedMirrorStage(parent, name)
		if !isSysErrNotEmpty(err) {
			t.Fatalf("expected directory-not-empty for live child, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("unexpected backoff on live child: %v", elapsed)
		}
		if b, err := os.ReadFile(filepath.Join(dst, name, "unexpected")); err != nil || string(b) != "keep" {
			t.Fatalf("live child altered: %q %v", b, err)
		}
	})

	t.Run("locked-marker-boundary", func(t *testing.T) {
		dst := t.TempDir()
		for _, size := range []int{mirrorStageMaxMarker, mirrorStageLockByte} {
			dirPath := filepath.Join(dst, ".mcli-replace-custom")
			_ = os.RemoveAll(dirPath)
			if err := os.Mkdir(dirPath, 0o700); err != nil {
				t.Fatal(err)
			}
			markerPath := filepath.Join(dirPath, "restore-target")
			f, err := os.OpenFile(markerPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(strings.Repeat("x", size)); err != nil {
				f.Close()
				t.Fatal(err)
			}
			locked, err := tryMirrorLock(f)
			if err != nil || !locked {
				f.Close()
				t.Fatalf("lock size=%d: locked=%v err=%v", size, locked, err)
			}
			state, inspectErr := inspectMirrorStage(nil, dirPath, false)
			f.Close()
			if inspectErr != nil || state != notMirrorStage {
				t.Fatalf("size=%d: state=%v err=%v", size, state, inspectErr)
			}
		}
	})

	t.Run("directory-probe", func(t *testing.T) {
		dst := t.TempDir()
		parent, err := os.OpenRoot(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		fileName := mirrorStagePrefix + uuid.NewString()
		dirName := mirrorStagePrefix + uuid.NewString()
		if err := parent.WriteFile(fileName, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := parent.Mkdir(dirName, 0o700); err != nil {
			t.Fatal(err)
		}
		if isMirrorStageDir(parent, fileName) {
			t.Fatalf("regular file %s reported as stage directory", fileName)
		}
		if !isMirrorStageDir(parent, dirName) {
			t.Fatalf("directory %s not reported as stage directory", dirName)
		}
	})
}
