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
	"bytes"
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

// The last page can still invalidate a removal. Hold small encoded plans in
// memory and spill larger plans to a private temporary file.
const mirrorQueueMemory = 256 << 10

type mirrorQueue struct {
	small bytes.Buffer
	file  *os.File
	buf   *bufio.Writer
	enc   *gob.Encoder
	path  string
}

func (q *mirrorQueue) Write(data []byte) (int, error) {
	if q.file == nil {
		if len(data) <= mirrorQueueMemory-q.small.Len() {
			return q.small.Write(data)
		}
		f, err := os.CreateTemp("", "mcli-mirror-*")
		if err != nil {
			return 0, fmt.Errorf("cannot spill mirror plan to %s: %w", os.TempDir(), err)
		}
		q.file = f
		// An unlinked, open file also disappears on process exit on POSIX.
		if err := os.Remove(f.Name()); err != nil {
			q.path = f.Name()
		}
		q.buf = bufio.NewWriter(f)
		if _, err := q.small.WriteTo(q.buf); err != nil {
			return 0, err
		}
		q.small = bytes.Buffer{}
	}
	return q.buf.Write(data)
}

func (q *mirrorQueue) add(u URLs) error {
	if q.enc == nil {
		q.enc = gob.NewEncoder(q)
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

func (q *mirrorQueue) flush() error {
	if q.buf != nil {
		return q.buf.Flush()
	}
	return nil
}

func (q *mirrorQueue) replay(ctx context.Context, visit func(URLs)) error {
	var reader io.Reader = bytes.NewReader(q.small.Bytes())
	if q.file != nil {
		if _, err := q.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		reader = bufio.NewReader(q.file)
	}
	dec := gob.NewDecoder(reader)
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
	root          string
	dryRun        bool
	dirs          []mirrorNameDir
	blocked       map[string]error
	fileDirs      set.StringSet
	keepTargets   set.StringSet
	watchExcluded *mirrorExcludedNames
	// Collect only normalization aliases that actually exist on the destination.
	normRoots    set.StringSet
	remap        mirrorNormNames
	mixed        set.StringSet
	discoverNorm bool
	aligned      mirrorNormNames
}

type mirrorNameDir struct {
	path      string
	names     map[string][]mirrorSpelling
	localFold map[string][]string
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
			n.dirs = append(n.dirs[:i], mirrorNameDir{path: parent, names: make(map[string][]mirrorSpelling)})
		}
		seen := n.dirs[i].names
		folded := mirrorFoldName(name)
		idx := slices.IndexFunc(seen[folded], func(s mirrorSpelling) bool { return s.name == name })
		if idx < 0 {
			idx = len(seen[folded])
			seen[folded] = append(seen[folded], mirrorSpelling{name: name})
		}
		st := &seen[folded][idx]
		before := *st
		isDir := dir || i < len(parts)-1
		if len(n.aligned) != 0 && side != targetName {
			choice := n.aligned[norm.NFC.String(parent)][norm.NFC.String(name)]
			if choice.source != "" && choice.source != name {
				err := fmt.Errorf("source names %+q and %+q now resolve to the same local entry", choice.source, name)
				n.blocked[strings.Join(parts[:i+1], "/")] = err
				n.blocked[strings.Join(append(slices.Clone(parts[:i]), choice.source), "/")] = err
			}
		}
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

func mirrorFoldName(name string) string {
	return cases.Fold().String(norm.NFC.String(name))
}

// Index only components whose source spelling addresses a differently named
// entry on this volume. The second comparison lists these local entries in
// source byte order, including interleaved keys and descendants.
type (
	mirrorNormName  struct{ local, source string }
	mirrorNormNames map[string]map[string]mirrorNormName
)

// A raw ordered merge queues every selected child under a mismatched prefix.
// Resolve just those prefixes in the completed plan. Ordinary mirrors never
// need this extra directory lookup or a second listing.
func (n *mirrorNames) collectNormalization(key string) {
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return
	}
	parent := filepath.Clean(n.root)
	within := false
	for i, name := range strings.Split(key, "/") {
		child := filepath.Join(parent, name)
		if n.mixed.Contains(norm.NFC.String(child)) {
			return
		}
		within = within || n.normRoots.Contains(child)
		if i == len(n.dirs) || n.dirs[i].path != parent {
			n.dirs = append(n.dirs[:i], mirrorNameDir{path: parent})
		}
		if within {
			local, err := n.dirs[i].localAlias(name)
			if err == nil && local != "" && norm.NFC.String(local) == norm.NFC.String(name) {
				n.noteNormalization(parent, local, name)
			}
		}
		parent = child
	}
}

// Consult the volume before treating two byte-distinct names as aliases.
func (d *mirrorNameDir) localAlias(name string) (string, error) {
	if d.localFold == nil {
		entries, err := os.ReadDir(d.path)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		d.localFold = make(map[string][]string, len(entries))
		for _, entry := range entries {
			fold := mirrorFoldName(entry.Name())
			d.localFold[fold] = append(d.localFold[fold], entry.Name())
		}
	}
	candidates := d.localFold[mirrorFoldName(name)]
	if slices.Contains(candidates, name) {
		return "", nil
	}
	for _, local := range candidates {
		same, err := mirrorNamesAlias(d.path, name, local, true)
		if same || err != nil {
			return local, err
		}
	}
	return "", nil
}

func (n *mirrorNames) noteNormalization(parent, local, name string) {
	parent = norm.NFC.String(parent)
	form := norm.NFC.String(name)
	if n.remap == nil {
		n.remap = make(mirrorNormNames)
	}
	if n.remap[parent] == nil {
		n.remap[parent] = make(map[string]mirrorNormName)
	}
	n.remap[parent][form] = mirrorNormName{local: local, source: name}
}

// A local source may list an NFD name before ASCII siblings while S3 lists
// the corresponding NFC key after them. Align only spellings which actually
// address one local directory entry. S3 itself orders keys by their bytes.
func (n *mirrorNames) observeRemote(key string, unmatched bool, buckets set.StringSet) error {
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return nil
	}
	parent := n.root
	parts := strings.Split(key, "/")
	for i, name := range parts {
		form := norm.NFC.String(name)
		choice := n.aligned[norm.NFC.String(parent)][form]
		if i == len(n.dirs) || n.dirs[i].path != parent {
			n.dirs = append(n.dirs[:i], mirrorNameDir{path: parent})
		}
		other := choice.source
		// Exact matches already use the right spelling. Top-level bucket
		// names have been checked and aligned by bucket reconciliation.
		if unmatched && other == "" && !(i == 0 && buckets.Contains(name)) {
			local, err := n.dirs[i].localAlias(name)
			if err != nil {
				return err
			}
			if n.discoverNorm && local != "" && norm.NFC.String(local) == form {
				n.noteNormalization(parent, local, name)
			} else {
				other = local
			}
		}
		if other != "" && other != name {
			err := fmt.Errorf("names %+q and %+q resolve to the same local source entry in %s", other, name, parent)
			n.blocked[strings.Join(parts[:i+1], "/")] = err
			local := strings.Join(append(slices.Clone(parts[:i]), other), "/")
			n.blocked[local] = err
			// The second listing may be presenting this local entry under a
			// third, canonically equivalent spelling already present in S3.
			n.blocked[n.aligned.mappedKey(n.root, local, false)] = err
			return err
		}
		parent = filepath.Join(parent, name)
	}
	return nil
}

func (n *mirrorNames) checkSource(key string) error {
	if len(n.aligned) == 0 {
		return nil
	}
	parent := n.root
	for name := range strings.SplitSeq(strings.TrimSuffix(key, "/"), "/") {
		choice := n.aligned[norm.NFC.String(parent)][norm.NFC.String(name)]
		if choice.source != "" && choice.local == name {
			return fmt.Errorf("local source entry %+q changed while aligning target name %+q in %s", name, choice.source, parent)
		}
		parent = filepath.Join(parent, name)
	}
	return nil
}

// Both names were present in the source. Keep the raw-spelling conflict and
// exclusion rules even when only one of the source keys was selected.
func (n *mirrorNames) mixedNormalization(parent, form string) {
	if n.mixed == nil {
		n.mixed = set.NewStringSet()
	}
	parent = norm.NFC.String(parent)
	n.mixed.Add(filepath.Join(parent, form))
}

func (names mirrorNormNames) mappedKey(root, key string, toLocal bool) string {
	if len(names) == 0 || key == "" {
		return key
	}
	parts := strings.Split(key, "/")
	dir := filepath.Clean(root)
	for i, name := range parts {
		entry, ok := names[norm.NFC.String(dir)][norm.NFC.String(name)]
		if toLocal && ok && name == entry.source {
			parts[i] = entry.local
		} else if !toLocal && ok && name == entry.local {
			parts[i] = entry.source
		}
		dir = filepath.Join(dir, name)
	}
	return strings.Join(parts, "/")
}

// Selected sources and actual targets must have distinct spellings. An
// excluded source can protect an existing target through an alias. New
// children can still be copied into a retained directory.
func (n *mirrorNames) compareSpellings(parent string, a, b mirrorSpelling) {
	if n.discoverNorm && (a.excluded || a.sourceDir || a.sourceFile) && (b.excluded || b.sourceDir || b.sourceFile) &&
		norm.NFC.String(a.name) == norm.NFC.String(b.name) {
		n.mixedNormalization(parent, norm.NFC.String(a.name))
	}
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
	if n.discoverNorm && err == nil && norm.NFC.String(a.name) == norm.NFC.String(b.name) {
		if n.normRoots == nil {
			n.normRoots = set.NewStringSet()
		}
		if a.target && (b.sourceFile || b.sourceDir) {
			n.normRoots.Add(filepath.Join(parent, b.name))
		}
		if b.target && (a.sourceFile || a.sourceDir) {
			n.normRoots.Add(filepath.Join(parent, a.name))
		}
	}
	if err == nil {
		err = fmt.Errorf("%+q and %+q resolve to the same local entry in %s", a.name, b.name, parent)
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
	return n.keepsExcludedTarget(key)
}

func (n *mirrorNames) keepsExcludedTarget(key string) bool {
	if n == nil || len(n.keepTargets) == 0 {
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

// Keep the spelling of each excluded source key while watching. Counts let
// one child disappear without unprotecting a directory shared by its siblings.
type mirrorExcludedNames struct {
	keys     set.StringSet
	prefixes map[string]map[string]int
}

func (e *mirrorExcludedNames) update(key string, present bool) {
	if e == nil || e.keys.Contains(key) == present || !validMirrorLocalKey(strings.TrimSuffix(key, "/")) {
		return
	}
	if e.keys == nil {
		e.keys = set.NewStringSet()
		e.prefixes = make(map[string]map[string]int)
	}
	if present {
		e.keys.Add(key)
	} else {
		delete(e.keys, key)
	}
	for prefix := strings.TrimSuffix(key, "/"); prefix != ""; prefix = mirrorParent(prefix) {
		fold := mirrorFoldName(prefix)
		if present {
			if e.prefixes[fold] == nil {
				e.prefixes[fold] = make(map[string]int)
			}
			e.prefixes[fold][prefix]++
		} else {
			e.prefixes[fold][prefix]--
			if e.prefixes[fold][prefix] == 0 {
				delete(e.prefixes[fold], prefix)
			}
			if len(e.prefixes[fold]) == 0 {
				delete(e.prefixes, fold)
			}
		}
	}
}

func (e *mirrorExcludedNames) protects(root, key string) (bool, error) {
	if e == nil || len(e.keys) == 0 {
		return false, nil
	}
	for prefix := strings.TrimSuffix(key, "/"); prefix != ""; prefix = mirrorParent(prefix) {
		parent := mirrorParent(prefix)
		for other := range e.prefixes[mirrorFoldName(prefix)] {
			if other == prefix || mirrorParent(other) != parent {
				continue
			}
			alias, err := mirrorNamesAlias(filepath.Join(root, parent), filepath.Base(prefix), filepath.Base(other), true)
			if alias || err != nil {
				return alias, err
			}
		}
	}
	return false, nil
}

// A selected key may have the target's exact spelling while a differently
// spelled, excluded source key also denotes that file on this volume.
func (n *mirrorNames) checkCopy(root, key string) error {
	key = strings.TrimSuffix(key, "/")
	if !n.keepsExcludedTarget(key) {
		return nil
	}
	return checkExcludedMirrorCopy(root, key)
}

func checkExcludedMirrorCopy(root, key string) error {
	for key != "" {
		name := filepath.Join(root, filepath.FromSlash(key))
		info, err := os.Lstat(name)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is protected by an excluded source name", name)
			}
			return nil
		}
		if !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
		key = mirrorParent(key)
	}
	return nil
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
		if err := os.WriteFile(filepath.Join(r.tmp, "restore-target"), []byte(mirrorRestoreMagic+filepath.Base(target)), 0o600); err != nil {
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

// A process can exit after moving the old file but before publishing the
// directory or restoring the file. Keep its recovery copy out of later plans.
const mirrorRestoreMagic = "mcli mirror replacement v1\n"

// A second mirror must not prune files from beneath an in-flight copy. After
// a crash, the presence of original means the previous backup needs recovery.
func inspectMirrorStage(dir string) (bool, error) {
	suffix, stageName := strings.CutPrefix(filepath.Base(dir), ".mcli-replace-")
	if !stageName {
		return false, nil
	}
	backup := filepath.Join(dir, "original")
	marker := filepath.Join(dir, "restore-target")
	info, err := os.Lstat(marker)
	if os.IsNotExist(err) {
		// Earlier candidates left an unmarked MkdirTemp directory if they
		// stopped between renames. The original basename is unknown.
		if suffix == "" || len(suffix) > 10 || strings.Trim(suffix, "0123456789") != "" {
			return false, nil
		}
		info, err = os.Lstat(dir)
		if os.IsNotExist(err) || err == nil && !info.IsDir() {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		info, err = os.Lstat(backup)
		if err == nil && info.Mode().IsRegular() {
			return true, fmt.Errorf("possible interrupted mirror replacement: original file retained at %s, inspect it before retrying", backup)
		}
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return false, nil
	}
	f, err := os.Open(marker)
	if err != nil {
		return false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return false, err
	}
	name, ok := strings.CutPrefix(string(data), mirrorRestoreMagic)
	if !ok || !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
		return false, nil
	}
	if _, err := os.Lstat(backup); os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return true, err
	}
	return true, fmt.Errorf("interrupted mirror replacement of %s: original file retained at %s, recover it before retrying", filepath.Join(filepath.Dir(dir), name), backup)
}

func checkMirrorEventName(root, key string, buckets set.StringSet, spellings mirrorNormNames) error {
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return fmt.Errorf("invalid local mirror path %q", key)
	}
	parent := root
	for i, name := range strings.Split(key, "/") {
		choice := spellings[norm.NFC.String(filepath.Clean(parent))][norm.NFC.String(name)]
		if choice.source != "" && name != choice.source {
			return fmt.Errorf("%+q conflicts with the initially mirrored source name %+q", name, choice.source)
		}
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
				if choice.source == name && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == choice.local }) {
					actual, err := os.Lstat(filepath.Join(parent, choice.local))
					if err == nil && os.SameFile(info, actual) {
						parent = child
						continue
					}
				}
				return fmt.Errorf("%s resolves to a differently spelled local entry", child)
			}
		}
		parent = child
	}
	return nil
}
