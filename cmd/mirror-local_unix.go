//go:build darwin || freebsd || linux || netbsd || openbsd || solaris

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
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func listedMirrorID(path string, info os.FileInfo) (*mirrorFileID, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return nil, fmt.Errorf("cannot identify mirror entry %s", path)
	}
	id := &mirrorFileID{Device: uint64(st.Dev), Inode: uint64(st.Ino)}
	// Pruning children and sibling hard links can itself change ctime.
	if info.Mode().IsRegular() && st.Nlink == 1 {
		id.ChangeNS = mirrorCTime(st)
	}
	return id, nil
}

func currentMirrorID(_ *os.Root, name string, info os.FileInfo) (*mirrorFileID, error) {
	return listedMirrorID(name, info)
}

func removeMirrorDirectory(parent *os.Root, name string) error {
	return withMirrorDirFD(parent, func(fd uintptr) error { return unix.Unlinkat(int(fd), name, unix.AT_REMOVEDIR) })
}

func removeCleanedMirrorStage(parent *os.Root, name string) error {
	return ignoreMissingMirrorDir(removeMirrorDirectory(parent, name))
}

func isMirrorStageGone(_ *os.Root, _ string, err error) bool {
	return os.IsNotExist(err)
}

func isMirrorStageDir(_ *os.Root, _ string) bool {
	return false
}

func newMirrorSpill() (*os.File, error) {
	f, err := os.CreateTemp("", "mcli-mirror-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close(), os.Remove(f.Name()))
	}
	return f, nil
}

func mirrorRenameExclusive(src *os.Root, old string, dst *os.Root, name string) error {
	return withMirrorDirFD(src, func(from uintptr) error {
		return withMirrorDirFD(dst, func(to uintptr) error { return mirrorRenameatExclusive(int(from), old, int(to), name) })
	})
}

// The receiving directory is private and locked. Use its pinned descriptor
// even on systems without exclusive rename support.
func claimMirrorOriginal(s *mirrorStage) error {
	if _, err := s.dir.Lstat("original"); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return s.recoveryError()
	}
	return withMirrorDirFD(s.parent, func(from uintptr) error {
		return withMirrorDirFD(s.dir, func(to uintptr) error { return unix.Renameat(int(from), s.target, int(to), "original") })
	})
}

func tryMirrorLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func mirrorLockUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOLCK)
}

func mirrorPublishExclusiveUnsupported(linkErr, renameErr error) bool {
	linkUnsupported := errors.Is(linkErr, errors.ErrUnsupported) ||
		errors.Is(linkErr, unix.ENOTSUP) || errors.Is(linkErr, unix.EOPNOTSUPP) ||
		errors.Is(linkErr, unix.ENOSYS) || errors.Is(linkErr, unix.EPERM)
	renameUnsupported := errors.Is(renameErr, errors.ErrUnsupported) ||
		errors.Is(renameErr, unix.ENOTSUP) || errors.Is(renameErr, unix.EOPNOTSUPP) ||
		errors.Is(renameErr, unix.ENOSYS) || errors.Is(renameErr, unix.EINVAL)
	return linkUnsupported && renameUnsupported
}

func mirrorRenameReplace(src *os.Root, old string, dst *os.Root, name string) error {
	return withMirrorDirFD(src, func(from uintptr) error {
		return withMirrorDirFD(dst, func(to uintptr) error { return unix.Renameat(int(from), old, int(to), name) })
	})
}

func mirrorProcessAlive(pid int) bool {
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
