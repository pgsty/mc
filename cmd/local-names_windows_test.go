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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCopyShortDirectoryName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(root, "destination with a long name")
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	size, err := windows.GetShortPathName(p, nil, 0)
	if err != nil || size == 0 {
		t.Fatalf("short path buffer size %d: %v", size, err)
	}
	buf := make([]uint16, size)
	n, err := windows.GetShortPathName(p, &buf[0], size)
	if err != nil || n >= uint32(len(buf)) {
		t.Fatalf("GetShortPathName returned length %d, err=%v", n, err)
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(filepath.Base(short), filepath.Base(long)) {
		t.Skip("8.3 names are disabled on this volume")
	}
	checkCopyDirectoryAlias(t, long, short)
}

func checkCopyDirectoryAlias(t *testing.T, a, b string) {
	t.Helper()
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		var destinations copyDestinations
		for i, parent := range pair {
			target := filepath.Join(parent, "missing", "item")
			src := []string{"first", "second"}[i]
			added, err := destinations.add(*newClientURL(src), *newClientURL(target))
			if i == 0 && (!added || err != nil) || i == 1 && (added || err == nil || !strings.Contains(err.Error(), "same destination")) {
				t.Errorf("pair %v source %s: added=%v err=%v", pair, src, added, err)
			}
		}
	}
}

func TestCopyWindowsDriveAndLongNames(t *testing.T) {
	root := t.TempDir()
	if drive := filepath.VolumeName(root); len(drive) == 2 {
		checkCopyDirectoryAlias(t, strings.ToUpper(drive)+root[2:], strings.ToLower(drive)+root[2:])
	}
	deep := filepath.Join(root, strings.Repeat("child-directory"+string(filepath.Separator), 20))
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	var dirs localCopyDirs
	if _, err := dirs.resolve(deep); err != nil {
		t.Fatalf("resolve long parent: %v", err)
	}
}

func TestCopyLookupPath(t *testing.T) {
	name := strings.Repeat("long", 75)
	for _, tc := range []struct{ path, want string }{
		{`c:\short`, `c:\short`},
		{`C:\` + name, `\\?\C:\` + name},
		{`\\host\share\` + name, `\\?\UNC\host\share\` + name},
		{`\\?\C:\` + name, `\\?\C:\` + name},
		{`\\.\C:\` + name, `\\.\C:\` + name},
	} {
		if got := copyLookupPath(tc.path); got != tc.want {
			t.Errorf("copyLookupPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}
