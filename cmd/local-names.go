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
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Folding only selects candidates. The destination filesystem decides
// whether two spellings denote one directory entry.
func foldLocalName(name string) string {
	return cases.Fold().String(norm.NFC.String(name))
}

// Probe two components in a private directory on the nearest existing
// ancestor's volume. Never create or replace either destination entry.
func probeLocalNames(dir, a, b string) (bool, error) {
	for {
		probeDir, err := os.MkdirTemp(dir, ".mcli-names-")
		if (os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR)) && filepath.Dir(dir) != dir {
			dir = filepath.Dir(dir)
			continue
		}
		if err != nil {
			return false, err
		}
		defer os.RemoveAll(probeDir)
		first := filepath.Join(probeDir, a)
		if err := os.WriteFile(first, nil, 0o600); err != nil {
			return false, err
		}
		_, err = os.Lstat(filepath.Join(probeDir, b))
		if os.IsNotExist(err) {
			return false, nil
		}
		return err == nil, err
	}
}

// Cache the representative spelling of each destination directory. A worker
// may create a missing directory between visits, so keep its original identity
// even after it appears. Follow existing directory links, never the leaf file
// (publication replaces a directory entry, including a hard link).
type localCopyDirs struct {
	paths     map[string]string
	spellings map[string][]string
}

func (d *localCopyDirs) resolve(dir string) (string, error) {
	if known, ok := d.paths[dir]; ok {
		return known, nil
	}
	if d.paths == nil {
		d.paths = make(map[string]string)
		d.spellings = make(map[string][]string)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		// Match EvalSymlinks' drive letter even for a lowercase input.
		if len(filepath.VolumeName(abs)) == 2 {
			return strings.ToUpper(abs), nil
		}
		return abs, nil
	}
	parent, err = d.resolve(parent)
	if err != nil {
		return "", err
	}
	name := filepath.Base(abs)
	path := filepath.Join(parent, name)
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if info != nil && info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		path, err = d.resolve(resolved)
		if err != nil {
			return "", err
		}
	} else {
		if info != nil && info.IsDir() {
			stored, err := existingCopyDirName(path, name)
			if err != nil {
				return "", err
			}
			if stored != name {
				name = stored
				path = filepath.Join(parent, name)
			}
		}
		key := filepath.Join(parent, foldLocalName(name))
		for _, other := range d.spellings[key] {
			var same bool
			switch {
			case name == other:
				same = true
			case info != nil && info.IsDir():
				// The directories may be writable even though their parent
				// is not. Compare existing directories by identity.
				otherInfo, err := os.Lstat(filepath.Join(parent, other))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return "", err
				}
				same = otherInfo.IsDir() && os.SameFile(info, otherInfo)
			default:
				same, err = probeLocalNames(parent, other, name)
				if err != nil {
					return "", err
				}
			}
			if same {
				path = filepath.Join(parent, other)
				d.paths[dir] = path
				return path, nil
			}
		}
		d.spellings[key] = append(d.spellings[key], name)
	}
	d.paths[dir] = path
	return path, nil
}
