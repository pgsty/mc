//go:build darwin || freebsd || linux || netbsd || openbsd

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

	"golang.org/x/sys/unix"
)

func linkMirrorDownload(s *mirrorStage, source string, dst *os.Root, name string) error {
	return withMirrorDirFD(s.dir, func(from uintptr) error {
		return withMirrorDirFD(dst, func(to uintptr) error {
			return unix.Linkat(int(from), source, int(to), name, 0)
		})
	})
}
