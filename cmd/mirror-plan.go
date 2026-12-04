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
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/minio/minio-go/v7/pkg/set"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// A remove pass can discover an omitted subtree, a conflicting local spelling
// or a listing error on its last page. Store pending changes outside the tree
// so object count does not determine the amount of RAM needed for the pass.
type mirrorQueue struct {
	file *os.File
	buf  *bufio.Writer
	enc  *gob.Encoder
	path string
}

func (q *mirrorQueue) add(u URLs) error {
	if q.file == nil {
		f, err := os.CreateTemp("", "mcli-mirror-*")
		if err != nil {
			return err
		}
		q.file = f
		// On POSIX an unlinked, open file also disappears on SIGINT.
		if err := os.Remove(f.Name()); err != nil {
			q.path = f.Name()
		}
		q.buf = bufio.NewWriter(f)
		q.enc = gob.NewEncoder(q.buf)
	}
	return q.enc.Encode(u)
}

func (q *mirrorQueue) close() {
	if q.file != nil {
		q.file.Close()
		if q.path != "" {
			os.Remove(q.path)
		}
	}
}

func (q *mirrorQueue) replay(ctx context.Context, visit func(URLs)) error {
	if q.file == nil {
		return nil
	}
	if err := q.buf.Flush(); err != nil {
		return err
	}
	if _, err := q.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	dec := gob.NewDecoder(bufio.NewReader(q.file))
	for ctx.Err() == nil {
		var u URLs
		if err := dec.Decode(&u); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		visit(u)
	}
	return ctx.Err()
}

// The ordered merge visits a directory and its descendants together. Keep
// sibling spellings only for directories on that traversal stack. Consult the
// actual target volume only when two spellings could refer to the same entry.
type mirrorNames struct {
	root        string
	dryRun      bool
	dirs        []mirrorNameDir
	blocked     map[string]error
	fileDirs    set.StringSet
	keepTargets set.StringSet
}

type mirrorNameDir struct {
	path  string
	names map[string][]mirrorSpelling
}

type mirrorSpelling struct {
	name                              string
	excluded, target                  bool
	sourceFile, sourceDir, targetFile bool
}

func (s mirrorSpelling) occupiesName() bool {
	return s.target || s.sourceFile || s.sourceDir
}

type mirrorNameSide uint8

const (
	targetName mirrorNameSide = iota
	sourceName
	excludedSourceName
)

func (n *mirrorNames) observe(key string, side mirrorNameSide, dir bool) {
	key = strings.TrimSuffix(key, "/")
	if key == "" {
		return
	}
	if !validMirrorLocalKey(key) {
		if side != excludedSourceName {
			n.blocked[key] = fmt.Errorf("object key %q cannot be represented as a local path", key)
		}
		return
	}
	parent := n.root
	parts := strings.Split(key, "/")
	for i, name := range parts {
		if i == len(n.dirs) || n.dirs[i].path != parent {
			n.dirs = append(n.dirs[:i], mirrorNameDir{parent, make(map[string][]mirrorSpelling)})
		}
		seen := n.dirs[i].names
		folded := cases.Fold().String(norm.NFC.String(name))
		idx := slices.IndexFunc(seen[folded], func(s mirrorSpelling) bool { return s.name == name })
		if idx < 0 {
			idx = len(seen[folded])
			seen[folded] = append(seen[folded], mirrorSpelling{name: name})
		}
		st := &seen[folded][idx]
		before := *st
		isDir := dir || i < len(parts)-1
		switch side {
		case excludedSourceName:
			st.excluded = true
			// A target file sorts before children under its exact prefix.
			// Excluding all of those children must not turn it into an orphan.
			if isDir && st.targetFile {
				n.fileDirs.Add(strings.Join(parts[:i+1], "/"))
			}
		case sourceName:
			st.sourceDir = st.sourceDir || isDir
			st.sourceFile = st.sourceFile || !isDir
		case targetName:
			st.target = true
			st.targetFile = st.targetFile || !isDir
		}
		if *st != before {
			for j, other := range seen[folded] {
				if j != idx {
					n.compareSpellings(parent, *st, other)
				}
			}
			if st.sourceDir && (st.targetFile || st.sourceFile) {
				rel := strings.Join(parts[:i+1], "/")
				if st.sourceFile {
					n.blocked[rel] = fmt.Errorf("%s is both a file and a directory in the source", rel)
				} else {
					n.fileDirs.Add(rel)
				}
			}
		}
		parent = filepath.Join(parent, name)
	}
}

// Selected sources and actual targets must have distinct spellings. An
// excluded source can protect an existing target from deletion through an
// alias. A selected source with the target's exact spelling may still copy.
func (n *mirrorNames) compareSpellings(parent string, a, b mirrorSpelling) {
	collision := a.occupiesName() && b.occupiesName()
	protectTarget := a.target && b.excluded || b.target && a.excluded
	if !collision && !protectTarget {
		return
	}
	alias, err := mirrorNamesAlias(parent, a.name, b.name, n.dryRun)
	if !alias && err == nil {
		return
	}
	dir, _ := filepath.Rel(n.root, parent)
	keyA, keyB := filepath.ToSlash(filepath.Join(dir, a.name)), filepath.ToSlash(filepath.Join(dir, b.name))
	if !collision && err == nil {
		if a.target {
			n.keepTargets.Add(keyA)
		} else {
			n.keepTargets.Add(keyB)
		}
		return
	}
	if err == nil {
		err = fmt.Errorf("%q and %q resolve to the same local entry in %s", a.name, b.name, parent)
	}
	n.blocked[keyA], n.blocked[keyB] = err, err
}

// Return the parent prefix without cleaning or otherwise changing the key.
func mirrorParent(key string) string {
	if i := strings.LastIndexByte(key, '/'); i >= 0 {
		return key[:i]
	}
	return ""
}

func (n *mirrorNames) keepsTarget(key string) bool {
	if n == nil {
		return false
	}
	key = strings.TrimSuffix(key, "/")
	if n.fileDirs.Contains(key) {
		return true // Replacement owns any removal of this regular file.
	}
	if len(n.keepTargets) == 0 {
		return false
	}
	for key != "" {
		if n.keepTargets.Contains(key) {
			return true
		}
		key = mirrorParent(key)
	}
	return false
}

func (n *mirrorNames) replacementRoot(key string) string {
	for key = strings.TrimSuffix(key, "/"); key != ""; key = mirrorParent(key) {
		if n.fileDirs.Contains(key) {
			return key
		}
	}
	return ""
}

// A replacement publishes a whole directory at once. Apply errors from the
// completed scan to the file that would be displaced before staging any copies.
func (n *mirrorNames) protectReplacements(source ClientURL, scan *mirrorScan) {
	blocked := make(map[string]error)
	for key, err := range n.blocked {
		if root := n.replacementRoot(key); root != "" {
			blocked[root] = err
		}
	}
	maps.Copy(n.blocked, blocked)
	if source.Type != fileSystem {
		return
	}
	for _, entries := range scan.entries {
		for _, entry := range entries {
			// A recorded directory could not be listed. Intentionally
			// ignored metadata files do not invalidate a replacement.
			if !entry.info.IsDir() {
				continue
			}
			rel, err := filepath.Rel(source.Path, entry.path)
			if err == nil && filepath.IsLocal(rel) {
				if root := n.replacementRoot(filepath.ToSlash(rel)); root != "" {
					n.blocked[root] = fmt.Errorf("unable to replace %s: source directory %s could not be listed", filepath.Join(n.root, root), entry.path)
				}
			}
		}
	}
}

func (n *mirrorNames) conflict(key string) error {
	if n == nil {
		return nil
	}
	for key = strings.TrimSuffix(key, "/"); key != ""; key = mirrorParent(key) {
		if err := n.blocked[key]; err != nil {
			return err
		}
	}
	return nil
}

func mirrorNamesAlias(dir, a, b string, dryRun bool) (bool, error) {
	one, e1 := os.Lstat(filepath.Join(dir, a))
	two, e2 := os.Lstat(filepath.Join(dir, b))
	if e1 != nil && !errors.Is(e1, os.ErrNotExist) && !errors.Is(e1, syscall.ENOTDIR) {
		return false, e1
	}
	if e2 != nil && !errors.Is(e2, os.ErrNotExist) && !errors.Is(e2, syscall.ENOTDIR) {
		return false, e2
	}
	if e1 == nil || e2 == nil {
		if e1 != nil || e2 != nil || !os.SameFile(one, two) {
			return false, nil
		}
		// Distinct hard-link directory entries on a sensitive filesystem.
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, err
		}
		var first, second bool
		for _, e := range entries {
			first = first || e.Name() == a
			second = second || e.Name() == b
		}
		return !first || !second, nil
	}
	// Neither spelling exists. Test these two names on the destination
	// filesystem without creating either user path. Dry runs never write.
	if dryRun {
		return false, nil
	}
	for {
		probeDir, err := os.MkdirTemp(dir, ".mcli-names-")
		if (os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR)) && filepath.Dir(dir) != dir {
			dir = filepath.Dir(dir)
			continue
		}
		if err != nil {
			return false, err
		}
		defer os.Remove(probeDir)
		first := filepath.Join(probeDir, a)
		if err := os.WriteFile(first, nil, 0o600); err != nil {
			return false, err
		}
		defer os.Remove(first)
		_, err = os.Lstat(filepath.Join(probeDir, b))
		if os.IsNotExist(err) {
			return false, nil
		}
		return err == nil, err
	}
}

func validMirrorLocalKey(key string) bool {
	local := filepath.FromSlash(key)
	return key != "." && filepath.IsLocal(local) && filepath.ToSlash(filepath.Clean(local)) == key
}

func mirrorKey(root ClientURL, key string) string {
	if root.Type == fileSystem {
		return filepath.ToSlash(key)
	}
	return key
}

func mirrorRelative(root, child ClientURL) string {
	base := strings.TrimRight(mirrorKey(root, root.Path), "/") + "/"
	return strings.TrimPrefix(mirrorKey(child, child.Path), base)
}

// If a copy fails, retain the previous contents of its directory. Recovery
// directories can have differently spelled keys on the remote side.
func mirrorCopyScope(key string) string {
	parts := strings.Split(strings.TrimSuffix(key, "/"), "/")
	for i, part := range parts {
		if strings.EqualFold(part, lostFoundDir) {
			return strings.Join(parts[:i+1], "/")
		}
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], "/")
}

// Compare failed copy scopes on the local volume. This also distinguishes
// two real directories named X and x on a case-sensitive destination.
func (p *mirrorPass) localPath(key string) string {
	root := p.job.sourceRoot
	if root.Type != fileSystem {
		root = p.job.targetRoot
	}
	return filepath.Join(root.Path, filepath.FromSlash(key))
}

func (p *mirrorPass) copyFailed(key string) (bool, error) {
	for prefix := strings.TrimSuffix(key, "/"); prefix != ""; prefix = mirrorParent(prefix) {
		hidden, err := p.failedCopies.hiddenEntry(p.localPath(prefix), false)
		if hidden || err != nil {
			return hidden, err
		}
	}
	return false, nil
}

// Only remove the listed entry. Directories are scheduled after children,
// and an excluded child, metadata file or newly created file keeps its parent.
func removeMirrorLocal(root, key string, listed *ClientContent) (bool, error) {
	key = filepath.FromSlash(strings.TrimSuffix(key, "/"))
	if !filepath.IsLocal(key) || filepath.Clean(key) != key || key == "." {
		return false, fmt.Errorf("invalid local mirror removal %q", key)
	}
	r, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		return false, err
	}
	defer r.Close()
	parent := "."
	for component := range strings.SplitSeq(key, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		info, err := r.Lstat(parent)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false, nil
		}
		if parent == key {
			if info.IsDir() != listed.Type.IsDir() {
				return false, nil
			}
			if info.Mode().IsRegular() && (info.Size() != listed.Size || !info.ModTime().Equal(listed.Time)) {
				return false, fmt.Errorf("%s changed after it was listed", filepath.Join(root, key))
			}
		}
	}
	if err := r.Remove(key); err != nil {
		if os.IsNotExist(err) || isSysErrNotEmpty(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

type mirrorDirReplacement struct {
	target   *ClientContent
	tmp      string
	original os.FileInfo
	failed   atomic.Bool
}

// Build the incoming tree alongside the old file. Consumers see the real
// directory only after every selected copy into it has succeeded.
func (r *mirrorDirReplacement) destination(suffix string) (string, error) {
	target := r.target.URL.Path
	if r.tmp == "" {
		info, err := os.Lstat(target)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s is no longer a regular file", target)
		}
		if info.Size() != r.target.Size || !info.ModTime().Equal(r.target.Time) {
			return "", fmt.Errorf("%s changed after it was listed", target)
		}
		r.original = info
		r.tmp, err = os.MkdirTemp(filepath.Dir(target), ".mcli-replace-")
		if err != nil {
			return "", err
		}
		if err := os.Mkdir(filepath.Join(r.tmp, "new"), 0o777); err != nil {
			return "", err
		}
	}
	name := filepath.Join(r.tmp, "new", filepath.FromSlash(suffix))
	if strings.HasSuffix(suffix, "/") {
		name += string(filepath.Separator)
	}
	return name, nil
}

func (r *mirrorDirReplacement) finish(commit bool) error {
	target := r.target.URL.Path
	if r.tmp == "" {
		return nil
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(r.tmp)
		}
	}()
	if !commit || r.failed.Load() {
		return nil
	}
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if !os.SameFile(info, r.original) || info.Size() != r.original.Size() || !info.ModTime().Equal(r.original.ModTime()) {
		return fmt.Errorf("%s changed during mirror", target)
	}
	backup := filepath.Join(r.tmp, "original")
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	// A concurrent writer can claim the path between the two renames. Link
	// the old regular file back exclusively on failure; preserve both files
	// if the destination has already been claimed.
	moved, err := os.Lstat(backup)
	if err == nil && (!os.SameFile(moved, r.original) || moved.Size() != r.original.Size() || !moved.ModTime().Equal(r.original.ModTime())) {
		err = fmt.Errorf("%s changed during mirror", target)
	}
	if err == nil {
		err = os.Rename(filepath.Join(r.tmp, "new"), target)
	}
	if err != nil {
		if restore := os.Link(backup, target); restore != nil {
			cleanup = false
			return fmt.Errorf("%w; original file retained at %s: %v", err, backup, restore)
		}
		return err
	}
	return nil
}

func checkMirrorEventName(root, key string, buckets set.StringSet) error {
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return fmt.Errorf("invalid local mirror path %q", key)
	}
	parent := root
	for i, name := range strings.Split(key, "/") {
		child := filepath.Join(parent, name)
		info, err := os.Lstat(child)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("local mirror path %s is a symlink", child)
		}
		if i != 0 || !buckets.Contains(name) || !info.IsDir() {
			entries, err := os.ReadDir(parent)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name }) {
				return fmt.Errorf("%s resolves to a differently spelled local entry", child)
			}
		}
		parent = child
	}
	return nil
}
