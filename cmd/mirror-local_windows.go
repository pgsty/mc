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
	"path/filepath"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func listedMirrorID(path string, info os.FileInfo) (*mirrorFileID, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if wrapped, ok := info.(mirrorNamedInfo); ok {
		info = wrapped.FileInfo
	}
	return mirrorHandleID(f, info)
}

func currentMirrorID(parent *os.Root, name string, info os.FileInfo) (*mirrorFileID, error) {
	f, err := parent.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mirrorHandleID(f, info)
}

func mirrorHandleID(f *os.File, info os.FileInfo) (*mirrorFileID, error) {
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("mirror entry %s changed", f.Name())
	}
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); err != nil {
		return nil, err
	}
	ino := uint64(st.FileIndexHigh)<<32 | uint64(st.FileIndexLow)
	if ino == 0 {
		return nil, fmt.Errorf("cannot identify mirror entry %s", f.Name())
	}
	return &mirrorFileID{Device: uint64(st.VolumeSerialNumber), Inode: ino, ChangeNS: st.CreationTime.Nanoseconds()}, nil
}

func newMirrorSpill() (*os.File, error) {
	path := filepath.Join(os.TempDir(), "mcli-mirror-"+uuid.NewString())
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|windows.FILE_FLAG_DELETE_ON_CLOSE, 0o600)
}

func tryMirrorLock(f *os.File) (bool, error) {
	// Lock a byte beyond the signature so other processes can still read it.
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{Offset: 4096})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func withMirrorDeleteHandle(parent *os.Root, name string, requiredType uint32, op func(windows.Handle) error) error {
	return withMirrorDirFD(parent, func(fd uintptr) error {
		n, err := windows.NewNTUnicodeString(name)
		if err != nil {
			return err
		}
		attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(fd), ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
		attrs.Length = uint32(unsafe.Sizeof(attrs))
		var h windows.Handle
		err = windows.NtCreateFile(&h, windows.DELETE|windows.SYNCHRONIZE, &attrs, &windows.IO_STATUS_BLOCK{}, nil, 0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
			requiredType|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
		if status, ok := err.(windows.NTStatus); ok {
			return status.Errno()
		}
		if err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		return op(h)
	})
}

func removeMirrorDirectory(parent *os.Root, name string) error {
	err := withMirrorDeleteHandle(parent, name, windows.FILE_DIRECTORY_FILE, func(h windows.Handle) error {
		del := byte(1)
		return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1)
	})
	if err != nil {
		return &os.PathError{Op: "rmdir", Path: filepath.Join(parent.Name(), name), Err: err}
	}
	return nil
}

func mirrorRenameExclusive(src *os.Root, old string, dest *os.Root, target string) error {
	return withMirrorDeleteHandle(src, old, 0, func(h windows.Handle) error {
		return withMirrorDirFD(dest, func(dst uintptr) error {
			name, err := windows.UTF16FromString(target)
			if err != nil {
				return err
			}
			// FILE_RENAME_INFORMATION with ReplaceIfExists left at zero.
			var rename struct {
				Replace uint32
				Parent  windows.Handle
				Length  uint32
				Name    [256]uint16
			}
			if len(name)-1 > len(rename.Name) {
				return windows.ERROR_FILENAME_EXCED_RANGE
			}
			rename.Parent = windows.Handle(dst)
			rename.Length = uint32(copy(rename.Name[:], name[:len(name)-1]) * 2)
			err = windows.NtSetInformationFile(h, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&rename)), uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation)
			if status, ok := err.(windows.NTStatus); ok {
				return status.Errno()
			}
			return err
		})
	})
}

func claimMirrorOriginal(s *mirrorStage) error {
	return mirrorRenameExclusive(s.parent, s.target, s.dir, "original")
}
