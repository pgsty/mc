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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/google/uuid"
)

// The identity belongs to the inventory entry and travels through the plan's
// gob stream. Size and modification time alone cannot identify a saved file.
type mirrorFileID struct {
	Device, Inode, InodeHigh uint64
	ChangeNS                 int64 // Check before claiming. The rename itself can change ctime.
}

func (c *ClientContent) checkLocal(parent *os.Root, name string, moved bool) error {
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if c.LocalID == nil || c.Type.Type() != info.Mode().Type() ||
		(!info.IsDir() && (!info.Mode().IsRegular() || c.Size != info.Size() || !c.Time.Equal(info.ModTime()))) {
		return fmt.Errorf("%s changed after it was listed", c.URL.Path)
	}
	id, err := currentMirrorID(parent, name, info)
	if err != nil {
		return err
	}
	if id.Device != c.LocalID.Device || id.Inode != c.LocalID.Inode || id.InodeHigh != c.LocalID.InodeHigh || !moved && c.LocalID.ChangeNS != 0 && c.LocalID.ChangeNS != id.ChangeNS {
		return fmt.Errorf("%s changed after it was listed", c.URL.Path)
	}
	return nil
}

// Pin the destination before listing. A missing root is created on demand
// beneath its nearest existing ancestor, including for copy-only mirrors.
func openMirrorAnchor(path string, inspect bool) (*os.Root, error) {
	for path = filepath.Clean(path); ; path = filepath.Dir(path) {
		r, err := os.OpenRoot(path)
		// Windows also denies a path below a delete-pending directory.
		// Start inspection from an accessible parent so the component's
		// NT status can distinguish removal from a real permission error.
		checkParent := os.IsNotExist(err) || inspect && runtime.GOOS == "windows" && os.IsPermission(err)
		if !checkParent || filepath.Dir(path) == path {
			return r, err
		}
	}
}

func verifyMirrorDir(r *os.Root) error {
	return verifyNamedMirrorDir(r, r.Name(), os.Lstat)
}

// Follow a configured destination-root symlink just as OpenRoot did, while
// requiring every subdirectory beneath the anchor to remain a real directory.
func verifyMirrorRoot(anchor, r *os.Root) error {
	if anchor != nil && filepath.Clean(r.Name()) == filepath.Clean(anchor.Name()) {
		// OpenRoot(".") may retain a trailing dot in the handle's name.
		return verifyNamedMirrorDir(r, anchor.Name(), os.Stat)
	}
	return verifyMirrorDir(r)
}

func verifyNamedMirrorDir(r *os.Root, name string, stat func(string) (os.FileInfo, error)) error {
	opened, err := r.Stat(".")
	if err != nil {
		return err
	}
	named, err := stat(name)
	if err != nil {
		return err
	}
	if !named.IsDir() || !os.SameFile(opened, named) {
		return fmt.Errorf("mirror directory %s changed", r.Name())
	}
	return nil
}

func mirrorOpenDir(anchor *os.Root, path string, create bool) (*os.Root, error) {
	if anchor == nil {
		var err error
		anchor, err = openMirrorAnchor(path, !create)
		if err != nil {
			return nil, err
		}
		defer anchor.Close()
	}
	rel, err := filepath.Rel(anchor.Name(), path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("invalid local mirror directory %q under %s", path, anchor.Name())
	}
	if err := verifyMirrorRoot(anchor, anchor); err != nil {
		return nil, err
	}
	r, err := anchor.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(rel, string(os.PathSeparator)) {
		if name == "." {
			continue
		}
		info, err := r.Lstat(name)
		if create && os.IsNotExist(err) {
			err = r.Mkdir(name, 0o777)
			if err == nil || os.IsExist(err) {
				info, err = r.Lstat(name)
			}
		} else if !create && isMirrorStageGone(r, name, err) {
			err = &os.PathError{Op: "statat", Path: filepath.Join(r.Name(), name), Err: os.ErrNotExist}
		}
		if err == nil && info.Mode().IsRegular() {
			err = &os.PathError{Op: "open", Path: filepath.Join(r.Name(), name), Err: syscall.ENOTDIR}
		} else if err == nil && !info.IsDir() {
			err = fmt.Errorf("%s is not a mirror directory", filepath.Join(r.Name(), name))
		}
		if err != nil {
			r.Close()
			return nil, err
		}
		next, err := r.OpenRoot(name)
		if !create && isMirrorStageGone(r, name, err) {
			err = &os.PathError{Op: "openat", Path: filepath.Join(r.Name(), name), Err: os.ErrNotExist}
		}
		r.Close()
		if err != nil {
			return nil, err
		}
		pinned, err := next.Stat(".")
		if err == nil && !os.SameFile(pinned, info) {
			err = fmt.Errorf("mirror directory %s changed", next.Name())
		}
		if err != nil {
			next.Close()
			return nil, err
		}
		r = next
	}
	return r, nil
}

type mirrorPublication struct {
	anchor *os.Root
	parent *os.Root
	name   string
	listed *ClientContent
}

func prepareMirrorPublication(anchor *os.Root, listed *ClientContent, snapshotExisting, overwrite bool) (*mirrorPublication, error) {
	path := filepath.Clean(listed.URL.Path)
	parent, err := mirrorOpenDir(anchor, filepath.Dir(path), true)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	if snapshotExisting && listed.LocalID == nil && !strings.HasSuffix(filepath.ToSlash(listed.URL.Path), "/") {
		info, err := parent.Lstat(name)
		if err == nil {
			if !overwrite {
				parent.Close()
				return nil, ObjectAlreadyExists{}
			}
			snapshot := *listed
			snapshot.LocalID, err = currentMirrorID(parent, name, info)
			snapshot.Type, snapshot.Time, snapshot.Size = info.Mode(), info.ModTime(), info.Size()
			listed = &snapshot
		}
		if err != nil && !os.IsNotExist(err) {
			parent.Close()
			return nil, err
		}
	}
	return &mirrorPublication{anchor, parent, name, listed}, nil
}

func (p *mirrorPublication) makeDir() error {
	if err := verifyMirrorRoot(p.anchor, p.parent); err != nil {
		return err
	}
	err := p.parent.Mkdir(p.name, 0o777)
	if os.IsExist(err) {
		info, e := p.parent.Lstat(p.name)
		if e != nil {
			return e
		}
		if info.IsDir() {
			return nil
		}
	}
	return err
}

func (p *mirrorPublication) publish(stage *mirrorStage) error {
	if err := verifyMirrorRoot(p.anchor, p.parent); err != nil {
		return err
	}
	if p.listed.LocalID == nil {
		return stage.publishFile("new", p.parent, p.name)
	}
	if !p.listed.Type.IsRegular() {
		return fmt.Errorf("cannot overwrite %s as a regular file", p.listed.URL.Path)
	}
	// Establish that this volume can publish exclusively before moving
	// the original. Both private names are recognized by stage recovery.
	if err := stage.publishFile("new", stage.dir, "ready"); err != nil {
		return err
	}
	return stage.replace(p.listed, func() error { return stage.publishFile("ready", p.parent, p.name) })
}

func (s *mirrorStage) publishFile(from string, dst *os.Root, name string) error {
	linkErr := linkMirrorDownload(s, from, dst, name)
	if linkErr == nil || errors.Is(linkErr, os.ErrExist) {
		return linkErr
	}
	err := mirrorRenameExclusive(s.dir, from, dst, name)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	if mirrorPublishExclusiveUnsupported(linkErr, err) {
		if _, statErr := dst.Lstat(name); statErr == nil {
			return os.ErrExist
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
		replaceErr := mirrorRenameReplace(s.dir, from, dst, name)
		if replaceErr == nil {
			return nil
		}
		err = errors.Join(err, replaceErr)
	}
	return fmt.Errorf("cannot publish %s exclusively using a hard link or a no-replace rename: %w", filepath.Join(s.parent.Name(), s.target), errors.Join(linkErr, err))
}

const (
	mirrorStagePrefix    = ".mcli-replace-"
	mirrorRestoreMagic   = "mcli mirror replacement v1\n"
	mirrorStageMagic     = "mcli mirror replacement v2\n"
	mirrorLocklessMagic  = "mcli mirror replacement v2-nolock\n"
	mirrorStageLockByte  = 4096 // Windows locks this offset; keep signature reads strictly below it
	mirrorStageMaxMarker = mirrorStageLockByte - 1
)

func mirrorStageHostToken() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "localhost"
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == 0 {
			return '_'
		}
		return r
	}, host)
}

// The marker is locked before writing its signature and throughout staging,
// moving the original, publication and cleanup. Its signature names this
// specific private directory so copying a marker to another name is harmless.
type mirrorStage struct {
	parent, dir  *os.Root
	name, target string
	lock         *os.File
}

func isMirrorStageUUID(name string) bool {
	id, ok := strings.CutPrefix(name, mirrorStagePrefix)
	u, err := uuid.Parse(id)
	return ok && err == nil && u.Version() == 4 && u.Variant() == uuid.RFC4122 && u.String() == id
}

func ignoreMissingMirrorDir(err error) error {
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func newMirrorStage(parent *os.Root, target string) (*mirrorStage, error) {
	name := mirrorStagePrefix + uuid.NewString()
	if err := parent.Mkdir(name, 0o700); err != nil {
		return nil, err
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, errors.Join(err, removeCleanedMirrorStage(parent, name))
	}
	s := &mirrorStage{parent: parent, dir: dir, name: name, target: target}
	s.lock, err = dir.OpenFile("restore-target", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.Join(err, dir.Close(), removeCleanedMirrorStage(parent, name))
	}
	marker := mirrorStageMagic + name + "\n" + target
	locked, err := tryMirrorLock(s.lock)
	if mirrorLockUnsupported(err) {
		// Record host and PID so same-host retries can reclaim an interrupted
		// lockless stage that never claimed an original file.
		marker, err = fmt.Sprintf("%s%s\n%s\n%d\n%s", mirrorLocklessMagic, name, mirrorStageHostToken(), os.Getpid(), target), nil
	} else if err == nil && !locked {
		err = fmt.Errorf("cannot lock new mirror stage %s", dir.Name())
	}
	if err == nil {
		_, err = s.lock.WriteString(marker)
	}
	if err == nil {
		err = verifyNamedMirrorDir(dir, name, parent.Lstat)
	}
	if err != nil {
		// Ownership was never published. Only remove the marker we created
		// and an empty directory, even if initialization raced another process.
		rmErr := ignoreMissingMirrorDir(dir.Remove("restore-target"))
		return nil, errors.Join(err, s.lock.Close(), rmErr, dir.Close(), removeCleanedMirrorStage(parent, name))
	}
	return s, nil
}

func (s *mirrorStage) recoveryError() error {
	return fmt.Errorf("interrupted mirror replacement of %s: original file retained at %s, recover it before retrying", filepath.Join(s.parent.Name(), s.target), filepath.Join(s.dir.Name(), "original"))
}

// Never recursively remove the stage: an original of any type must survive.
// Only the copier's private incoming tree can be discarded recursively.
func (s *mirrorStage) close() error {
	cleanErr := s.cleanContents()
	lockErr := s.lock.Close()
	dirErr := s.dir.Close()
	if cleanErr == nil {
		// Release the unlinked marker and directory handles before rmdir.
		// Some Windows filesystems defer deletion until the last close.
		cleanErr = removeCleanedMirrorStage(s.parent, s.name)
	}
	return errors.Join(cleanErr, lockErr, dirErr)
}

func (s *mirrorStage) childGone(name string, err error) bool {
	return isMirrorStageGone(s.dir, name, err) || isMirrorStageGone(s.parent, s.name, err)
}

func (s *mirrorStage) cleanContents() error {
	// The parent may have moved during GET. Clean the stage through the
	// pinned handles if its name in that parent still identifies our directory.
	if err := verifyNamedMirrorDir(s.dir, s.name, s.parent.Lstat); err != nil {
		return err
	}
	if _, err := s.dir.Lstat("original"); !os.IsNotExist(err) {
		if err == nil {
			return s.recoveryError()
		}
		return err
	}
	entries, err := fs.ReadDir(s.dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch strings.TrimPrefix(e.Name(), "._") {
		case "new", "ready", "restore-target":
		default:
			return fmt.Errorf("unrecognized file in mirror stage %s, inspect it before retrying", filepath.Join(s.dir.Name(), e.Name()))
		}
	}
	for _, e := range entries {
		if e.Name() != "restore-target" {
			if err := s.dir.RemoveAll(e.Name()); err != nil {
				return err
			}
		}
	}
	if err := s.dir.Remove("restore-target"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Claim the entry in a private, marked directory, then inspect what actually
// moved. A save between the check and rename is returned exclusively or kept
// at the reported recovery path. No unlink is issued against the public name.
func (s *mirrorStage) replace(listed *ClientContent, publish func() error) error {
	if err := verifyMirrorDir(s.dir); err != nil {
		return err
	}
	if err := listed.checkLocal(s.parent, s.target, false); err != nil {
		return err
	}
	if err := claimMirrorOriginal(s); err != nil {
		return err
	}
	err := listed.checkLocal(s.dir, "original", true)
	if err == nil && publish != nil {
		err = publish()
		if err == nil {
			// An editor can still hold the old inode open while the new
			// name is published. Keep an observed later edit for recovery.
			if changed := listed.checkLocal(s.dir, "original", true); changed != nil {
				return errors.Join(changed, s.recoveryError())
			}
		}
	}
	if err == nil {
		return s.dir.Remove("original")
	}
	// Link can restore a regular file without replacing a concurrent save.
	// Leave directories and other unexpected types for explicit recovery.
	info, statErr := s.dir.Lstat("original")
	if statErr == nil && info.Mode().IsRegular() {
		restore := s.publishFile("original", s.parent, s.target)
		if restore == nil {
			if _, stillStaged := s.dir.Lstat("original"); stillStaged == nil {
				linked, checkErr := s.parent.Lstat(s.target)
				if checkErr != nil || !os.SameFile(info, linked) {
					return errors.Join(err, checkErr, s.recoveryError())
				}
				if rmErr := s.dir.Remove("original"); rmErr != nil && !os.IsNotExist(rmErr) {
					return errors.Join(err, rmErr, s.recoveryError())
				}
			}
			return err
		}
		if errors.Is(restore, os.ErrExist) {
			return errors.Join(err, s.recoveryError())
		}
		err = errors.Join(err, restore)
	}
	return errors.Join(err, statErr, s.recoveryError())
}

// Only a missing component beneath the watched source confirms absence. Any
// existing leaf (including a directory marker or dangling link) keeps the backup.
func mirrorLocalSourceGone(root *os.Root, key string) (bool, error) {
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return false, fmt.Errorf("invalid local mirror source key %q", key)
	}
	var path string
	for part := range strings.SplitSeq(key, "/") {
		path = filepath.Join(path, part)
		info, err := root.Lstat(path)
		if os.IsNotExist(err) {
			// The watch may still reference a renamed or unmounted directory.
			// Follow a configured source-root symlink just as OpenRoot did.
			err = verifyNamedMirrorDir(root, root.Name(), os.Stat)
			return err == nil, err
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() && filepath.ToSlash(path) != key {
			return false, fmt.Errorf("%s is not a mirror source directory", filepath.Join(root.Name(), path))
		}
	}
	return false, nil
}

// Keep the parent open through the source check and removal. A watch event
// has no inventory entry, so snapshot the local identity before that check.
func openMirrorRemoval(anchor *os.Root, root, key string, listed *ClientContent, snapshot bool) (*os.Root, error) {
	marker := strings.HasSuffix(key, "/")
	key = strings.TrimSuffix(key, "/")
	if !validMirrorLocalKey(key) {
		return nil, fmt.Errorf("invalid local mirror removal %q", key)
	}
	path := filepath.Join(root, filepath.FromSlash(key))
	parent, err := mirrorOpenDir(anchor, filepath.Dir(path), false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !snapshot {
		return parent, err
	}
	name := filepath.Base(path)
	info, err := parent.Lstat(name)
	if isMirrorStageGone(parent, name, err) {
		parent.Close()
		return nil, nil
	}
	if err == nil && !info.IsDir() && (marker || !info.Mode().IsRegular()) {
		err = fmt.Errorf("local entry %s does not match the mirror deletion", path)
	}
	if err == nil {
		listed.LocalID, err = currentMirrorID(parent, name, info)
		listed.Type, listed.Size, listed.Time = info.Mode(), info.Size(), info.ModTime()
	}
	if err != nil {
		parent.Close()
		return nil, err
	}
	return parent, nil
}

func removeMirrorLocal(anchor, parent *os.Root, listed *ClientContent) (bool, error) {
	if err := verifyMirrorRoot(anchor, parent); err != nil {
		return false, err
	}
	name := filepath.Base(listed.URL.Path)
	if err := listed.checkLocal(parent, name, false); err != nil {
		if isMirrorStageGone(parent, name, err) {
			return false, nil
		}
		return false, err
	}
	if listed.Type.IsDir() {
		// A directory-only unlink cannot remove a concurrent regular file.
		err := removeMirrorDirectory(parent, name)
		if isSysErrNotEmpty(err) || isMirrorStageGone(parent, name, err) {
			return false, nil
		}
		return err == nil, err
	}
	stage, err := newMirrorStage(parent, name)
	if err != nil {
		return false, err
	}
	err = errors.Join(stage.replace(listed, nil), stage.close())
	return err == nil, err
}

type mirrorDirReplacement struct {
	anchor      *os.Root
	target      *ClientContent
	stage       *mirrorStage
	remaining   int // planned copy records, owned by the scheduler
	failed      atomic.Bool
	hasChildren bool
}

func (r *mirrorDirReplacement) destination(suffix string) (string, error) {
	if r.stage == nil {
		parent, err := mirrorOpenDir(r.anchor, filepath.Dir(r.target.URL.Path), false)
		if err != nil {
			return "", err
		}
		name := filepath.Base(r.target.URL.Path)
		if err := r.target.checkLocal(parent, name, false); err != nil {
			parent.Close()
			return "", err
		}
		r.stage, err = newMirrorStage(parent, name)
		if err != nil {
			parent.Close()
			return "", err
		}
		if err := r.stage.dir.Mkdir("new", 0o777); err != nil {
			return "", err
		}
	}
	if strings.Trim(suffix, "/") != "" {
		r.hasChildren = true
	}
	name := filepath.Join(r.stage.dir.Name(), "new", filepath.FromSlash(suffix))
	if strings.HasSuffix(suffix, "/") {
		name += string(os.PathSeparator)
	}
	return name, nil
}

func (r *mirrorDirReplacement) finish(commit bool) error {
	s := r.stage
	if s == nil {
		return nil
	}
	defer s.parent.Close()
	var err error
	if commit && !r.failed.Load() {
		publish := func() error { return s.parent.Mkdir(s.target, 0o777) }
		if r.hasChildren {
			// FreeBSD's Go/x/sys renameat has no no-replace flag. An empty
			// marker needs only Mkdir, but a populated tree must be published
			// as a unit. Verify the filesystem supports that operation before
			// moving the listed file out of its public name.
			if err = mirrorRenameExclusive(s.dir, "new", s.dir, "ready"); err != nil {
				return errors.Join(fmt.Errorf("cannot publish staged directory %s exclusively: %w", r.target.URL.Path, err), s.close())
			}
			publish = func() error { return mirrorRenameExclusive(s.dir, "ready", s.parent, s.target) }
		}
		err = s.replace(r.target, publish)
	}
	return errors.Join(err, s.close())
}

type mirrorStageState int

const (
	notMirrorStage      mirrorStageState = iota
	emptyMirrorStage                     // an ordinary empty directory can still receive source children
	unsignedMirrorStage                  // sole empty marker, before the signature is written
	activeMirrorStage
	cleanedMirrorStage
)

// Sample one name other than the marker, before checking the marker. A writer
// signs before creating any children and unlinks the marker last. A sibling
// that survives an absent or empty marker therefore belongs to an ordinary
// directory. Two names suffice even when the first is the marker itself.
func mirrorStageSibling(dir *os.Root) (string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	names, err := f.Readdirnames(2)
	if err != nil && err != io.EOF {
		return "", err
	}
	for _, name := range names {
		if name != "restore-target" {
			return name, nil
		}
	}
	return "", nil
}

// Inspect only destination stages. A lockless v1 stage has no ownership
// protocol, so even a stage without an original cannot be reclaimed safely.
func inspectMirrorStage(anchor *os.Root, path string, clean bool) (mirrorStageState, error) {
	name := filepath.Base(path)
	if !strings.HasPrefix(name, mirrorStagePrefix) {
		return notMirrorStage, nil
	}
	parent, err := mirrorOpenDir(anchor, filepath.Dir(path), false)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return cleanedMirrorStage, nil
	}
	if err != nil {
		// OpenRoot can return its own "not a directory" error for a
		// regular file. There is no stage below a file scheduled to
		// become a directory. Keep other traversal errors visible.
		if _, lookupErr := os.Lstat(path); errors.Is(lookupErr, syscall.ENOTDIR) {
			return cleanedMirrorStage, nil
		}
		return notMirrorStage, err
	}
	defer parent.Close()
	generated := isMirrorStageUUID(name)
	info, err := parent.Lstat(name)
	if isMirrorStageGone(parent, name, err) {
		return cleanedMirrorStage, nil
	}
	if os.IsPermission(err) && generated && isMirrorStageDir(parent, name) {
		return activeMirrorStage, nil
	}
	if err == nil && !info.IsDir() {
		return notMirrorStage, nil
	}
	if err != nil {
		return notMirrorStage, err
	}
	dir, err := parent.OpenRoot(name)
	if isMirrorStageGone(parent, name, err) {
		return cleanedMirrorStage, nil
	}
	if os.IsPermission(err) && generated {
		return activeMirrorStage, nil
	}
	if err != nil {
		return notMirrorStage, err
	}
	s := mirrorStage{parent: parent, dir: dir, name: name}
	defer func() {
		if s.dir != nil {
			s.dir.Close()
		}
		if s.lock != nil {
			s.lock.Close()
		}
	}()
	var sibling string
	if generated {
		sibling, err = mirrorStageSibling(dir)
		if s.childGone(".", err) {
			return cleanedMirrorStage, nil
		}
		if os.IsPermission(err) {
			return activeMirrorStage, nil
		}
		if err != nil {
			return notMirrorStage, err
		}
	}
	marker, err := dir.Lstat("restore-target")
	if s.childGone("restore-target", err) || generated && err == nil && marker.Mode().IsRegular() && marker.Size() == 0 {
		if !generated {
			return notMirrorStage, nil
		}
		if isMirrorStageGone(parent, name, err) {
			return cleanedMirrorStage, nil
		}
		if sibling != "" {
			if _, e := dir.Lstat(sibling); !s.childGone(sibling, e) {
				if os.IsPermission(e) {
					return notMirrorStage, nil
				}
				return notMirrorStage, e
			}
		}
		if err == nil {
			return unsignedMirrorStage, nil
		}
		return emptyMirrorStage, nil // between mkdir and marker creation, or between unlink and rmdir
	}
	if err != nil {
		return notMirrorStage, err
	}
	if !marker.Mode().IsRegular() || marker.Size() > mirrorStageMaxMarker {
		return notMirrorStage, nil
	}
	f, err := dir.Open("restore-target")
	if s.childGone("restore-target", err) {
		return cleanedMirrorStage, nil
	}
	if err != nil {
		return notMirrorStage, err
	}
	s.lock = f
	data, err := io.ReadAll(io.LimitReader(f, mirrorStageLockByte))
	if err != nil || len(data) > mirrorStageMaxMarker {
		return notMirrorStage, err
	}
	target, owned := strings.CutPrefix(string(data), mirrorStageMagic+name+"\n")
	locklessReclaimable := false
	if !owned {
		if rest, ok := strings.CutPrefix(string(data), mirrorLocklessMagic+name+"\n"); ok {
			parts := strings.SplitN(rest, "\n", 3)
			if len(parts) != 3 {
				return notMirrorStage, nil
			}
			pid, pidErr := strconv.Atoi(parts[1])
			if pidErr != nil || pid <= 0 {
				return notMirrorStage, nil
			}
			target = parts[2]
			if parts[0] == mirrorStageHostToken() {
				if mirrorProcessAlive(pid) {
					return activeMirrorStage, nil
				}
				locklessReclaimable = true
			}
		} else if rest, legacy := strings.CutPrefix(string(data), mirrorRestoreMagic); legacy {
			target = rest
		} else {
			return notMirrorStage, nil
		}
	}
	if !filepath.IsLocal(target) || filepath.Base(target) != target || target == "." {
		return notMirrorStage, nil
	}
	s.target = target
	if owned {
		// An exclusive flock on NFS requires a writable descriptor.
		// Inspect ordinary user markers read-only until ownership is known.
		lock, err := dir.OpenFile("restore-target", os.O_RDWR, 0)
		if s.childGone("restore-target", err) {
			return cleanedMirrorStage, nil
		}
		if err != nil {
			return activeMirrorStage, err
		}
		info, err := lock.Stat()
		if err != nil || !os.SameFile(marker, info) {
			lock.Close()
			return activeMirrorStage, err
		}
		f.Close()
		f, s.lock = lock, lock
		locked, err := tryMirrorLock(f)
		if err != nil || !locked {
			return activeMirrorStage, err
		}
	}
	// An inspector may have opened a marker just before its owner removed
	// it. Only the lock on the currently named marker establishes ownership.
	opened, err := f.Stat()
	if err != nil {
		return activeMirrorStage, err
	}
	current, err := dir.Lstat("restore-target")
	if s.childGone("restore-target", err) && owned {
		return cleanedMirrorStage, nil
	}
	if err != nil || !os.SameFile(opened, current) {
		return activeMirrorStage, fmt.Errorf("mirror stage marker changed at %s", path)
	}
	if _, err := dir.Lstat("original"); !os.IsNotExist(err) {
		if err != nil {
			return activeMirrorStage, err
		}
		return activeMirrorStage, s.recoveryError()
	}
	if !owned && !locklessReclaimable {
		return activeMirrorStage, fmt.Errorf("cannot establish ownership of mirror stage %s, inspect it before retrying", path)
	}
	if clean {
		err := s.close()
		s.lock, s.dir = nil, nil
		return cleanedMirrorStage, err
	}
	return activeMirrorStage, nil
}

func (s *mirrorScan) hidesTarget(root ClientURL, key string, listedRemoval *ClientContent) (bool, error) {
	if hidden, err := s.hides(root, key); hidden || err != nil {
		return hidden, err
	}
	if root.Type == fileSystem && strings.Contains(key, mirrorStagePrefix) {
		path := root.Path
		for component := range strings.SplitSeq(filepath.ToSlash(key), "/") {
			path = filepath.Join(path, component)
			if strings.HasPrefix(component, mirrorStagePrefix) {
				state, err := inspectMirrorStage(nil, path, false)
				// A previously listed user file can become the sole empty
				// marker as --remove prunes its siblings. Its identity is
				// checked again before removal. New copies and watch events
				// have no such evidence and must leave this marker alone.
				listed := listedRemoval != nil && listedRemoval.LocalID != nil
				hidden := state == activeMirrorStage || state == unsignedMirrorStage && !listed
				if hidden || err != nil {
					return hidden, err
				}
			}
		}
	}
	return false, nil
}

// Open a handle relative to the pinned root for directory-only operations
// missing from os.Root. Keep the descriptor live for the whole syscall.
func withMirrorDirFD(r *os.Root, op func(uintptr) error) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return op(d.Fd())
}
