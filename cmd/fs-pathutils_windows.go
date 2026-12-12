//go:build windows

// Copyright (c) 2015-2021 MinIO, Inc.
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
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func normalizePath(path string) string {
	if filepath.VolumeName(path) == "" && strings.HasPrefix(path, "\\") {
		var err error
		path, err = syscall.FullPath(path)
		if err != nil {
			panic(err)
		}
	}
	return path
}

// EvalSymlinks expands short (8.3) components on Windows. Use the same
// stored spelling for the direct path, one cached directory at a time.
func existingCopyDirName(path, name string) (string, error) {
	p, err := windows.UTF16PtrFromString(copyLookupPath(path))
	if err != nil {
		return "", err
	}
	var data windows.Win32finddata
	h, err := windows.FindFirstFile(p, &data)
	if err == windows.ERROR_ACCESS_DENIED {
		// A parent may allow traversal but not enumeration. Keep its
		// original spelling as we do for paths that do not yet exist.
		return name, nil
	}
	if err != nil {
		return "", err
	}
	_ = windows.FindClose(h)
	return windows.UTF16ToString(data.FileName[:]), nil
}

// FindFirstFile lacks os.Lstat's long path handling. Only clean absolute
// directory paths reach this lookup. Leave device names alone.
func copyLookupPath(path string) string {
	if len(path) < 248 || strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path
	}
	if rest, ok := strings.CutPrefix(path, `\\`); ok {
		return `\\?\UNC\` + rest
	}
	return `\\?\` + path
}
