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
	differInAmbiguousTime            // active-active objects cannot be safely ordered
)

func (d differType) String() string {
	switch d {
	case differInAmbiguousTime:
		return "ambiguous-time"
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
	if len(metadata) == 0 {
		return ""
	}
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

func (o *ClientContent) mirrorOrigin() string {
	if stamp := getSourceModTimeKey(o.UserMetadata); stamp != "" {
		return stamp
	}
	return getSourceModTimeKey(o.Metadata)
}

// The upload time of a replica is not a new data change. In an active-active
// pair, compare both sides using the original timestamps, even after a restart.
// One-way scans retain their existing local modification time lower bound.
func mirrorModTime(o *ClientContent, active bool) time.Time {
	stamp := getSourceModTimeKey(o.UserMetadata)
	if active && stamp == "" {
		stamp = getSourceModTimeKey(o.Metadata)
	}
	if stamp == "" || o.Time.IsZero() {
		return o.Time
	}
	origin, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return time.Time{}
	}
	if active || origin.After(o.Time) {
		return origin
	}
	return o.Time
}

func compareMirrorObjects(src, dst *ClientContent, opts mirrorOptions) differType {
	if src.Type.IsRegular() != dst.Type.IsRegular() {
		return differInType
	}
	active := opts.activeActive && src.URL.Type == objectStorage && dst.URL.Type == objectStorage
	a, b := mirrorModTime(src, active), mirrorModTime(dst, active)
	if active {
		// A different length alone cannot identify the newer side.
		if a.IsZero() || b.IsZero() || a.Equal(b) && src.Size != dst.Size {
			return differInAmbiguousTime
		}
		if !a.After(b) {
			return differInNone
		}
	}
	switch {
	case src.Size != dst.Size:
		return differInSize
	case !a.IsZero() && !b.IsZero() && a.After(b):
		return differInAASourceMTime
	case mirrorMetadataDiffers(src, dst, opts):
		return differInMetadata
	}
	return differInNone
}

// Compare the effective copy headers that round trip through a listing.
// Expiry, redirect, lock state and active-active timestamps are separate.
func collectMirrorMetadata(m map[string]string, c *ClientContent, attrs map[string]string) {
	collectCopyMetadata(m, c)
	mergeCopyAttributes(m, attrs)
	for key, value := range m {
		switch key {
		case "Content-Type":
			if value == "" {
				m[key] = "application/octet-stream"
			}
		case "Content-Disposition", "Content-Encoding", "Content-Language", "Cache-Control":
			if value == "" {
				delete(m, key)
			}
		default:
			if key == activeActiveSourceModTimeKey || !strings.HasPrefix(key, copyMetaPrefix) && !strings.HasPrefix(key, "X-Minio-Meta-") {
				delete(m, key)
			}
		}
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
	active := opts.activeActive && sourceClnt.GetURL().Type == objectStorage && targetClnt.GetURL().Type == objectStorage
	listOpts := ListOptions{Recursive: true, WithMetadata: opts.isMetadata || active, IncludeEmptyDirs: opts.includeEmptyDirs, mirrorScan: opts.scan, skipMirrorErrors: opts.skipErrors && opts.scan != nil}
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
			// difference drains both inputs, even on error. Dropping a
			// cancellation here would turn an incomplete list into EOF
			// and authorize creation or removal on the other endpoint.
			sendError := func(err *probe.Error) {
				ch <- &ClientContent{Err: err}
			}
			buckets, err := client.ListBuckets(ctx)
			if err != nil {
				if allowMissing && errors.As(err.ToGoError(), &PathNotFound{}) {
					return // A new local mirror destination has no bucket directories yet.
				}
				sendError(err)
				return
			}
			// The bucket diff compares bare names. A recursive filesystem listing
			// sorts directory keys with a trailing slash (e.g. a.b/ before a/).
			slices.SortFunc(buckets, func(a, b *ClientContent) int {
				return strings.Compare(a.URL.Path, b.URL.Path)
			})
			// Bucket actions can run as soon as the first difference arrives.
			// Validate the entire sorted inventory before exposing any of it.
			for i := 1; i < len(buckets); i++ {
				if buckets[i-1].URL.Path == buckets[i].URL.Path {
					sendError(probe.NewError(errors.New("duplicate bucket in mirror listing")).Trace(buckets[i].URL.Path))
					return
				}
			}
			for _, b := range buckets {
				select {
				case <-ctx.Done():
					sendError(probe.NewError(ctx.Err()))
					return
				case ch <- b:
				}
			}
		}()
		return ch
	}
	opts.includeEmptyDirs = false // Bucket names form a flat namespace.
	opts.activeActive = false     // Bucket creation times are not object version times.
	sourceURL, targetURL := sourceClnt.GetURL(), targetClnt.GetURL()
	sourceCh := list(sourceClnt, false)
	targetCh := list(targetClnt, targetURL.Type == fileSystem && !opts.isRemove)
	// The object scan also needs the names of buckets already present on both sides.
	return difference(sourceURL.String(), sourceCh, targetURL.String(), targetCh, opts, opts.localBucketNames != nil || opts.preserveBuckets, cancel)
}

// A repeated or out-of-order remote key can turn a match into a deletion.
// Reject the listing instead of guessing which rows are safe to replay. Save
// only the path, since the caller can hand the entry to a concurrent copy.
func diffReader(ch <-chan *ClientContent, side string) func() (*ClientContent, bool) {
	var last string
	return func() (*ClientContent, bool) {
		c, ok := <-ch
		if ok && c.Err == nil && c.URL.Type == objectStorage {
			if c.URL.Path <= last {
				err := errors.New(side + " listing contains duplicate or out-of-order keys")
				return &ClientContent{Err: probe.NewError(err).Trace(last, c.URL.Path)}, true
			}
			last = c.URL.Path
		}
		return c, ok
	}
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
	nextSource, nextTarget := diffReader(srcCh, "source"), diffReader(tgtCh, "target")
	srcCtnt, srcOk := nextSource()
	tgtCtnt, tgtOk := nextTarget()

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
			tgtCtnt, tgtOk = nextTarget()
			continue
		}

		// The same for target
		if tgtEOF {
			diffCh <- diffMessage{
				FirstURL:     srcCtnt.URL.String(),
				Diff:         differInFirst,
				firstContent: srcCtnt,
			}
			srcCtnt, srcOk = nextSource()
			continue
		}

		srcSuffix := strings.TrimPrefix(mirrorKey(srcCtnt.URL, srcCtnt.URL.String()), sourceURL)
		tgtSuffix := strings.TrimPrefix(mirrorKey(tgtCtnt.URL, tgtCtnt.URL.String()), targetURL)

		if !utf8.ValidString(srcSuffix) {
			// Error. Keys must be valid UTF-8.
			diffCh <- diffMessage{Error: errInvalidSource(srcCtnt.URL.String()).Trace()}
			srcCtnt, srcOk = nextSource()
			continue
		}
		if !utf8.ValidString(tgtSuffix) {
			// Error. Keys must be valid UTF-8.
			diffCh <- diffMessage{Error: errInvalidTarget(tgtCtnt.URL.String()).Trace()}
			tgtCtnt, tgtOk = nextTarget()
			continue
		}

		// Both input streams are sorted by the bytes of their relative keys.
		if tgtSuffix > srcSuffix {
			diffCh <- diffMessage{
				FirstURL:     srcCtnt.URL.String(),
				Diff:         differInFirst,
				firstContent: srcCtnt,
			}
			srcCtnt, srcOk = nextSource()
			continue
		}
		if tgtSuffix == srcSuffix {
			kind := compareMirrorObjects(srcCtnt, tgtCtnt, opts)
			if kind != differInNone || returnSimilar {
				diffCh <- diffMessage{
					FirstURL: srcCtnt.URL.String(), SecondURL: tgtCtnt.URL.String(),
					Diff:         kind,
					firstContent: srcCtnt, secondContent: tgtCtnt,
				}
			}
			srcCtnt, srcOk = nextSource()
			tgtCtnt, tgtOk = nextTarget()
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
			tgtCtnt, tgtOk = nextTarget()
			continue
		}
		// Differ in second
		diffCh <- diffMessage{
			SecondURL:     tgtCtnt.URL.String(),
			Diff:          differInSecond,
			secondContent: tgtCtnt,
		}
		tgtCtnt, tgtOk = nextTarget()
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
