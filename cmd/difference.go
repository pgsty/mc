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
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	// golang does not support flat keys for path matching, find does

	"github.com/minio/mc/pkg/probe"
)

// differType difference in type.
type differType int

const (
	differInUnknown       differType = iota
	differInNone                     // does not differ
	differInSize                     // differs in size
	differInMetadata                 // differs in metadata
	differInType                     // differs in type, exfile/directory
	differInFirst                    // only in source (FIRST)
	differInSecond                   // only in target (SECOND)
	differInAASourceMTime            // differs in active-active source modtime
	differInLocalName                // ambiguous local destination
)

func (d differType) String() string {
	switch d {
	case differInLocalName:
		return "local path"
	case differInNone:
		return ""
	case differInSize:
		return "size"
	case differInMetadata:
		return "metadata"
	case differInAASourceMTime:
		return "mm-source-mtime"
	case differInType:
		return "type"
	case differInFirst:
		return "only-in-first"
	case differInSecond:
		return "only-in-second"
	}
	return "unknown"
}

const activeActiveSourceModTimeKey = "X-Amz-Meta-Mm-Source-Mtime"

func getSourceModTimeKey(metadata map[string]string) string {
	if metadata[activeActiveSourceModTimeKey] != "" {
		return metadata[activeActiveSourceModTimeKey]
	}
	if metadata[strings.ToLower(activeActiveSourceModTimeKey)] != "" {
		return metadata[strings.ToLower(activeActiveSourceModTimeKey)]
	}
	if metadata[strings.ToLower("Mm-Source-Mtime")] != "" {
		return metadata[strings.ToLower("Mm-Source-Mtime")]
	}
	if metadata["Mm-Source-Mtime"] != "" {
		return metadata["Mm-Source-Mtime"]
	}
	return ""
}

// activeActiveModTimeUpdated tries to calculate if the object copy in the target
// is older than the one in the source by comparing the modtime of the data.
func activeActiveModTimeUpdated(src, dst *ClientContent) bool {
	if src == nil || dst == nil {
		return false
	}

	if src.Time.IsZero() || dst.Time.IsZero() {
		// This should only happen in a messy environment
		// but we are returning false anyway so the caller
		// function won't take any action.
		return false
	}

	srcActualModTime := src.Time
	dstActualModTime := dst.Time

	srcModTime := getSourceModTimeKey(src.UserMetadata)
	dstModTime := getSourceModTimeKey(dst.UserMetadata)
	if srcModTime == "" && dstModTime == "" {
		// No active-active mirror context found, fallback to modTimes presented
		// by the client content
		return srcActualModTime.After(dstActualModTime)
	}

	var srcOriginLastModified, dstOriginLastModified time.Time
	var err error
	if srcModTime != "" {
		srcOriginLastModified, err = time.Parse(time.RFC3339Nano, srcModTime)
		if err != nil {
			// failure to parse source modTime, modTime tampered ignore the file
			return false
		}
	}
	if dstModTime != "" {
		dstOriginLastModified, err = time.Parse(time.RFC3339Nano, dstModTime)
		if err != nil {
			// failure to parse source modTime, modTime tampered ignore the file
			return false
		}
	}

	if !srcOriginLastModified.IsZero() && srcOriginLastModified.After(src.Time) {
		srcActualModTime = srcOriginLastModified
	}

	if !dstOriginLastModified.IsZero() && dstOriginLastModified.After(dst.Time) {
		dstActualModTime = dstOriginLastModified
	}

	return srcActualModTime.After(dstActualModTime)
}

// SILO lists object headers in UserMetadata. HEAD also exposes them
// in Metadata. Compare only fields that can round trip through a list
// and a copy, excluding storage, encryption, expiry and lock state.
func collectMirrorMetadata(m map[string]string, c *ClientContent, attrs map[string]string) {
	set := func(key, value string) {
		switch key {
		case "Content-Type":
			if value == "" {
				value = "application/octet-stream"
			}
		case "Content-Disposition", "Content-Encoding", "Content-Language", "Cache-Control":
			// A streamed PUT omits empty optional headers.
			if value == "" {
				delete(m, key)
				return
			}
		default:
			if key == activeActiveSourceModTimeKey || !strings.HasPrefix(key, copyMetaPrefix) && !strings.HasPrefix(key, "X-Minio-Meta-") {
				return
			}
		}
		m[key] = value
	}
	for _, values := range []map[string]string{c.UserMetadata, c.Metadata} {
		for k, v := range values {
			set(http.CanonicalHeaderKey(k), v)
		}
	}
	for k, v := range attrs {
		key := http.CanonicalHeaderKey(k)
		if !isCopyHeader(key) {
			key = copyMetaPrefix + key
			if _, explicit := attrs[key]; explicit {
				continue
			}
		}
		// The HTTP transport trims surrounding spaces and tabs on the wire.
		set(key, strings.Trim(v, " \t"))
	}
}

func mirrorMetadataDiffers(src, dst *ClientContent, opts mirrorOptions) bool {
	if !opts.isMetadata || opts.activeActive || src.URL.Type != objectStorage || dst.URL.Type != objectStorage {
		return false
	}
	if len(opts.userMetadata) == 0 && maps.Equal(src.UserMetadata, dst.UserMetadata) && maps.Equal(src.Metadata, dst.Metadata) {
		return false
	}
	want, got := make(map[string]string), make(map[string]string)
	collectMirrorMetadata(want, src, opts.userMetadata)
	collectMirrorMetadata(got, dst, nil)
	return !maps.Equal(want, got)
}

func bucketObjectDifference(ctx context.Context, sourceClnt, targetClnt Client) (diffCh chan diffMessage) {
	return objectDifference(ctx, sourceClnt, targetClnt, mirrorOptions{
		isMetadata: false,
	})
}

func objectDifference(ctx context.Context, sourceClnt, targetClnt Client, opts mirrorOptions) (diffCh chan diffMessage) {
	ctx, cancel := context.WithCancel(ctx)
	listOpts := ListOptions{Recursive: true, WithMetadata: opts.isMetadata, IncludeEmptyDirs: opts.includeEmptyDirs, mirrorScan: opts.scan, skipMirrorErrors: opts.skipErrors && opts.scan != nil}
	if len(opts.failedBuckets) > 0 || len(opts.excludeBuckets) > 0 {
		listOpts.skipMirrorBucket = opts.excludesBucket
	}
	sourceURL := sourceClnt.GetURL().String()
	if opts.sourceNames != nil {
		listOpts.mirrorNormNames = opts.sourceNames.aligned
	}
	sourceCh := sourceClnt.List(ctx, listOpts)

	targetURL := targetClnt.GetURL().String()
	// An ordinary local destination may be created by the first copy. Root
	// bucket reconciliation with --remove requires an existing destination.
	listOpts.mirrorTarget = true
	listOpts.cleanMirrorStages = !opts.isFake
	listOpts.mirrorAnchor = opts.localRoot
	listOpts.allowMissingRoot = !opts.isRemove || opts.localBucketNames == nil
	listOpts.localBucketNames = opts.localBucketNames
	listOpts.mirrorNormNames = opts.normNames
	listOpts.listMirrorParents = opts.includeEmptyDirs && opts.isRemove
	targetCh := targetClnt.List(ctx, listOpts)

	return difference(sourceURL, sourceCh, targetURL, targetCh, opts, opts.names != nil || opts.sourceNames != nil || opts.watchExcluded != nil, cancel)
}

func bucketDifference(ctx context.Context, sourceClnt, targetClnt Client, opts mirrorOptions) (diffCh chan diffMessage) {
	ctx, cancel := context.WithCancel(ctx)
	list := func(client Client, allowMissing bool) <-chan *ClientContent {
		ch := make(chan *ClientContent)
		go func() {
			defer close(ch)
			buckets, err := client.ListBuckets(ctx)
			if err != nil {
				if allowMissing && errors.As(err.ToGoError(), &PathNotFound{}) {
					return // A new local mirror destination has no bucket directories yet.
				}
				select {
				case <-ctx.Done():
				case ch <- &ClientContent{Err: err}:
				}
				return
			}
			// The bucket diff compares bare names. A recursive filesystem listing
			// sorts directory keys with a trailing slash (e.g. a.b/ before a/).
			slices.SortFunc(buckets, func(a, b *ClientContent) int {
				return strings.Compare(a.URL.Path, b.URL.Path)
			})
			for _, b := range buckets {
				select {
				case <-ctx.Done():
					return
				case ch <- b:
				}
			}
		}()
		return ch
	}
	opts.includeEmptyDirs = false // Bucket names form a flat namespace.
	sourceURL, targetURL := sourceClnt.GetURL(), targetClnt.GetURL()
	sourceCh := list(sourceClnt, false)
	targetCh := list(targetClnt, targetURL.Type == fileSystem && !opts.isRemove)
	// The object scan also needs the names of buckets already present on both sides.
	return difference(sourceURL.String(), sourceCh, targetURL.String(), targetCh, opts, opts.localBucketNames != nil, cancel)
}

func differenceInternal(sourceURL string,
	srcCh <-chan *ClientContent,
	targetURL string,
	tgtCh <-chan *ClientContent,
	opts mirrorOptions,
	returnSimilar bool,
	diffCh chan<- diffMessage,
) *probe.Error {
	sourceURL = appendURLKey(mirrorKey(*newClientURL(sourceURL), sourceURL), "")
	targetURL = appendURLKey(mirrorKey(*newClientURL(targetURL), targetURL), "")
	// Pop first entries from the source and targets
	srcCtnt, srcOk := <-srcCh
	tgtCtnt, tgtOk := <-tgtCh

	var srcEOF, tgtEOF bool

	for {
		srcEOF = !srcOk
		tgtEOF = !tgtOk

		if !srcEOF && srcCtnt.Err != nil {
			return srcCtnt.Err.Trace(sourceURL, targetURL)
		}

		if !tgtEOF && tgtCtnt.Err != nil {
			return tgtCtnt.Err.Trace(sourceURL, targetURL)
		}

		// No objects from source AND target: Finish
		if opts.sourceListingOnly {
			if srcEOF {
				break
			}
		} else {
			if srcEOF && tgtEOF {
				break
			}
		}

		// If source doesn't have objects anymore, comparison becomes obvious
		if srcEOF {
			diffCh <- diffMessage{
				SecondURL:     tgtCtnt.URL.String(),
				Diff:          differInSecond,
				secondContent: tgtCtnt,
			}
			tgtCtnt, tgtOk = <-tgtCh
			continue
		}

		// The same for target
		if tgtEOF {
			diffCh <- diffMessage{
				FirstURL:     srcCtnt.URL.String(),
				Diff:         differInFirst,
				firstContent: srcCtnt,
			}
			srcCtnt, srcOk = <-srcCh
			continue
		}

		srcSuffix := strings.TrimPrefix(mirrorKey(srcCtnt.URL, srcCtnt.URL.String()), sourceURL)
		tgtSuffix := strings.TrimPrefix(mirrorKey(tgtCtnt.URL, tgtCtnt.URL.String()), targetURL)

		if !utf8.ValidString(srcSuffix) {
			// Error. Keys must be valid UTF-8.
			diffCh <- diffMessage{Error: errInvalidSource(srcCtnt.URL.String()).Trace()}
			srcCtnt, srcOk = <-srcCh
			continue
		}
		if !utf8.ValidString(tgtSuffix) {
			// Error. Keys must be valid UTF-8.
			diffCh <- diffMessage{Error: errInvalidTarget(tgtCtnt.URL.String()).Trace()}
			tgtCtnt, tgtOk = <-tgtCh
			continue
		}

		// Both input streams are sorted by the bytes of their relative keys.
		if tgtSuffix > srcSuffix {
			diffCh <- diffMessage{
				FirstURL:     srcCtnt.URL.String(),
				Diff:         differInFirst,
				firstContent: srcCtnt,
			}
			srcCtnt, srcOk = <-srcCh
			continue
		}
		if tgtSuffix == srcSuffix {
			srcType, tgtType := srcCtnt.Type, tgtCtnt.Type
			srcSize, tgtSize := srcCtnt.Size, tgtCtnt.Size
			if srcType.IsRegular() && !tgtType.IsRegular() ||
				!srcType.IsRegular() && tgtType.IsRegular() {
				// Type differs. Source is never a directory.
				diffCh <- diffMessage{
					FirstURL:      srcCtnt.URL.String(),
					SecondURL:     tgtCtnt.URL.String(),
					Diff:          differInType,
					firstContent:  srcCtnt,
					secondContent: tgtCtnt,
				}
			} else if srcSize != tgtSize {
				// Regular files differing in size.
				diffCh <- diffMessage{
					FirstURL:      srcCtnt.URL.String(),
					SecondURL:     tgtCtnt.URL.String(),
					Diff:          differInSize,
					firstContent:  srcCtnt,
					secondContent: tgtCtnt,
				}
			} else if activeActiveModTimeUpdated(srcCtnt, tgtCtnt) {
				diffCh <- diffMessage{
					FirstURL:      srcCtnt.URL.String(),
					SecondURL:     tgtCtnt.URL.String(),
					Diff:          differInAASourceMTime,
					firstContent:  srcCtnt,
					secondContent: tgtCtnt,
				}
			} else if mirrorMetadataDiffers(srcCtnt, tgtCtnt, opts) {
				diffCh <- diffMessage{
					FirstURL:      srcCtnt.URL.String(),
					SecondURL:     tgtCtnt.URL.String(),
					Diff:          differInMetadata,
					firstContent:  srcCtnt,
					secondContent: tgtCtnt,
				}
			} else if returnSimilar {
				diffCh <- diffMessage{
					FirstURL:      srcCtnt.URL.String(),
					SecondURL:     tgtCtnt.URL.String(),
					Diff:          differInNone,
					firstContent:  srcCtnt,
					secondContent: tgtCtnt,
				}
			}
			srcCtnt, srcOk = <-srcCh
			tgtCtnt, tgtOk = <-tgtCh
			continue
		}
		// An empty local target directory is also the parent of any incoming
		// child. Removing it while creating those children can lose its mode
		// or race the copy. S3 directory markers are independent objects.
		if opts.includeEmptyDirs && tgtCtnt.URL.Type == fileSystem && tgtCtnt.Type.IsDir() &&
			strings.HasPrefix(srcSuffix, tgtSuffix) {
			if opts.names != nil {
				// The directory stays in place even if this particular source
				// child is excluded. Its actual spelling still occupies the path.
				diffCh <- diffMessage{SecondURL: tgtCtnt.URL.String(), secondContent: tgtCtnt, Diff: differInNone}
			}
			tgtCtnt, tgtOk = <-tgtCh
			continue
		}
		// Differ in second
		diffCh <- diffMessage{
			SecondURL:     tgtCtnt.URL.String(),
			Diff:          differInSecond,
			secondContent: tgtCtnt,
		}
		tgtCtnt, tgtOk = <-tgtCh
		continue
	}

	return nil
}

// objectDifference function finds the difference between all objects
// recursively in sorted order from source and target.
func difference(sourceURL string, sourceCh <-chan *ClientContent, targetURL string, targetCh <-chan *ClientContent, opts mirrorOptions, returnSimilar bool, cancel context.CancelFunc) (diffCh chan diffMessage) {
	diffCh = make(chan diffMessage, 10000)

	go func() {
		defer close(diffCh)

		err := differenceInternal(sourceURL, sourceCh, targetURL, targetCh, opts, returnSimilar, diffCh)
		if err != nil {
			diffCh <- diffMessage{Error: err}
		}
		cancel()
		for range sourceCh {
		}
		for range targetCh {
		}
	}()

	return diffCh
}
