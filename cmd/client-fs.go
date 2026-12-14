// Copyright (c) 2015-2022 MinIO, Inc.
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
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/pkg/xattr"
	"github.com/rjeczalik/notify"
	"golang.org/x/text/unicode/norm"

	xfilepath "github.com/minio/filepath"
	"github.com/minio/mc/pkg/disk"
	"github.com/minio/mc/pkg/hookreader"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/cors"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
	"github.com/minio/minio-go/v7/pkg/notification"
	"github.com/minio/minio-go/v7/pkg/replication"
	"github.com/minio/minio-go/v7/pkg/set"
	"github.com/pgsty/silo-pkg/v3/console"
)

// filesystem client
type fsClient struct {
	PathURL *ClientURL
}

const (
	partSuffix       = ".part.minio"
	slashSeperator   = "/"
	metadataKey      = "X-Amz-Meta-Mc-Attrs"
	metadataKeyS3Cmd = "X-Amz-Meta-S3cmd-Attrs"
	lostFoundDir     = "lost+found"
)

// GOOS specific ignore list.
var ignoreFiles = map[string][]string{
	"darwin":  {"*.DS_Store"},
	"default": {lostFoundDir},
}

// fsNew - instantiate a new fs
func fsNew(path string) (Client, *probe.Error) {
	if strings.TrimSpace(path) == "" {
		return nil, probe.NewError(EmptyPath{})
	}
	absPath, e := filepath.Abs(path)
	if e != nil {
		return nil, probe.NewError(e)
	}
	// filepath.Abs removes the trailing slash in a path
	// but we still need it because fsClient.List() does not
	// traverse a directory without a trailing slash in the name
	if os.IsPathSeparator(path[len(path)-1]) && !os.IsPathSeparator(absPath[len(absPath)-1]) {
		absPath += string(filepath.Separator)
	}
	return &fsClient{
		PathURL: newClientURL(normalizePath(absPath)),
	}, nil
}

//lint:ignore U1000 Used on some platforms.
func isNotSupported(e error) bool {
	if e == nil {
		return false
	}
	errno := e.(*xattr.Error)
	if errno == nil {
		return false
	}

	// check if filesystem supports extended attributes
	return errno.Err == syscall.ENOTSUP || errno.Err == syscall.EOPNOTSUPP
}

// isIgnoredFile returns true if 'filename' is on the exclude list.
func isIgnoredFile(filename string) bool {
	return matchesIgnoredName(filepath.Base(filename), false)
}

func matchesIgnoredName(name string, fold bool) bool {
	if fold {
		name = strings.ToLower(name)
	}
	for _, platform := range []string{runtime.GOOS, "default"} {
		for _, pattern := range ignoreFiles[platform] {
			if fold {
				pattern = strings.ToLower(pattern)
			}
			if matched, _ := filepath.Match(pattern, name); matched {
				return true
			}
		}
	}
	return false
}

// Remember what this scan could not list. A later permission change must
// not turn an omitted subtree into a target-only deletion in the same pass.
type mirrorScan struct {
	mu                sync.RWMutex
	entries           map[string][]mirrorScanEntry
	incompleteParents map[string][]string
	errs              []*probe.Error
}

type mirrorScanEntry struct {
	path string
	info os.FileInfo
}

func (s *mirrorScan) record(name string, info os.FileInfo) {
	if s == nil {
		return
	}
	key := mirrorFoldName(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string][]mirrorScanEntry)
	}
	s.entries[key] = append(s.entries[key], mirrorScanEntry{name, info})
	if s.incompleteParents == nil {
		s.incompleteParents = make(map[string][]string)
	}
	// A directory marker may predate an omitted descendant. Do not delete
	// that marker solely because no visible file was emitted for its parent.
	for parent := filepath.Dir(name); ; parent = filepath.Dir(parent) {
		k := mirrorFoldName(parent)
		if slices.Contains(s.incompleteParents[k], parent) {
			break
		}
		s.incompleteParents[k] = append(s.incompleteParents[k], parent)
	}
}

func (s *mirrorScan) incompleteParent(name string) (bool, error) {
	s.mu.RLock()
	var parents []string
	if len(s.incompleteParents) > 0 {
		parents = s.incompleteParents[mirrorFoldName(name)]
	}
	s.mu.RUnlock()
	if len(parents) == 0 {
		return false, nil
	}
	if slices.Contains(parents, name) {
		return true, nil
	}
	// An alternate spelling protects only the same physical directory.
	info, err := os.Lstat(name)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, parent := range parents {
		other, err := os.Lstat(parent)
		if err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTDIR) {
			return false, err
		}
		if err == nil && os.SameFile(info, other) {
			return true, nil
		}
	}
	return false, nil
}

// Consult only local entries whose names the filesystem walker could omit.
// Watch events use fresh observations; an initial scan shares its observations
// with the listing goroutines.
func (s *mirrorScan) hides(root ClientURL, suffix string) (bool, error) {
	if root.Type != fileSystem || suffix == "" {
		return false, nil
	}
	if !validMirrorLocalKey(strings.TrimSuffix(filepath.ToSlash(suffix), "/")) {
		return false, fmt.Errorf("invalid local mirror path %q", suffix)
	}
	if s != nil {
		if incomplete, err := s.incompleteParent(filepath.Join(root.Path, suffix)); incomplete || err != nil {
			return incomplete, err
		}
	}
	parts := strings.Split(filepath.ToSlash(suffix), "/")
	name := filepath.Clean(root.Path)
	for _, component := range parts {
		name = filepath.Join(name, component)
		hidden, err := s.hiddenEntry(name, matchesIgnoredName(component, true))
		if hidden || err != nil {
			return hidden, err
		}
	}
	return false, nil
}

func (s *mirrorScan) hiddenEntry(name string, ignoredName bool) (bool, error) {
	var known []mirrorScanEntry
	if s != nil {
		s.mu.RLock()
		if len(s.entries) != 0 {
			known = s.entries[mirrorFoldName(name)]
		}
		s.mu.RUnlock()
	}
	if len(known) == 0 && !ignoredName {
		return false, nil
	}
	for _, entry := range known {
		if entry.path == name {
			return true, nil
		}
	}
	info, err := os.Lstat(name)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range known {
		if entry.info == nil || !os.SameFile(info, entry.info) {
			continue
		}
		if info.IsDir() {
			return true, nil
		}
		one, err := os.Stat(filepath.Dir(entry.path))
		if err != nil {
			return false, err
		}
		two, err := os.Stat(filepath.Dir(name))
		if err != nil {
			return false, err
		}
		if os.SameFile(one, two) {
			if filepath.Base(name) == filepath.Base(entry.path) {
				return true, nil
			}
			same, err := mirrorNamesAlias(filepath.Dir(name), filepath.Base(name), filepath.Base(entry.path), true)
			if same || err != nil {
				return same, err
			}
		}
	}
	if !ignoredName {
		return false, nil
	}
	if info.IsDir() {
		if !strings.EqualFold(info.Name(), lostFoundDir) {
			return false, nil
		}
		// Opening dir/. requires both enumeration and search permission.
		// Read one name to also check filesystems that return EACCES on readdir.
		dir, err := os.Open(name + string(filepath.Separator) + ".")
		if err == nil {
			_, err = dir.Readdirnames(1)
			dir.Close()
		}
		if err == nil || err == io.EOF {
			return false, nil
		}
		if !os.IsPermission(err) {
			return false, err
		}
	}
	// Lstat can echo the requested spelling on a case-insensitive volume.
	// Prefer an exact entry even when two names are hard links to one file.
	entries, err := os.ReadDir(filepath.Dir(name))
	if err != nil {
		return false, err
	}
	var alias bool
	for _, entry := range entries {
		if entry.Name() == info.Name() {
			return isIgnoredFile(entry.Name()), nil
		}
		if strings.EqualFold(entry.Name(), info.Name()) && isIgnoredFile(entry.Name()) {
			actual, err := entry.Info()
			if err != nil {
				return false, err
			}
			alias = alias || os.SameFile(info, actual)
		}
	}
	return alias, nil
}

// URL get url.
func (f *fsClient) GetURL() ClientURL {
	return *f.PathURL
}

// Select replies a stream of query results.
func (f *fsClient) Select(_ context.Context, _ string, _ encrypt.ServerSide, _ SelectObjectOpts) (io.ReadCloser, *probe.Error) {
	return nil, probe.NewError(APINotImplemented{
		API:     "Select",
		APIType: "filesystem",
	})
}

// Watches for all fs events on an input path.
func (f *fsClient) Watch(ctx context.Context, options WatchOptions) (*WatchObject, *probe.Error) {
	eventChan := make(chan []EventInfo)
	errorChan := make(chan *probe.Error)
	doneChan := make(chan struct{})
	// Make the channel buffered to ensure no event is dropped. Notify will drop
	// an event if the receiver is not able to keep up the sending pace.
	in, out := PipeChan(1000)

	var fsEvents []notify.Event
	for _, event := range options.Events {
		switch event {
		case "put":
			fsEvents = append(fsEvents, EventTypePut...)
		case "delete":
			fsEvents = append(fsEvents, EventTypeDelete...)
		case "get":
			fsEvents = append(fsEvents, EventTypeGet...)
		default:
			// Event type not supported by FS client, such as
			// bucket creation or deletion, ignore it.
		}
	}

	// Set up a watchpoint listening for events within a directory tree rooted
	// at current working directory. Dispatch remove events to c.
	recursivePath := f.PathURL.Path
	if options.Recursive {
		recursivePath = f.PathURL.Path + "..."
	}
	if e := notify.Watch(recursivePath, in, fsEvents...); e != nil {
		close(in)
		return nil, probe.NewError(e)
	}

	go func() {
		select {
		case <-doneChan:
		case <-ctx.Done():
		}
		notify.Stop(in)
		close(in)
	}()

	const timeFormatFS = "2006-01-02T15:04:05.000Z"
	go func() {
		defer close(eventChan)
		defer close(errorChan)
		defer func() {
			// Let PipeChan finish forwarding buffered events after a stop.
			for range out {
			}
		}()
		for event := range out {
			if isIgnoredFile(event.Path()) {
				continue
			}
			update := EventInfo{Path: event.Path(), Time: UTCNow().Format(timeFormatFS)}
			switch {
			case IsPutEvent(event.Event()):
				info, err := os.Stat(event.Path())
				if err != nil {
					if !os.IsNotExist(err) && !sendWatchUpdate(ctx, doneChan, errorChan, probe.NewError(err)) {
						return
					}
					continue
				}
				if info.IsDir() {
					continue
				}
				update.Type, update.Size = notification.ObjectCreatedPut, info.Size()
			case IsDeleteEvent(event.Event()):
				update.Type = notification.ObjectRemovedDelete
			case IsGetEvent(event.Event()):
				update.Type = notification.ObjectAccessedGet
			default:
				continue
			}
			if !sendWatchUpdate(ctx, doneChan, eventChan, []EventInfo{update}) {
				return
			}
		}
	}()

	return &WatchObject{
		EventInfoChan: eventChan,
		ErrorChan:     errorChan,
		DoneChan:      doneChan,
	}, nil
}

func preserveAttributes(fd *os.File, attr map[string]string) *probe.Error {
	if val, ok := attr["mode"]; ok {
		mode, e := strconv.ParseUint(val, 0, 32)
		if e == nil {
			// Attempt to change the file mode.
			if e = fd.Chmod(os.FileMode(mode)); e != nil {
				return probe.NewError(e)
			}
		}
	}

	var uid, gid int
	var e error
	if val, ok := attr["uid"]; ok {
		uid, e = strconv.Atoi(val)
		if e != nil {
			uid = -1
		}
	}

	if val, ok := attr["gid"]; ok {
		gid, e = strconv.Atoi(val)
		if e != nil {
			gid = -1
		}
	}

	// Attempt to change the owner.
	if e = fd.Chown(uid, gid); e != nil {
		return probe.NewError(e)
	}

	return nil
}

/// Object operations.

func (f *fsClient) put(_ context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (written int64, resultErr *probe.Error) {
	// ContentType is not handled on purpose.
	// For filesystem this is a redundant information.

	// Extract dir name.
	objectDir, objectName := filepath.Split(f.PathURL.Path)

	local := opts.mirrorLocal
	if local != nil {
		if objectName == "" {
			if size != 0 {
				return 0, probe.NewError(fmt.Errorf("directory object %s has size %d", f.PathURL.Path, size))
			}
			// The GET may see a newer version than the inventory.
			if n, err := io.CopyN(io.Discard, reader, 1); n != 0 || err != io.EOF {
				return 0, probe.NewError(fmt.Errorf("cannot confirm empty directory object %s: read %d bytes (%v)", f.PathURL.Path, n, err))
			}
			return 0, probe.NewError(local.makeDir())
		}
	} else if objectDir != "" {
		if err := os.MkdirAll(objectDir, 0o777); err != nil {
			return 0, f.toClientError(err, f.PathURL.Path)
		}
		if objectName == "" {
			return 0, nil
		}
	}
	if err := checkPathLength(f.PathURL.Path); err != nil {
		return 0, err
	}

	var part string
	var stage *mirrorStage
	open, chtimes := os.OpenFile, os.Chtimes
	if local != nil {
		// Hold the ownership lock from before the first byte until the
		// completed file is published. A later mirror can reclaim this stage.
		var err error
		stage, err = newMirrorStage(local.parent, local.name)
		if err != nil {
			return 0, probe.NewError(err)
		}
		defer func() {
			if err := stage.close(); err != nil {
				resultErr = probe.NewError(errors.Join(resultErr.ToGoError(), err))
			}
		}()
		part, open, chtimes = "new", stage.dir.OpenFile, stage.dir.Chtimes
	} else {
		part = filepath.Join(objectDir, uuid.NewString())
	}
	tmpFile, e := open(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if e != nil {
		return 0, f.toClientError(e, f.PathURL.Path)
	}
	if stage == nil {
		defer os.Remove(part)
	}
	attr := make(map[string]string)
	if _, ok := opts.metadata[metadataKey]; ok && opts.isPreserve {
		attr, e = parseAttribute(opts.metadata)
		if e != nil {
			tmpFile.Close()
			return 0, probe.NewError(e)
		}
		err := preserveAttributes(tmpFile, attr)
		if err != nil {
			console.Println(console.Colorize("Error", fmt.Sprintf("unable to preserve attributes, continuing to copy the content %s\n", err.ToGoError())))
		}
	}

	totalWritten, e := io.Copy(tmpFile, hookreader.NewHook(reader, progress))
	if e != nil {
		tmpFile.Close()
		return 0, probe.NewError(e)
	}

	// Close the input reader as well, if possible.
	closer, ok := reader.(io.Closer)
	if ok {
		if e = closer.Close(); e != nil {
			tmpFile.Close()
			return totalWritten, probe.NewError(e)
		}
	}

	// Close the file before renaming, we need to do this
	// specifically for windows users - windows explicitly
	// disallows renames on Open() fd's by default.
	if e = tmpFile.Close(); e != nil {
		return totalWritten, probe.NewError(e)
	}

	// Following verification is needed only for input size greater than '0'.
	if size > 0 {
		// Unexpected EOF reached (less data was written than expected).
		if totalWritten < size {
			return totalWritten, probe.NewError(UnexpectedEOF{
				TotalSize:    size,
				TotalWritten: totalWritten,
			})
		}
		// Unexpected ExcessRead (more data was written than expected).
		if totalWritten > size {
			return totalWritten, probe.NewError(UnexpectedExcessRead{
				TotalSize:    size,
				TotalWritten: totalWritten,
			})
		}
	}

	if len(attr) != 0 && opts.isPreserve {
		atime, mtime, err := parseAtimeMtime(attr)
		if err != nil {
			return totalWritten, err.Trace()
		}
		if !atime.IsZero() && !mtime.IsZero() {
			if e := chtimes(part, atime, mtime); e != nil {
				return totalWritten, probe.NewError(e)
			}
		}
	}

	if local != nil {
		e = local.publish(stage)
	} else {
		if err := os.Rename(part, f.PathURL.Path); err != nil {
			return totalWritten, f.toClientError(err, f.PathURL.Path).Trace(part, f.PathURL.Path)
		}
	}
	if e != nil {
		return totalWritten, probe.NewError(e)
	}
	return totalWritten, nil
}

// Put - create a new file with metadata.
func (f *fsClient) Put(ctx context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (int64, *probe.Error) {
	return f.put(ctx, reader, size, progress, opts)
}

// checkPathLength - returns error if given path name length more than 255
func checkPathLength(pathName string) *probe.Error {
	// Apple OS X path length is limited to 1016
	if runtime.GOOS == "darwin" && len(pathName) > 1016 {
		return probe.NewError(errors.New("file name too long"))
	}

	// Disallow more than 32,767 characters on windows, there
	// are no known name_max limits on Windows.
	// Refer: https://learn.microsoft.com/en-us/windows/win32/fileio/maximum-file-path-limitation?tabs=registry
	if runtime.GOOS == "windows" && len(pathName) > 32767 {
		return probe.NewError(errors.New("file name too long"))
	}

	// On Unix we reject paths if they are just '.', '..' or '/'
	if pathName == "." || pathName == ".." || pathName == "/" {
		return probe.NewError(errors.New("file access denied"))
	}

	// Check each path segment length is > 255 on all Unix
	// platforms, look for this value as NAME_MAX in
	// /usr/include/linux/limits.h
	var count int64
	for _, p := range pathName {
		switch p {
		case '/':
			count = 0 // Reset
		case '\\':
			if runtime.GOOS == "windows" {
				count = 0
			} else {
				count++
			}
		default:
			count++
		}
		if count > 255 {
			return probe.NewError(errors.New("file name too long"))
		}
	} // Success.
	return nil
}

func (f *fsClient) putN(_ context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (int64, *probe.Error) {
	// ContentType is not handled on purpose.
	// For filesystem this is a redundant information.

	// Extract dir name.
	objectDir, objectName := filepath.Split(f.PathURL.Path)

	if objectDir != "" {
		// Create any missing top level directories.
		if e := os.MkdirAll(objectDir, 0o777); e != nil {
			err := f.toClientError(e, f.PathURL.Path)
			return 0, err.Trace(f.PathURL.Path)
		}

		// Check if object name is empty, it must be an empty directory
		if objectName == "" {
			return 0, nil
		}
	}

	objectPath := f.PathURL.Path

	if err := checkPathLength(objectPath); err != nil {
		return 0, err
	}

	// Write to a temporary file ""objectpath/uuid"" before commit.
	objectPartPath := filepath.Join(filepath.Dir(objectPath), uuid.NewString())

	// We cannot resume this operation, then we
	// should remove any partial download if any.
	defer os.Remove(objectPartPath)

	tmpFile, e := os.OpenFile(objectPartPath, os.O_CREATE|os.O_WRONLY, 0o666)
	if e != nil {
		err := f.toClientError(e, f.PathURL.Path)
		return 0, err.Trace(f.PathURL.Path)
	}

	attr := make(map[string]string)
	if _, ok := opts.metadata[metadataKey]; ok && opts.isPreserve {
		attr, e = parseAttribute(opts.metadata)
		if e != nil {
			tmpFile.Close()
			return 0, probe.NewError(e)
		}
		err := preserveAttributes(tmpFile, attr)
		if err != nil {
			console.Println(console.Colorize("Error", fmt.Sprintf("unable to preserve attributes, continuing to copy the content %s\n", err.ToGoError())))
		}
	}

	totalWritten, e := io.CopyN(tmpFile, hookreader.NewHook(reader, progress), size)
	if e != nil {
		tmpFile.Close()
		return 0, probe.NewError(e)
	}

	// Close the input reader as well, if possible.
	closer, ok := reader.(io.Closer)
	if ok {
		if e = closer.Close(); e != nil {
			tmpFile.Close()
			return totalWritten, probe.NewError(e)
		}
	}

	// Close the file before renaming, we need to do this
	// specifically for windows users - windows explicitly
	// disallows renames on Open() fd's by default.
	if e = tmpFile.Close(); e != nil {
		return totalWritten, probe.NewError(e)
	}

	// Following verification is needed only for input size greater than '0'.
	if size > 0 {
		// Unexpected ExcessRead (more data was written than expected).
		if totalWritten > size {
			return totalWritten, probe.NewError(UnexpectedExcessRead{
				TotalSize:    size,
				TotalWritten: totalWritten,
			})
		}
	}

	// Safely completed put. Now commit by renaming to actual filename.
	if e = os.Rename(objectPartPath, objectPath); e != nil {
		err := f.toClientError(e, objectPath)
		return totalWritten, err.Trace(objectPartPath, objectPath)
	}

	if len(attr) != 0 && opts.isPreserve {
		atime, mtime, err := parseAtimeMtime(attr)
		if err != nil {
			return totalWritten, err.Trace()
		}
		if !atime.IsZero() && !mtime.IsZero() {
			if e := os.Chtimes(objectPath, atime, mtime); e != nil {
				return totalWritten, probe.NewError(e)
			}
		}
	}

	return totalWritten, nil
}

// PutPart - create a new file with metadata, reading up to N bytes.
func (f *fsClient) PutPart(ctx context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (int64, *probe.Error) {
	if size < 0 {
		return f.put(ctx, reader, size, progress, opts)
	}
	return f.putN(ctx, reader, size, progress, opts)
}

// ShareDownload - share download not implemented for filesystem.
func (f *fsClient) ShareDownload(_ context.Context, _ string, _ time.Duration) (string, *probe.Error) {
	return "", probe.NewError(APINotImplemented{
		API:     "ShareDownload",
		APIType: "filesystem",
	})
}

// ShareUpload - share upload not implemented for filesystem.
func (f *fsClient) ShareUpload(_ context.Context, _ bool, _ time.Duration, _ string) (string, map[string]string, *probe.Error) {
	return "", nil, probe.NewError(APINotImplemented{
		API:     "ShareUpload",
		APIType: "filesystem",
	})
}

// Copy - copy data from source to destination
func (f *fsClient) Copy(ctx context.Context, source string, opts CopyOptions, progress io.Reader) *probe.Error {
	rc, e := os.Open(source)
	if e != nil {
		err := f.toClientError(e, source)
		return err.Trace(source)
	}
	defer rc.Close()

	putOpts := PutOptions{
		mirrorLocal: opts.mirrorLocal,
		metadata:    opts.metadata,
		isPreserve:  opts.isPreserve,
	}

	destination := f.PathURL.Path
	if _, err := f.put(ctx, rc, opts.size, progress, putOpts); err != nil {
		return err.Trace(destination, source)
	}
	return nil
}

// Get returns reader and any additional metadata.
func (f *fsClient) Get(_ context.Context, opts GetOptions) (io.ReadCloser, *ClientContent, *probe.Error) {
	fileData, e := os.Open(f.PathURL.Path)
	if e != nil {
		err := f.toClientError(e, f.PathURL.Path)
		return nil, nil, err.Trace(f.PathURL.Path)
	}
	if opts.RangeStart != 0 {
		_, e := fileData.Seek(opts.RangeStart, io.SeekStart)
		if e != nil {
			fileData.Close()
			err := f.toClientError(e, f.PathURL.Path)
			return nil, nil, err.Trace(f.PathURL.Path)
		}
	}

	fi, e := fileData.Stat()
	if e != nil {
		fileData.Close()
		return nil, nil, probe.NewError(e)
	}

	content := &ClientContent{openedFile: fi}
	content.URL = *f.PathURL
	content.Size = fi.Size()
	content.Time = fi.ModTime()
	content.Type = fi.Mode()
	content.Metadata = map[string]string{
		"Content-Type": guessURLContentType(f.PathURL.Path),
	}

	path := f.PathURL.String()
	// Populates meta data with file system attribute only in case of
	// when preserve flag is passed.
	if opts.Preserve {
		fileAttr, err := disk.GetFileSystemAttrs(path)
		if err != nil {
			fileData.Close()
			return nil, nil, probe.NewError(err)
		}
		metaData, pErr := getAllXattrs(path)
		if pErr != nil {
			fileData.Close()
			return nil, nil, probe.NewError(pErr)
		}
		maps.Copy(content.Metadata, metaData)
		content.Metadata[metadataKey] = fileAttr
	}

	return fileData, content, nil
}

// Check if the given error corresponds to ENOTEMPTY for unix
// and ERROR_DIR_NOT_EMPTY for windows (directory not empty).
func isSysErrNotEmpty(err error) bool {
	if err == syscall.ENOTEMPTY {
		return true
	}
	if pathErr, ok := err.(*os.PathError); ok {
		if runtime.GOOS == "windows" {
			if errno, _ok := pathErr.Err.(syscall.Errno); _ok && errno == 0x91 {
				// ERROR_DIR_NOT_EMPTY
				return true
			}
		}
		if pathErr.Err == syscall.ENOTEMPTY {
			return true
		}
	}
	return false
}

// deleteFile removes the requested path, then prunes empty parents within basePath.
func deleteFile(basePath, deletePath string) error {
	// Some callers arrive without a prior stat. Never pass a symlink
	// with a trailing separator to Remove: it can delete the referent.
	if len(deletePath) > 0 && os.IsPathSeparator(deletePath[len(deletePath)-1]) {
		entry, info, err := removalEntry(deletePath)
		// On Windows ENOTDIR also matches IsNotExist. A successful
		// Lstat followed by a rejected separator is not a missing entry.
		if info == nil && os.IsNotExist(err) {
			return nil // already pruned
		}
		if err != nil {
			return err
		}
		deletePath = entry
	}
	if err := os.Remove(deletePath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	parent := path.Dir(strings.TrimSuffix(deletePath, slashSeperator))
	if parent == "." || parent == "/" {
		return nil
	}
	// Preserve a trailing slash on the base as a boundary and never prune
	// a sibling that merely shares its name prefix.
	if parent != basePath {
		rest, ok := strings.CutPrefix(parent, strings.TrimSuffix(basePath, slashSeperator))
		if !ok || !strings.HasPrefix(rest, slashSeperator) {
			return nil
		}
	}

	// A non-empty parent ends cleanup without invalidating the removal.
	err := deleteFile(basePath, parent)
	if isSysErrNotEmpty(err) {
		return nil
	}
	return err
}

// Keep the separator of a filesystem or volume root. Cleaning the whole
// path can change which entry it denotes when a parent is a symlink.
func trimLocalSeparators(name string) string {
	rootLen := len(filepath.VolumeName(name)) + 1
	for len(name) > rootLen && os.IsPathSeparator(name[len(name)-1]) {
		name = name[:len(name)-1]
	}
	return name
}

// removalEntry preserves the distinction between a link and a directory.
func removalEntry(name string) (string, os.FileInfo, error) {
	entry := trimLocalSeparators(name)
	info, err := os.Lstat(entry)
	if err == nil && entry != name && !info.IsDir() {
		err = &os.PathError{Op: "remove", Path: name, Err: syscall.ENOTDIR}
	}
	return entry, info, err
}

func (f *fsClient) statRemoval(name string) (*ClientContent, *probe.Error) {
	_, info, err := removalEntry(name)
	if err != nil {
		return nil, f.toClientError(err, name)
	}
	return &ClientContent{URL: f.GetURL(), Time: info.ModTime(), Type: info.Mode(), Size: info.Size()}, nil
}

// A non-recursive preview can reject a non-empty directory by reading a
// single name. Actual removal still uses the filesystem's atomic check.
func checkEmptyRemovalDir(name string, open func(string) (*os.File, error)) error {
	dir, err := open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return &os.PathError{Op: "remove", Path: name, Err: syscall.ENOTEMPTY}
}

// Remove - remove entry read from clientContent channel.
func (f *fsClient) Remove(_ context.Context, isIncomplete, _, _, _ bool, contentCh <-chan *ClientContent) <-chan RemoveResult {
	return f.remove(isIncomplete, false, contentCh)
}

func (f *fsClient) remove(isIncomplete, recursive bool, contentCh <-chan *ClientContent) <-chan RemoveResult {
	resultCh := make(chan RemoveResult)

	// Goroutine reads from contentCh and removes the entry in content.
	go func() {
		defer close(resultCh)

		for content := range contentCh {
			if content.Err != nil {
				resultCh <- RemoveResult{
					Err: content.Err,
				}
				continue
			}
			name := content.URL.Path
			// Add partSuffix for incomplete uploads.
			if isIncomplete {
				name += partSuffix
			}
			e := deleteFile(f.PathURL.Path, name)
			if e == nil {
				res := RemoveResult{}
				res.ObjectName = content.URL.Path
				resultCh <- res
				continue
			}
			if isSysErrNotEmpty(e) {
				// Recursive listings include directories after their children.
				// Filters can leave children behind, so skip the cleanup receipt.
				if !recursive || !content.Type.IsDir() {
					resultCh <- RemoveResult{Err: probe.NewError(e)}
				}
				continue
			}
			if os.IsPermission(e) {
				// Ignore permission error.
				resultCh <- RemoveResult{
					Err: probe.NewError(PathInsufficientPermission{
						Path: content.URL.Path,
					}),
				}
			} else {
				resultCh <- RemoveResult{
					Err: probe.NewError(e),
				}
				return
			}
		}
	}()

	return resultCh
}

// ListBuckets returns the list of directories inside a base path
func (f *fsClient) ListBuckets(_ context.Context) ([]*ClientContent, *probe.Error) {
	// save pathURL and file path for further usage.
	pathURL := *f.PathURL
	path := pathURL.Path

	st, e := os.Stat(path)
	if e != nil {
		if os.IsNotExist(e) {
			return nil, probe.NewError(PathNotFound{Path: path})
		}
		return nil, probe.NewError(e)
	}

	if !st.Mode().IsDir() {
		return nil, probe.NewError(PathNotADirectory{Path: path})
	}

	// List directories (buckets) inside path in a sorted way
	files, e := readDir(path)
	if e != nil {
		return nil, probe.NewError(e)
	}

	bucketsList := make([]*ClientContent, 0, len(files))

	for _, file := range files {
		fi := file
		if fi.Mode()&os.ModeSymlink == os.ModeSymlink {
			fp := filepath.Join(path, fi.Name())
			fi, e = os.Stat(fp)
			if e != nil {
				// Ignore all errors on symlinks
				continue
			}
		}

		if isIgnoredFile(fi.Name()) {
			continue
		}

		if !fi.Mode().IsDir() {
			continue
		}

		pathURL = *f.PathURL
		pathURL.Path = filepath.Join(pathURL.Path, fi.Name())

		bucketsList = append(bucketsList, &ClientContent{
			URL:  pathURL,
			Time: fi.ModTime(),
			Type: fi.Mode(),
			Err:  nil,
		})
	}

	return bucketsList, nil
}

// List - list files and folders.
func (f *fsClient) List(ctx context.Context, opts ListOptions) <-chan *ClientContent {
	filteredCh := make(chan *ClientContent, 1)
	if opts.ListZip {
		filteredCh <- &ClientContent{
			Err: probe.NewError(errors.New("zip listing not supported for local files")),
		}
		close(filteredCh)
		return filteredCh
	}

	contentCh := make(chan *ClientContent, 1)
	if opts.Recursive {
		if opts.ShowDir == DirNone {
			go f.listRecursiveInRoutine(ctx, contentCh, opts)
		} else {
			go f.listDirOpt(contentCh, opts.Incomplete, opts.ShowDir, readDir)
		}
	} else {
		go f.listInRoutine(contentCh)
	}

	// This function filters entries from any  listing go routine
	// created previously. If isIncomplete is activated, we will
	// only show partly uploaded files,
	go func() {
		for c := range contentCh {
			if opts.Incomplete {
				if !strings.HasSuffix(c.URL.Path, partSuffix) {
					continue
				}
				// Strip part suffix
				c.URL.Path = strings.Split(c.URL.Path, partSuffix)[0]
			} else {
				if strings.HasSuffix(c.URL.Path, partSuffix) {
					continue
				}
			}
			// Send to filtered channel
			select {
			case filteredCh <- c:
			case <-ctx.Done():
			}
		}
		defer close(filteredCh)
	}()

	return filteredCh
}

// byDirName implements sort.Interface.
type byDirName []os.FileInfo

func (f byDirName) Len() int { return len(f) }
func (f byDirName) Less(i, j int) bool {
	// Object keys use a slash on every platform.
	left, right := f[i].Name(), f[j].Name()
	if f[i].IsDir() {
		left += "/"
	}
	if f[j].IsDir() {
		right += "/"
	}
	return left < right
}
func (f byDirName) Swap(i, j int) { f[i], f[j] = f[j], f[i] }

// readDir reads the directory named by dirname and returns
// a list of sorted directory entries.
func readDir(dirname string) ([]os.FileInfo, error) {
	f, e := os.Open(dirname)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	list, e := f.Readdir(-1)
	if e != nil {
		return nil, e
	}
	sort.Sort(byDirName(list))
	return list, nil
}

// listPrefixes - list all files for any given prefix.
func (f *fsClient) listPrefixes(prefix string, contentCh chan<- *ClientContent) {
	dirName := filepath.Dir(prefix)
	files, e := readDir(dirName)
	if e != nil {
		err := f.toClientError(e, dirName)
		contentCh <- &ClientContent{
			Err: err.Trace(dirName),
		}
		return
	}
	for _, fi := range files {
		// Skip ignored files.
		if isIgnoredFile(fi.Name()) {
			continue
		}

		file := filepath.Join(dirName, fi.Name())
		if fi.Mode()&os.ModeSymlink == os.ModeSymlink {
			st, e := os.Stat(file)
			if e != nil {
				// Ignore any errors on symlink
				continue
			}
			if strings.HasPrefix(file, prefix) {
				contentCh <- &ClientContent{
					URL:  *newClientURL(file),
					Time: st.ModTime(),
					Size: st.Size(),
					Type: st.Mode(),
					Err:  nil,
				}
				continue
			}
		}
		if strings.HasPrefix(file, prefix) {
			contentCh <- &ClientContent{
				URL:  *newClientURL(file),
				Time: fi.ModTime(),
				Size: fi.Size(),
				Type: fi.Mode(),
				Err:  nil,
			}
		}
	}
}

func (f *fsClient) listInRoutine(contentCh chan<- *ClientContent) {
	// close the channel when the function returns.
	defer close(contentCh)

	// save pathURL and file path for further usage.
	pathURL := *f.PathURL
	fpath := pathURL.Path

	fst, err := f.fsStat(false)
	if err != nil {
		if _, ok := err.ToGoError().(PathNotFound); ok {
			// If file does not exist treat it like a prefix and list all prefixes if any.
			prefix := fpath
			f.listPrefixes(prefix, contentCh)
			return
		}
		// For all other errors we return genuine error back to the caller.
		contentCh <- &ClientContent{Err: err.Trace(fpath)}
		return
	}

	// Now if the file exists and doesn't end with a separator ('/') do not traverse it.
	// If the directory doesn't end with a separator, do not traverse it.
	if !strings.HasSuffix(fpath, string(pathURL.Separator)) && fst.Mode().IsDir() && fpath != "." {
		f.listPrefixes(fpath, contentCh)
		return
	}

	// If we really see the directory.
	switch fst.Mode().IsDir() {
	case true:
		files, e := readDir(fpath)
		if e != nil {
			contentCh <- &ClientContent{Err: probe.NewError(e)}
			return
		}
		for _, file := range files {
			fi := file
			if fi.Mode()&os.ModeSymlink == os.ModeSymlink {
				fp := filepath.Join(fpath, fi.Name())
				fi, e = os.Stat(fp)
				if e != nil {
					// Ignore all errors on symlinks
					continue
				}
			}
			if fi.Mode().IsRegular() || fi.Mode().IsDir() {
				pathURL = *f.PathURL
				pathURL.Path = filepath.Join(pathURL.Path, fi.Name())

				// Skip ignored files.
				if isIgnoredFile(fi.Name()) {
					continue
				}

				contentCh <- &ClientContent{
					URL:  pathURL,
					Time: fi.ModTime(),
					Size: fi.Size(),
					Type: fi.Mode(),
					Err:  nil,
				}
			}
		}
	default:
		contentCh <- &ClientContent{
			URL:  pathURL,
			Time: fst.ModTime(),
			Size: fst.Size(),
			Type: fst.Mode(),
			Err:  nil,
		}
	}
}

// listDirOpt walks a local tree in directory-first or directory-last order.
func (f *fsClient) listDirOpt(contentCh chan *ClientContent, isIncomplete bool, dirOpt DirOpt, readDir func(string) ([]os.FileInfo, error)) {
	defer close(contentCh)

	currentPath := trimLocalSeparators(f.PathURL.Path)

	// Closure function reads currentPath and sends to contentCh. If a directory is found, it lists the directory content recursively.
	var listDir func(currentPath string) bool
	listDir = func(currentPath string) (isStop bool) {
		files, e := readDir(currentPath)
		if e != nil {
			if os.IsNotExist(e) {
				contentCh <- &ClientContent{
					Err: probe.NewError(PathNotFound{
						Path: currentPath,
					}),
				}
				return false
			}
			if os.IsPermission(e) {
				contentCh <- &ClientContent{
					Err: probe.NewError(PathInsufficientPermission{
						Path: currentPath,
					}),
				}
				return false
			}

			contentCh <- &ClientContent{Err: probe.NewError(e)}
			return true
		}

		for _, file := range files {
			name := filepath.Join(currentPath, file.Name())
			content := ClientContent{
				URL:  *newClientURL(name),
				Time: file.ModTime(),
				Size: file.Size(),
				Type: file.Mode(),
				Err:  nil,
			}
			if file.Mode().IsDir() {
				if dirOpt == DirFirst && !isIncomplete {
					contentCh <- &content
				}
				if listDir(filepath.Join(name)) {
					return true
				}
				if dirOpt == DirLast && !isIncomplete {
					contentCh <- &content
				}

				continue
			}

			contentCh <- &content
		}

		return false
	}

	// listDir() does not send currentPath to contentCh.  We send it here depending on dirOpt.

	if dirOpt == DirFirst && !isIncomplete {
		contentCh <- &ClientContent{URL: *newClientURL(currentPath), Type: os.ModeDir}
	}

	listDir(currentPath)

	if dirOpt == DirLast && !isIncomplete {
		contentCh <- &ClientContent{URL: *newClientURL(currentPath), Type: os.ModeDir}
	}
}

// A bucket name may refer to a differently cased directory on the target
// volume. Compare its entire subtree under the S3 spelling, in object-key order.
func useBucketNames(dir string, entries []os.FileInfo, buckets set.StringSet) error {
	names := set.NewStringSet()
	for _, entry := range entries {
		names.Add(entry.Name())
	}
	changed := false
	for i, entry := range entries {
		name := strings.ToLower(entry.Name())
		if !buckets.Contains(name) || names.Contains(name) {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if os.SameFile(entry, info) {
			entries[i] = info
			changed = true
		}
	}
	if changed {
		sort.Sort(byDirName(entries))
	}
	return nil
}

type mirrorNamedInfo struct {
	os.FileInfo
	listedName string
}

func (i mirrorNamedInfo) Name() string { return i.listedName }

func (names mirrorNormNames) align(dir string, entries []os.FileInfo) {
	if len(names) == 0 {
		return
	}
	choices := names[norm.NFC.String(filepath.Clean(dir))]
	if len(choices) == 0 {
		return
	}
	// Recheck the directory in case entries changed between the two listings.
	exact := set.NewStringSet()
	for _, e := range entries {
		exact.Add(e.Name())
	}
	changed := false
	for i, e := range entries {
		choice, ok := choices[norm.NFC.String(e.Name())]
		if !ok || e.Name() != choice.local || exact.Contains(choice.source) {
			continue
		}
		alt, err := os.Lstat(filepath.Join(dir, choice.source))
		if err == nil && os.SameFile(e, alt) {
			entries[i] = mirrorNamedInfo{e, choice.source}
			changed = true
		}
	}
	if changed {
		sort.Sort(byDirName(entries))
	}
}

// listMirrorDir emits regular files and empty leaf directories in object-key order.
// The root maps to the destination itself and has no marker of its own.
func (f *fsClient) listMirrorDir(ctx context.Context, dir, prefix string, info os.FileInfo, out chan<- *ClientContent, opts ListOptions) *probe.Error {
	if ctx.Err() != nil {
		return probe.NewError(ctx.Err())
	}
	// Opening dir/. also checks search permission before Readdir stats children.
	entries, err := readDir(strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator) + ".")
	if err != nil {
		if info == nil && opts.allowMissingRoot && os.IsNotExist(err) {
			return nil // A new local mirror destination has no entries yet.
		}
		if info != nil && opts.mirrorTarget && strings.HasPrefix(filepath.Base(dir), mirrorStagePrefix) && os.IsNotExist(err) {
			return nil // A closing stage disappeared after its marker was unlinked.
		}
		if info != nil && info.Name() == lostFoundDir && os.IsPermission(err) {
			opts.mirrorScan.record(dir, info)
			return nil
		}
		if info != nil && os.IsPermission(err) && opts.skipMirrorErrors {
			opts.mirrorScan.record(dir, info)
			opts.mirrorScan.mu.Lock()
			opts.mirrorScan.errs = append(opts.mirrorScan.errs, f.toClientError(err, dir))
			opts.mirrorScan.mu.Unlock()
			return nil
		}
		return f.toClientError(err, dir)
	}
	opts.mirrorNormNames.align(dir, entries)
	if info == nil && len(opts.localBucketNames) > 0 {
		if err := useBucketNames(dir, entries, opts.localBucketNames); err != nil {
			return f.toClientError(err, dir)
		}
	}

	// Count every child before filtering partial transfers, ignored files,
	// opaque links and stages. They can keep an otherwise empty directory.
	entryCount := int64(len(entries))
	emit := func(name string, info os.FileInfo, size int64) *probe.Error {
		c := &ClientContent{URL: *newClientURL(name), Time: info.ModTime(), Type: info.Mode(), Size: size}
		if opts.mirrorTarget {
			id, err := listedMirrorID(filepath.Clean(name), info)
			if err != nil {
				return probe.NewError(err)
			}
			c.LocalID = id
			if opts.listMirrorParents && !opts.cleanMirrorStages && info.IsDir() {
				c.LocalEntries = entryCount
			}
		}
		out <- c
		return nil
	}

	// Inspect stage directories in this directory before sending entries so
	// sourceListingOnly cancellation after an early dotfile cannot skip them.
	empty := true
	if opts.mirrorTarget {
		filtered := entries[:0]
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), mirrorStagePrefix) && strings.HasPrefix(entry.Name(), prefix) {
				name := filepath.Join(dir, entry.Name())
				state, err := inspectMirrorStage(opts.mirrorAnchor, name, opts.cleanMirrorStages)
				if err != nil {
					return probe.NewError(err)
				}
				switch state {
				case activeMirrorStage, unsignedMirrorStage:
					opts.mirrorScan.record(name, entry)
					empty = false
					continue
				case emptyMirrorStage:
					empty = false
					continue
				case cleanedMirrorStage:
					continue
				}
			}
			filtered = append(filtered, entry)
		}
		entries = filtered
	}

	// A remove pass compares every target directory with the source. This
	// gives implicit parents their own lifetime, even after their last child goes.
	if opts.listMirrorParents && info != nil {
		if err := emit(dir+string(filepath.Separator), info, 0); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return probe.NewError(ctx.Err())
		}
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		name := filepath.Join(dir, entry.Name())
		if info == nil && opts.skipMirrorBucket != nil && opts.skipMirrorBucket(entry.Name()) {
			continue
		}
		if entry.IsDir() {
			empty = false
			if err := f.listMirrorDir(ctx, name, "", entry, out, opts); err != nil {
				return err
			}
			continue
		}
		if isIgnoredFile(entry.Name()) {
			opts.mirrorScan.record(name, entry)
			continue
		}
		empty = false
		// List filters partial transfers after traversal. Protect a matching
		// backup on --remove, but allow S3 keys with this suffix to download.
		if !opts.mirrorTarget && !opts.Incomplete && strings.HasSuffix(entry.Name(), partSuffix) {
			opts.mirrorScan.record(name, entry)
			continue
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			if opts.listMirrorParents {
				// A target symlink can point outside the mirror. Keep that entry
				// opaque both for the listing and for later writes under it.
				opts.mirrorScan.record(name, entry)
				continue
			}
			// Recursive filesystem listings follow links to regular files only.
			target, statErr := os.Stat(name)
			if statErr != nil {
				opts.mirrorScan.record(name, entry)
				if os.IsNotExist(statErr) {
					continue // A dangling link still occupies its source name.
				}
				e := f.toClientError(statErr, name)
				if !opts.skipMirrorErrors {
					return e
				}
				opts.mirrorScan.mu.Lock()
				opts.mirrorScan.errs = append(opts.mirrorScan.errs, e)
				opts.mirrorScan.mu.Unlock()
				continue
			}
			if !target.Mode().IsRegular() {
				opts.mirrorScan.record(name, entry)
				continue
			}
			entry = target
		}
		if entry.Mode().IsRegular() {
			if err := emit(name, entry, entry.Size()); err != nil {
				return err
			}
		}
	}
	if empty && info != nil && !opts.listMirrorParents {
		if err := emit(dir+string(filepath.Separator), info, 0); err != nil {
			return err
		}
	}
	return nil
}

func (f *fsClient) listRecursiveInRoutine(ctx context.Context, contentCh chan *ClientContent, opts ListOptions) {
	// close channels upon return.
	defer close(contentCh)
	if opts.IncludeEmptyDirs {
		dir, prefix := filepath.Split(filepath.FromSlash(f.PathURL.Path))
		if err := f.listMirrorDir(ctx, dir, prefix, nil, contentCh, opts); err != nil {
			contentCh <- &ClientContent{Err: err}
		}
		return
	}
	var dirName string
	var filePrefix string
	pathURL := *f.PathURL
	if runtime.GOOS == "windows" {
		pathURL.Path = filepath.FromSlash(pathURL.Path)
		pathURL.Separator = os.PathSeparator
	}
	visitFS := func(fp string, fi os.FileInfo, e error) error {
		// If file path ends with filepath.Separator and equals to root path, skip it.
		if strings.HasSuffix(fp, string(pathURL.Separator)) {
			if fp == dirName {
				return nil
			}
		}
		// We would never need to print system root path '/'.
		if fp == "/" {
			return nil
		}

		// Ignore files from ignore list.
		if isIgnoredFile(fi.Name()) {
			return nil
		}

		/// In following situations we need to handle listing properly.
		// - When filepath is '/usr' and prefix is '/usr/bi'
		// - When filepath is '/usr/bin/subdir' and prefix is '/usr/bi'
		// - Do not check filePrefix if its '.'
		if filePrefix != "." {
			if !strings.HasPrefix(fp, filePrefix) &&
				!strings.HasPrefix(filePrefix, fp) {
				if e == nil {
					if fi.IsDir() {
						return xfilepath.ErrSkipDir
					}
					return nil
				}
			}
			// - Skip when fp is /usr and prefix is '/usr/bi'
			// - Do not check filePrefix if its '.'
			if filePrefix != "." {
				if !strings.HasPrefix(fp, filePrefix) {
					return nil
				}
			}
		}
		if e != nil {
			// If operation is not permitted, we throw quickly back.
			if strings.Contains(e.Error(), "operation not permitted") {
				contentCh <- &ClientContent{
					Err: probe.NewError(e),
				}
				return nil
			}
			if os.IsPermission(e) {
				contentCh <- &ClientContent{
					Err: probe.NewError(PathInsufficientPermission{Path: fp}),
				}
				return nil
			}
			return e
		}
		if fi.Mode()&os.ModeSymlink == os.ModeSymlink {
			fi, e = os.Stat(fp)
			if e != nil {
				// Ignore any errors for symlink
				return nil
			}
		}
		if fi.Mode().IsRegular() {
			contentCh <- &ClientContent{
				URL:  *newClientURL(fp),
				Time: fi.ModTime(),
				Size: fi.Size(),
				Type: fi.Mode(),
				Err:  nil,
			}
		}
		return nil
	}
	// No prefix to be filtered by default.
	filePrefix = ""
	// if f.Path ends with filepath.Separator - assuming it to be a directory and moving on.
	if strings.HasSuffix(pathURL.Path, string(pathURL.Separator)) {
		dirName = pathURL.Path
	} else {
		// if not a directory, take base path to navigate through WalkFunc.
		dirName = filepath.Dir(pathURL.Path)
		if !strings.HasSuffix(dirName, string(pathURL.Separator)) {
			// basepath truncates the filepath.Separator,
			// add it diligently useful for trimming file path inside WalkFunc
			dirName = dirName + string(pathURL.Separator)
		}
		// filePrefix is kept for filtering incoming contents through WalkFunc.
		filePrefix = pathURL.Path
	}
	// walks invokes our custom function.
	e := xfilepath.Walk(dirName, visitFS)
	if e != nil {
		contentCh <- &ClientContent{
			Err: probe.NewError(e),
		}
	}
}

// MakeBucket - create a new bucket.
func (f *fsClient) MakeBucket(_ context.Context, _ string, _, _ bool) *probe.Error {
	// TODO: ignoreExisting has no effect currently. In the future, we want
	// to call os.Mkdir() when ignoredExisting is disabled and os.MkdirAll()
	// otherwise.
	// NOTE: withLock=true has no meaning here.
	e := os.MkdirAll(f.PathURL.Path, 0o777)
	if e != nil {
		return probe.NewError(e)
	}
	return nil
}

// RemoveBucket - remove a bucket
func (f *fsClient) RemoveBucket(_ context.Context, forceRemove bool) *probe.Error {
	if forceRemove {
		return probe.NewError(os.RemoveAll(f.PathURL.Path))
	}
	// The directory may have been replaced by a file since rb validated it.
	if err := syscall.Rmdir(f.PathURL.Path); err != nil {
		return probe.NewError(&os.PathError{Op: "rmdir", Path: f.PathURL.Path, Err: err})
	}
	return nil
}

// Set object lock configuration of bucket.
func (f *fsClient) SetObjectLockConfig(_ context.Context, _ minio.RetentionMode, _ uint64, _ minio.ValidityUnit) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetObjectLockConfig",
		APIType: "filesystem",
	})
}

// Get object lock configuration of bucket.
func (f *fsClient) GetObjectLockConfig(_ context.Context) (status string, mode minio.RetentionMode, validity uint64, unit minio.ValidityUnit, err *probe.Error) {
	return "", "", 0, "", probe.NewError(APINotImplemented{
		API:     "GetObjectLockConfig",
		APIType: "filesystem",
	})
}

// GetAccessRules - unsupported API
func (f *fsClient) GetAccessRules(_ context.Context) (map[string]string, *probe.Error) {
	return map[string]string{}, probe.NewError(APINotImplemented{
		API:     "GetBucketPolicy",
		APIType: "filesystem",
	})
}

// Set object retention for a given object.
func (f *fsClient) PutObjectRetention(_ context.Context, _ string, _ minio.RetentionMode, _ time.Time, _ bool) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "PutObjectRetention",
		APIType: "filesystem",
	})
}

func (f *fsClient) GetObjectRetention(_ context.Context, _ string) (minio.RetentionMode, time.Time, *probe.Error) {
	return "", time.Time{}, probe.NewError(APINotImplemented{
		API:     "GetObjectRetention",
		APIType: "filesystem",
	})
}

// Set object legal hold for a given object.
func (f *fsClient) PutObjectLegalHold(_ context.Context, _ string, _ minio.LegalHoldStatus) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "PutObjectLegalHold",
		APIType: "filesystem",
	})
}

// Get object legal hold for a given object.
func (f *fsClient) GetObjectLegalHold(_ context.Context, _ string) (minio.LegalHoldStatus, *probe.Error) {
	return "", probe.NewError(APINotImplemented{
		API:     "GetObjectLegalHold",
		APIType: "filesystem",
	})
}

// GetAccess - get access policy permissions.
func (f *fsClient) GetAccess(_ context.Context) (access, policyJSON string, err *probe.Error) {
	// For windows this feature is not implemented.
	if runtime.GOOS == "windows" {
		return "", "", probe.NewError(APINotImplemented{API: "GetAccess", APIType: "filesystem"})
	}
	st, err := f.fsStat(false)
	if err != nil {
		return "", "", err.Trace(f.PathURL.String())
	}
	if !st.Mode().IsDir() {
		return "", "", probe.NewError(APINotImplemented{API: "GetAccess", APIType: "filesystem"})
	}
	// Mask with os.ModePerm to get only inode permissions
	switch st.Mode() & os.ModePerm {
	case os.FileMode(0o777):
		return "readwrite", "", nil
	case os.FileMode(0o555):
		return "readonly", "", nil
	case os.FileMode(0o333):
		return "writeonly", "", nil
	}
	return "none", "", nil
}

// SetAccess - set access policy permissions.
func (f *fsClient) SetAccess(_ context.Context, access string, isJSON bool) *probe.Error {
	// For windows this feature is not implemented.
	// JSON policy for fs is not yet implemented.
	if runtime.GOOS == "windows" || isJSON {
		return probe.NewError(APINotImplemented{API: "SetAccess", APIType: "filesystem"})
	}
	st, err := f.fsStat(false)
	if err != nil {
		return err.Trace(f.PathURL.String())
	}
	if !st.Mode().IsDir() {
		return probe.NewError(APINotImplemented{API: "SetAccess", APIType: "filesystem"})
	}
	var mode os.FileMode
	switch access {
	case "readonly":
		mode = os.FileMode(0o555)
	case "writeonly":
		mode = os.FileMode(0o333)
	case "readwrite":
		mode = os.FileMode(0o777)
	case "none":
		mode = os.FileMode(0o755)
	}
	e := os.Chmod(f.PathURL.Path, mode)
	if e != nil {
		return probe.NewError(e)
	}
	return nil
}

// Stat - get metadata from path.
func (f *fsClient) Stat(_ context.Context, opts StatOptions) (content *ClientContent, err *probe.Error) {
	st, err := f.fsStat(opts.incomplete)
	if err != nil {
		return nil, err.Trace(f.PathURL.String())
	}

	content = &ClientContent{}
	content.URL = *f.PathURL
	content.Size = st.Size()
	content.Time = st.ModTime()
	content.Type = st.Mode()
	content.Metadata = map[string]string{
		"Content-Type": guessURLContentType(f.PathURL.Path),
	}

	path := f.PathURL.String()
	// Populates meta data with file system attribute only in case of
	// when preserve flag is passed.
	if opts.preserve {
		fileAttr, err := disk.GetFileSystemAttrs(path)
		if err != nil {
			return content, nil
		}
		metaData, pErr := getAllXattrs(path)
		if pErr != nil {
			return content, nil
		}
		maps.Copy(content.Metadata, metaData)
		content.Metadata[metadataKey] = fileAttr
	}

	return content, nil
}

// toClientError error constructs a typed client error for known filesystem errors.
func (f *fsClient) toClientError(e error, fpath string) *probe.Error {
	if os.IsPermission(e) {
		return probe.NewError(PathInsufficientPermission{Path: fpath})
	}
	if os.IsNotExist(e) {
		return probe.NewError(PathNotFound{Path: fpath})
	}
	if errors.Is(e, syscall.ELOOP) {
		return probe.NewError(TooManyLevelsSymlink{Path: fpath})
	}
	return probe.NewError(e)
}

// fsStat - wrapper function to get file stat.
func (f *fsClient) fsStat(isIncomplete bool) (os.FileInfo, *probe.Error) {
	fpath := f.PathURL.Path

	// Check if the path corresponds to a directory and returns
	// the successful result whether isIncomplete is specified or not.
	st, e := os.Stat(fpath)
	if e == nil && st.IsDir() {
		return st, nil
	}

	if isIncomplete {
		fpath += partSuffix
	}

	st, e = os.Stat(fpath)
	if e != nil {
		return nil, f.toClientError(e, fpath)
	}
	return st, nil
}

func (f *fsClient) AddUserAgent(_, _ string) {
}

// Get Object Tags
func (f *fsClient) GetTags(_ context.Context, _ string) (map[string]string, *probe.Error) {
	return nil, probe.NewError(APINotImplemented{
		API:     "GetObjectTagging",
		APIType: "filesystem",
	})
}

// Set Object tags
func (f *fsClient) SetTags(_ context.Context, _, _ string) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetObjectTagging",
		APIType: "filesystem",
	})
}

// Delete object tags
func (f *fsClient) DeleteTags(_ context.Context, _ string) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "DeleteObjectTagging",
		APIType: "filesystem",
	})
}

// Get lifecycle configuration for a given bucket, not implemented.
func (f *fsClient) GetLifecycle(_ context.Context) (*lifecycle.Configuration, time.Time, *probe.Error) {
	return nil, time.Time{}, probe.NewError(APINotImplemented{
		API:     "GetLifecycle",
		APIType: "filesystem",
	})
}

// Set lifecycle configuration for a given bucket, not implemented.
func (f *fsClient) SetLifecycle(_ context.Context, _ *lifecycle.Configuration) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetLifecycle",
		APIType: "filesystem",
	})
}

// Get version info for a bucket, not implemented.
func (f *fsClient) GetVersion(_ context.Context) (minio.BucketVersioningConfiguration, *probe.Error) {
	return minio.BucketVersioningConfiguration{}, probe.NewError(APINotImplemented{
		API:     "GetVersion",
		APIType: "filesystem",
	})
}

// SetVersion - Set version configuration on a bucket, not implemented
func (f *fsClient) SetVersion(_ context.Context, _ string, _ []string, _ bool) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetVersion",
		APIType: "filesystem",
	})
}

// Get replication configuration for a given bucket, not implemented.
func (f *fsClient) GetReplication(_ context.Context) (replication.Config, *probe.Error) {
	return replication.Config{}, probe.NewError(APINotImplemented{
		API:     "GetReplication",
		APIType: "filesystem",
	})
}

// Set replication configuration for a given bucket, not implemented.
func (f *fsClient) SetReplication(_ context.Context, _ *replication.Config, _ replication.Options) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetReplication",
		APIType: "filesystem",
	})
}

// Remove replication configuration for a given bucket. Not implemented
func (f *fsClient) RemoveReplication(_ context.Context) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "RemoveReplication",
		APIType: "filesystem",
	})
}

// GetReplicationMetrics - Get replication metrics for a given bucket, not implemented.
func (f *fsClient) GetReplicationMetrics(_ context.Context) (replication.MetricsV2, *probe.Error) {
	return replication.MetricsV2{}, probe.NewError(APINotImplemented{
		API:     "GetReplicationMetrics",
		APIType: "filesystem",
	})
}

// ResetReplication - kicks off replication again on previously replicated objects if existing object
// replication is enabled in the replication config, not implemented
func (f *fsClient) ResetReplication(_ context.Context, _ time.Duration, _ string) (rinfo replication.ResyncTargetsInfo, err *probe.Error) {
	return rinfo, probe.NewError(APINotImplemented{
		API:     "ResetReplication",
		APIType: "filesystem",
	})
}

// ReplicationResyncStatus - gets status of replication resync for this target arn
func (f *fsClient) ReplicationResyncStatus(_ context.Context, _ string) (rinfo replication.ResyncTargetsInfo, err *probe.Error) {
	return rinfo, probe.NewError(APINotImplemented{
		API:     "ReplicationResyncStatus",
		APIType: "filesystem",
	})
}

// Get encryption info for a bucket, not implemented.
func (f *fsClient) GetEncryption(_ context.Context) (string, string, *probe.Error) {
	return "", "", probe.NewError(APINotImplemented{
		API:     "GetEncryption",
		APIType: "filesystem",
	})
}

// SetEncryption - Set encryption configuration on a bucket, not implemented
func (f *fsClient) SetEncryption(_ context.Context, _, _ string) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetEncryption",
		APIType: "filesystem",
	})
}

// DeleteEncryption - removes encryption configuration on a bucket, not implemented
func (f *fsClient) DeleteEncryption(_ context.Context) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "DeleteEncryption",
		APIType: "filesystem",
	})
}

// Gets bucket infoOA
func (f *fsClient) GetBucketInfo(_ context.Context) (BucketInfo, *probe.Error) {
	return BucketInfo{}, probe.NewError(APINotImplemented{
		API:     "GetBucketInfo",
		APIType: "filesystem",
	})
}

// Restore object - not implemented
func (f *fsClient) Restore(_ context.Context, _ string, _ int) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "Restore",
		APIType: "filesystem",
	})
}

// OD Get - not implemented
func (f *fsClient) GetPart(_ context.Context, _ int) (io.ReadCloser, *probe.Error) {
	return nil, probe.NewError(APINotImplemented{
		API:     "GetPart",
		APIType: "filesystem",
	})
}

// GetBucketCors - not implemented
func (f *fsClient) GetBucketCors(_ context.Context) (*cors.Config, *probe.Error) {
	return nil, probe.NewError(APINotImplemented{
		API:     "GetBucketCors",
		APIType: "filesystem",
	})
}

// SetBucketCors - not implemented
func (f *fsClient) SetBucketCors(_ context.Context, _ []byte) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "SetBucketCors",
		APIType: "filesystem",
	})
}

// DeleteBucketCors - not implemented
func (f *fsClient) DeleteBucketCors(_ context.Context) *probe.Error {
	return probe.NewError(APINotImplemented{
		API:     "DeleteBucketCors",
		APIType: "filesystem",
	})
}
