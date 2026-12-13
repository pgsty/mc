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
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minio/cli"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/set"
	"github.com/pgsty/silo-pkg/v3/wildcard"
)

// parseMirrorRoot gives bucket reconciliation, object scans and watches the
// same endpoint spelling. Only an empty bucket and empty key denote a site.
// Never clean a local path or collapse slashes in a named bucket.
func parseMirrorRoot(arg string) (string, ClientURLType) {
	alias, expanded, _ := mustExpandAlias(arg)
	root := newClientURL(expanded)
	if root.Type == objectStorage {
		if bucket, key := url2BucketAndObject(root); bucket == "" && key != "" {
			fatalIf(probe.NewError(BucketNameEmpty{}), "Invalid mirror root.")
		}
		if root.Path == "//" {
			if alias != "" {
				return alias + "/", root.Type
			}
			return strings.TrimSuffix(expanded, "/"), root.Type
		}
	}
	return arg, root.Type
}

//
//   * MIRROR ARGS - VALID CASES
//   =========================
//   mirror(d1..., d2) -> []mirror(d1/f, d2/d1/f)

// checkMirrorSyntax(URLs []string)
func checkMirrorSyntax(ctx context.Context, cliCtx *cli.Context, encKeyDB map[string][]prefixSSEPair) (srcURL, tgtURL string) {
	if len(cliCtx.Args()) != 2 {
		showCommandHelpAndExit(cliCtx, 1) // last argument is exit code.
	}
	parseChecksum(cliCtx)

	// extract URLs.
	URLs := cliCtx.Args()
	srcURL, srcType := parseMirrorRoot(URLs[0])
	tgtURL, dstType := parseMirrorRoot(URLs[1])

	if cliCtx.Bool("force") && cliCtx.Bool("remove") {
		errorIf(errInvalidArgument().Trace(URLs...), "`--force` is deprecated, please use `--overwrite` instead with `--remove` for the same functionality.")
	} else if cliCtx.Bool("force") {
		errorIf(errInvalidArgument().Trace(URLs...), "`--force` is deprecated, please use `--overwrite` instead for the same functionality.")
	}

	// Mirror with preserve option on windows
	// only works for object storage to object storage
	if runtime.GOOS == "windows" && cliCtx.Bool("a") {
		if srcType == fileSystem || dstType == fileSystem {
			errorIf(errInvalidArgument(), "Preserve functionality on windows support object storage to object storage transfer only.")
		}
	}

	/****** Generic rules *******/
	if !cliCtx.Bool("watch") && !cliCtx.Bool("active-active") && !cliCtx.Bool("multi-master") {
		_, srcContent, err := url2Stat(ctx, url2StatOptions{urlStr: srcURL, versionID: "", fileAttr: false, encKeyDB: encKeyDB, timeRef: time.Time{}, isZip: false, ignoreBucketExistsCheck: false})
		if err != nil {
			fatalIf(err.Trace(srcURL), "Unable to stat source `"+srcURL+"`.")
		}

		if !srcContent.Type.IsDir() {
			fatalIf(errInvalidArgument().Trace(srcContent.URL.String(), srcContent.Type.String()), fmt.Sprintf("Source `%s` is not a folder. Only folders are supported by mirror command.", srcURL))
		}

		if srcType == fileSystem && !filepath.IsAbs(srcURL) {
			origSrcURL := srcURL
			var e error
			// Changing relative path to absolute path, if it is a local directory.
			// Save original in case of error
			if srcURL, e = filepath.Abs(srcURL); e != nil {
				srcURL = origSrcURL
			}
		}
	}

	return
}

// Only a strictly nested target has a subtree a copy-only mirror can skip.
// Copying in the reverse direction can write back into the source itself.
func mirrorRootOverlap(src, dst ClientURL) (nestedTarget string, overlap bool, err error) {
	if prefix, within, err := mirrorRootPrefix(src, dst); err != nil || within {
		return prefix, within, err
	}
	_, within, err := mirrorRootPrefix(dst, src)
	return "", within, err
}

// mirrorRootPrefix returns the child's relative listing prefix if it lies
// within root. An empty prefix with within=true denotes identical roots.
func mirrorRootPrefix(root, child ClientURL) (prefix string, within bool, err error) {
	if root.Type != child.Type {
		return "", false, nil
	}
	if root.Type == objectStorage {
		port := ":443"
		if root.Scheme == "http" {
			port = ":80"
		}
		if root.Scheme != child.Scheme || !strings.EqualFold(strings.TrimSuffix(root.Host, port), strings.TrimSuffix(child.Host, port)) {
			return "", false, nil
		}
		// An empty bucket lists the entire endpoint, including for alias//.
		// Bucket boundaries, repeated slashes and dot segments are literal.
		listingPrefix := func(u ClientURL) string {
			if bucket, _ := url2BucketAndObject(&u); bucket == "" {
				return ""
			}
			return appendURLKey(strings.TrimPrefix(u.Path, "/"), "")
		}
		prefix, within = strings.CutPrefix(listingPrefix(child), listingPrefix(root))
		if !within {
			return "", false, nil
		}
		return prefix, true, nil
	}
	return mirrorDirPrefix(root.Path, child.Path)
}

func mirrorDirPrefix(root, child string) (string, bool, error) {
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return "", false, nil // A missing destination cannot contain the source.
	}
	if err != nil {
		return "", false, err
	}

	// EvalSymlinks can return a relative path. Walk from an absolute path
	// so the search continues above the working directory.
	child, err = filepath.Abs(child)
	if err != nil {
		return "", false, err
	}
	// Resolve the nearest existing ancestor before walking up. A symlink can
	// skip entire directories, and the destination may not exist yet.
	var parts []string
	for ; ; child = filepath.Dir(child) {
		_, err := os.Lstat(child)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) || filepath.Dir(child) == child {
			return "", false, err
		}
		parts = append(parts, filepath.Base(child))
	}
	dir, err := filepath.EvalSymlinks(child)
	if err != nil {
		return "", false, err
	}
	// Compare identities so alternate spellings on the volume also match.
	for {
		ancestor, err := os.Stat(dir)
		if err != nil {
			return "", false, err
		}
		if os.SameFile(info, ancestor) {
			if len(parts) == 0 {
				return "", true, nil
			}
			slices.Reverse(parts)
			return strings.Join(parts, "/") + "/", true, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, nil
		}
		parts = append(parts, filepath.Base(dir))
		dir = parent
	}
}

// Match the spelling emitted by the local directory walker, even if the
// destination was supplied in a different case or Unicode normalization.
func mirrorListedPrefix(root, prefix string) (string, error) {
	parts := strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	for i, name := range parts {
		d := mirrorNameDir{path: root}
		other, err := d.localAlias(name)
		if err != nil {
			return "", err
		}
		if other != "" {
			parts[i] = other
		}
		root = filepath.Join(root, parts[i])
	}
	return strings.Join(parts, "/") + "/", nil
}

func matchExcludeOptions(excludeOptions []string, srcSuffix string, typ ClientURLType) bool {
	if typ == fileSystem {
		srcSuffix = strings.TrimPrefix(filepath.ToSlash(srcSuffix), "/")
	}
	name := strings.TrimSuffix(srcSuffix, "/")
	for _, pattern := range excludeOptions {
		if wildcard.Match(pattern, srcSuffix) || (name != srcSuffix && wildcard.Match(pattern, name)) {
			return true
		}
	}
	return false
}

func (opts mirrorOptions) excludesBucket(srcSuffix string) bool {
	bucketName, _, _ := strings.Cut(strings.TrimPrefix(filepath.ToSlash(srcSuffix), "/"), "/")
	if opts.failedBuckets.Contains(bucketName) {
		return true
	}
	for _, pattern := range opts.excludeBuckets {
		if wildcard.Match(pattern, bucketName) {
			return true
		}
	}
	return false
}

func deltaSourceTarget(ctx context.Context, sourceURL, targetURL string, opts mirrorOptions, URLsCh chan<- URLs) {
	// Expand aliases before choosing the directory separator. S3 keys use
	// slashes even when the local filesystem uses backslashes.
	sourceAlias, sourceURL, _ := mustExpandAlias(sourceURL)
	targetAlias, targetURL, _ := mustExpandAlias(targetURL)
	sourceSeparator := string(newClientURL(sourceURL).Separator)
	if !strings.HasSuffix(sourceURL, sourceSeparator) && !strings.HasSuffix(sourceURL, "/") {
		sourceURL += sourceSeparator
	}
	targetSeparator := string(newClientURL(targetURL).Separator)
	if !strings.HasSuffix(targetURL, targetSeparator) && !strings.HasSuffix(targetURL, "/") {
		targetURL += targetSeparator
	}

	defer close(URLsCh)

	sourceClnt, err := newClientFromAlias(sourceAlias, sourceURL)
	if err != nil {
		URLsCh <- URLs{Error: err.Trace(sourceAlias, sourceURL)}
		return
	}

	targetClnt, err := newClientFromAlias(targetAlias, targetURL)
	if err != nil {
		URLsCh <- URLs{Error: err.Trace(targetAlias, targetURL)}
		return
	}

	// Use the same canonical roots as the listing when trimming relative keys.
	sourceRoot, targetRoot := sourceClnt.GetURL(), targetClnt.GetURL()
	targetURL = targetRoot.String()
	if opts.scan == nil && (sourceRoot.Type == fileSystem || targetRoot.Type == fileSystem) {
		opts.scan = &mirrorScan{}
	}

	// List both source and target, compare and return values through channel.
	for diffMsg := range objectDifference(ctx, sourceClnt, targetClnt, opts) {
		if diffMsg.Error != nil {
			// Send all errors through the channel
			URLsCh <- URLs{Error: diffMsg.Error, ErrorCond: differInUnknown}
			continue
		}

		var srcSuffix, tgtSuffix string
		if diffMsg.firstContent != nil {
			srcSuffix = mirrorRelative(sourceRoot, diffMsg.firstContent.URL)
			if opts.nestedTarget != "" && strings.HasPrefix(srcSuffix, opts.nestedTarget) {
				continue
			}
		}
		if diffMsg.secondContent != nil {
			tgtSuffix = mirrorRelative(targetRoot, diffMsg.secondContent.URL)
		}
		source := diffMsg.firstContent
		excluded := opts.excludesBucket(srcSuffix) || opts.excludesBucket(tgtSuffix)
		if source != nil {
			excluded = excluded || matchExcludeOptions(opts.excludeOptions, srcSuffix, sourceRoot.Type) ||
				slices.Contains(opts.excludeStorageClasses, source.StorageClass) ||
				isOlder(source.Time, opts.olderThan) || isNewer(source.Time, opts.newerThan)
		}
		if opts.sourceNames != nil {
			if diffMsg.Diff == differInSecond {
				// The walker deliberately omitted this subtree. Do not open it
				// again to resolve a target-only spelling.
				hidden, err := opts.scan.hides(sourceRoot, tgtSuffix)
				if err != nil {
					URLsCh <- URLs{Error: probe.NewError(err)}
				}
				if hidden || err != nil {
					continue
				}
			}
			if diffMsg.secondContent != nil {
				if err := opts.sourceNames.observeRemote(tgtSuffix, source == nil, opts.localBucketNames); err != nil {
					cond := differInUnknown
					if opts.sourceNames.conflict(tgtSuffix) != nil {
						cond = differInLocalName
					}
					URLsCh <- URLs{Error: probe.NewError(err), ErrorCond: cond}
					continue
				}
			}
			if source != nil && len(opts.normNames) != 0 {
				key := mirrorKey(sourceRoot, srcSuffix)
				if err := opts.sourceNames.checkSource(key); err != nil {
					URLsCh <- URLs{Error: probe.NewError(err), ErrorCond: differInUnknown}
					continue
				}
				local := opts.normNames.mappedKey(sourceRoot.Path, key, true)
				excluded = excluded || matchExcludeOptions(opts.excludeOptions, local, fileSystem)
			}
		}
		if excluded && source != nil {
			opts.watchExcluded.update(mirrorKey(sourceRoot, srcSuffix), true)
		}
		if opts.names != nil {
			// Even an excluded target occupies its local path. An included
			// source must not overwrite it through another spelling.
			if target := diffMsg.secondContent; target != nil {
				opts.names.observe(mirrorKey(targetRoot, tgtSuffix), targetName, target.Type.IsDir())
			}
			if source != nil {
				side := sourceName
				if excluded {
					side = excludedSourceName
				}
				opts.names.observe(mirrorKey(sourceRoot, srcSuffix), side, source.Type.IsDir())
			}
		}
		if excluded {
			continue
		}
		if source != nil && targetRoot.Type == fileSystem && strings.HasSuffix(srcSuffix, "/") && source.Size != 0 {
			key := strings.TrimSuffix(srcSuffix, "/")
			err := fmt.Errorf("directory object %q has size %d and cannot be represented on the filesystem", srcSuffix, source.Size)
			if opts.names != nil {
				opts.names.blocked[key] = err
			}
			URLsCh <- URLs{Error: probe.NewError(err), ErrorCond: differInLocalName}
			continue
		}
		// The bucket pass owns these top-level paths, including a conflicting
		// local file for which mkdir failed. Leave that file in place on --remove.
		if opts.isLocalBucketPath(diffMsg.firstContent, srcSuffix) || opts.isLocalBucketPath(diffMsg.secondContent, tgtSuffix) {
			continue
		}
		// At an alias root, a top-level local directory represents a bucket.
		// Only --exclude-bucket filters that directory itself.
		localBucketDir := opts.localBucketNames != nil && targetRoot.Type == fileSystem && diffMsg.secondContent != nil &&
			diffMsg.secondContent.Type.IsDir() && !strings.Contains(strings.TrimSuffix(filepath.ToSlash(tgtSuffix), "/"), "/")
		if diffMsg.secondContent != nil && !localBucketDir && (matchExcludeOptions(opts.excludeOptions, tgtSuffix, targetRoot.Type) ||
			(opts.names != nil && len(opts.normNames) != 0 && matchExcludeOptions(opts.excludeOptions, opts.normNames.mappedKey(targetRoot.Path, mirrorKey(targetRoot, tgtSuffix), true), targetRoot.Type))) {
			continue
		}
		// A one-sided difference can also mean that the opposite filesystem
		// listing skipped the local entry. It must not trigger a copy or delete.
		var hidden bool
		var lookupErr error
		switch diffMsg.Diff {
		case differInFirst:
			hidden, lookupErr = opts.scan.hidesTarget(targetRoot, srcSuffix, nil)
		case differInSecond:
			// Local removals and file-to-directory replacements consult the
			// completed scan. An early observation depends on listing order.
			if opts.names == nil && opts.sourceNames == nil {
				hidden, lookupErr = opts.scan.hides(sourceRoot, tgtSuffix)
			}
		}
		if lookupErr != nil {
			URLsCh <- URLs{Error: probe.NewError(lookupErr)}
			continue
		}
		if hidden {
			continue
		}

		switch diffMsg.Diff {
		case differInNone:
			// No difference, continue.
		case differInAmbiguousTime:
			// Ordering is an object conflict. Only an included pair can fail the scan.
			err := fmt.Errorf("cannot order active-active versions of %q and %q", source.URL.Path, diffMsg.secondContent.URL.Path)
			URLsCh <- URLs{Error: probe.NewError(err), ErrorCond: differInUnknown}
		case differInType:
			URLsCh <- URLs{Error: errInvalidTarget(diffMsg.SecondURL)}
		case differInSize, differInMetadata, differInAASourceMTime:
			if !opts.isOverwrite && !opts.activeActive {
				// Size or time or etag differs but --overwrite not set.
				URLsCh <- URLs{
					Error:     errOverWriteNotAllowed(diffMsg.SecondURL),
					ErrorCond: diffMsg.Diff,
				}
				continue
			}

			if opts.activeActive && diffMsg.Diff == differInAASourceMTime &&
				sourceRoot.Type == objectStorage && targetRoot.Type == objectStorage && source.mirrorOrigin() != "" {
				pair := URLs{SourceAlias: sourceAlias, TargetAlias: targetAlias, SourceContent: source, TargetContent: diffMsg.secondContent}
				same, e := opts.sameReplica(ctx, pair)
				if e != nil {
					URLsCh <- URLs{Error: e}
					continue
				}
				if same {
					continue
				}
			}
			targetPath := appendURLKey(mirrorKey(targetRoot, targetURL), srcSuffix)
			sourceContent := diffMsg.firstContent
			targetContent := &ClientContent{URL: *newClientURL(targetPath)}
			if targetRoot.Type == fileSystem {
				targetContent.LocalID = diffMsg.secondContent.LocalID
				targetContent.Size = diffMsg.secondContent.Size
				targetContent.Time = diffMsg.secondContent.Time
				targetContent.Type = diffMsg.secondContent.Type
			}
			URLsCh <- URLs{
				SourceAlias:   sourceAlias,
				SourceContent: sourceContent,
				TargetAlias:   targetAlias,
				TargetContent: targetContent,
			}
		case differInFirst:
			targetPath := appendURLKey(mirrorKey(targetRoot, targetURL), srcSuffix)
			sourceContent := diffMsg.firstContent
			targetContent := &ClientContent{URL: *newClientURL(targetPath)}
			// A streaming copy-only listing can miss an existing local alias.
			// Apply its overwrite policy here and carry the observed identity
			// through any wait for a worker and through the transfer.
			if targetRoot.Type == fileSystem && !opts.isRemove && !strings.HasSuffix(srcSuffix, "/") {
				info, e := os.Lstat(targetContent.URL.Path)
				if e == nil && info.Mode().IsRegular() {
					if !opts.isOverwrite && !opts.activeActive {
						continue
					}
					targetContent.LocalID, e = listedMirrorID(targetContent.URL.Path, info)
					targetContent.Type, targetContent.Size, targetContent.Time = info.Mode(), info.Size(), info.ModTime()
				}
				if e != nil && !os.IsNotExist(e) && !errors.Is(e, syscall.ENOTDIR) {
					URLsCh <- URLs{Error: probe.NewError(e), ErrorCond: differInLocalName}
					continue
				}
			}

			URLsCh <- URLs{
				SourceAlias:      sourceAlias,
				SourceContent:    sourceContent,
				TargetAlias:      targetAlias,
				TargetContent:    targetContent,
				MirrorCreateOnly: opts.activeActive,
			}
		case differInSecond:
			if !opts.isRemove {
				continue
			}
			URLsCh <- URLs{
				TargetAlias:   targetAlias,
				TargetContent: diffMsg.secondContent,
			}
		default:
			URLsCh <- URLs{
				Error:     errUnrecognizedDiffType(diffMsg.Diff).Trace(diffMsg.FirstURL, diffMsg.SecondURL),
				ErrorCond: diffMsg.Diff,
			}
		}
	}
}

type mirrorOptions struct {
	nestedTarget                                          string // literal destination subtree excluded from a copy-only source
	watchExcluded                                         *mirrorExcludedNames
	localRoot                                             *os.Root
	includeEmptyDirs                                      bool
	scan                                                  *mirrorScan
	names                                                 *mirrorNames
	sourceNames                                           *mirrorNames
	normNames                                             mirrorNormNames
	localBucketNames                                      set.StringSet
	failedBuckets                                         set.StringSet
	preserveBuckets                                       bool
	isFake, isOverwrite, activeActive                     bool
	isWatch, isRemove, isMetadata                         bool
	isRetriable                                           bool
	isSummary                                             bool
	skipErrors                                            bool
	excludeOptions, excludeStorageClasses, excludeBuckets []string
	encKeyDB                                              map[string][]prefixSSEPair
	md5, disableMultipart                                 bool
	olderThan, newerThan                                  string
	storageClass                                          string
	userMetadata                                          map[string]string
	checksum                                              minio.ChecksumType
	sourceListingOnly                                     bool
	maxWorkers                                            int
}

func (opts *mirrorOptions) isLocalBucketPath(content *ClientContent, suffix string) bool {
	return opts.localBucketNames != nil && content != nil && content.URL.Type == fileSystem &&
		opts.localBucketNames.Contains(strings.TrimSuffix(filepath.ToSlash(suffix), "/"))
}

// Prepares urls that need to be copied or removed based on requested options.
func prepareMirrorURLs(ctx context.Context, sourceURL, targetURL string, opts mirrorOptions) <-chan URLs {
	URLsCh := make(chan URLs)
	go deltaSourceTarget(ctx, sourceURL, targetURL, opts, URLsCh)
	return URLsCh
}
