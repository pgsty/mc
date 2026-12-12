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
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/dustin/go-humanize"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/tags"
	"github.com/pgsty/silo-pkg/v3/env"
)

// Check if the passed URL represents a folder. It may or may not exist yet.
// If it exists, we can easily check if it is a folder, if it doesn't exist,
// we can guess if the url is a folder from how it looks.
func isAliasURLDir(ctx context.Context, aliasURL string, keys map[string][]prefixSSEPair, timeRef time.Time, ignoreBucketExists bool) (bool, *ClientContent) {
	// If the target url exists, check if it is a directory
	// and return immediately.
	_, targetContent, err := url2Stat(ctx, url2StatOptions{
		urlStr:                  aliasURL,
		versionID:               "",
		fileAttr:                false,
		encKeyDB:                keys,
		timeRef:                 timeRef,
		isZip:                   false,
		ignoreBucketExistsCheck: ignoreBucketExists,
	})
	if err == nil {
		return targetContent.Type.IsDir(), targetContent
	}

	_, expandedURL, _ := mustExpandAlias(aliasURL)

	// Check if targetURL is an FS or S3 aliased url
	if expandedURL == aliasURL {
		// This is an FS url, check if the url has a separator at the end
		return strings.HasSuffix(aliasURL, string(filepath.Separator)), targetContent
	}

	// This is an S3 url, then:
	//   *) If alias format is specified, return false
	//   *) If alias/bucket is specified, return true
	//   *) If alias/bucket/prefix, check if prefix has
	//       has a trailing slash.
	pathURL := filepath.ToSlash(aliasURL)
	fields := strings.Split(pathURL, "/")
	switch len(fields) {
	// Nothing or alias format
	case 0, 1:
		return false, targetContent
	// alias/bucket format
	case 2:
		return true, targetContent
	} // default case..

	// alias/bucket/prefix format
	return strings.HasSuffix(pathURL, "/"), targetContent
}

// getSourceStreamMetadataFromURL gets a reader from URL.
func getSourceStreamMetadataFromURL(ctx context.Context, aliasedURL, versionID string, timeRef time.Time, encKeyDB map[string][]prefixSSEPair, zip bool) (reader io.ReadCloser,
	content *ClientContent, err *probe.Error,
) {
	alias, urlStrFull, _, err := expandAlias(aliasedURL)
	if err != nil {
		return nil, nil, err.Trace(aliasedURL)
	}
	if !timeRef.IsZero() {
		_, content, err := url2Stat(ctx, url2StatOptions{urlStr: aliasedURL, timeRef: timeRef, headOnly: true})
		if err != nil {
			return nil, nil, err
		}
		versionID = content.VersionID
	}
	return getSourceStream(ctx, alias, urlStrFull, getSourceOpts{
		GetOptions: GetOptions{
			SSE:       getSSE(aliasedURL, encKeyDB[alias]),
			VersionID: versionID,
			Zip:       zip,
		},
	})
}

type getSourceOpts struct {
	GetOptions
	preserve bool
}

// getSourceStreamFromURL gets a reader from URL.
func getSourceStreamFromURL(ctx context.Context, urlStr string, encKeyDB map[string][]prefixSSEPair, opts getSourceOpts) (reader io.ReadCloser, err *probe.Error) {
	alias, urlStrFull, _, err := expandAlias(urlStr)
	if err != nil {
		return nil, err.Trace(urlStr)
	}
	opts.SSE = getSSE(urlStr, encKeyDB[alias])
	reader, _, err = getSourceStream(ctx, alias, urlStrFull, opts)
	return reader, err
}

// Verify if reader is a generic ReaderAt
func isReadAt(reader io.Reader) (ok bool) {
	var v *os.File
	v, ok = reader.(*os.File)
	if ok {
		// Stdin, Stdout and Stderr all have *os.File type
		// which happen to also be io.ReaderAt compatible
		// we need to add special conditions for them to
		// be ignored by this function.
		if slices.Contains([]string{
			"/dev/stdin",
			"/dev/stdout",
			"/dev/stderr",
		}, v.Name()) {
			ok = false
		}
	}
	return
}

// getSourceStream gets a reader from URL.
func getSourceStream(ctx context.Context, alias, urlStr string, opts getSourceOpts) (reader io.ReadCloser, content *ClientContent, err *probe.Error) {
	sourceClnt, err := newClientFromAlias(alias, urlStr)
	if err != nil {
		return nil, nil, err.Trace(alias, urlStr)
	}

	reader, content, err = sourceClnt.Get(ctx, opts.GetOptions)
	if err != nil {
		return nil, nil, err.Trace(alias, urlStr)
	}

	return reader, content, nil
}

// putTargetRetention sets retention headers if any
func putTargetRetention(ctx context.Context, alias, urlStr string, metadata map[string]string) *probe.Error {
	targetClnt, err := newClientFromAlias(alias, urlStr)
	if err != nil {
		return err.Trace(alias, urlStr)
	}
	lockModeStr, ok := metadata[AmzObjectLockMode]
	lockMode := minio.RetentionMode("")
	if ok {
		lockMode = minio.RetentionMode(lockModeStr)
		delete(metadata, AmzObjectLockMode)
	}

	retainUntilDateStr, ok := metadata[AmzObjectLockRetainUntilDate]
	retainUntilDate := timeSentinel
	if ok {
		delete(metadata, AmzObjectLockRetainUntilDate)
		if t, e := time.Parse(time.RFC3339, retainUntilDateStr); e == nil {
			retainUntilDate = t.UTC()
		}
	}
	if err := targetClnt.PutObjectRetention(ctx, "", lockMode, retainUntilDate, false); err != nil {
		return err.Trace(alias, urlStr)
	}
	return nil
}

// putTargetStream writes to URL from Reader.
func putTargetStream(ctx context.Context, alias, urlStr, mode, until, legalHold string, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (int64, *probe.Error) {
	targetClnt, err := newClientFromAlias(alias, urlStr)
	if err != nil {
		return 0, err.Trace(alias, urlStr)
	}

	if mode != "" {
		opts.metadata[AmzObjectLockMode] = mode
	}
	if until != "" {
		opts.metadata[AmzObjectLockRetainUntilDate] = until
	}
	if legalHold != "" {
		opts.metadata[AmzObjectLockLegalHold] = legalHold
	}

	n, err := targetClnt.Put(ctx, reader, size, progress, opts)
	if err != nil {
		return n, err.Trace(alias, urlStr)
	}
	return n, nil
}

// putTargetStreamWithURL writes to URL from reader. If length=-1, read until EOF.
func putTargetStreamWithURL(urlStr string, reader io.Reader, size int64, opts PutOptions) (int64, *probe.Error) {
	alias, urlStrFull, _, err := expandAlias(urlStr)
	if err != nil {
		return 0, err.Trace(alias, urlStr)
	}
	contentType := guessURLContentType(urlStr)
	if opts.metadata == nil {
		opts.metadata = map[string]string{}
	}
	opts.metadata["Content-Type"] = contentType
	return putTargetStream(context.Background(), alias, urlStrFull, "", "", "", reader, size, nil, opts)
}

// copySourceToTargetURL copies to targetURL from source.
func copySourceToTargetURL(ctx context.Context, alias, urlStr, source, sourceVersionID, mode, until, legalHold string, size int64, progress io.Reader, opts CopyOptions) *probe.Error {
	targetClnt, err := newClientFromAlias(alias, urlStr)
	if err != nil {
		return err.Trace(alias, urlStr)
	}

	opts.versionID = sourceVersionID
	opts.size = size
	opts.metadata[AmzObjectLockMode] = mode
	opts.metadata[AmzObjectLockRetainUntilDate] = until
	opts.metadata[AmzObjectLockLegalHold] = legalHold

	err = targetClnt.Copy(ctx, source, opts, progress)
	if err != nil {
		return err.Trace(alias, urlStr)
	}
	return nil
}

func filterMetadata(metadata map[string]string) map[string]string {
	newMetadata := map[string]string{}
	for k, v := range metadata {
		if httpguts.ValidHeaderFieldName(k) && httpguts.ValidHeaderFieldValue(v) {
			newMetadata[k] = v
		}
	}
	for k := range metadata {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), http.CanonicalHeaderKey(serverEncryptionKeyPrefix)) {
			delete(newMetadata, k)
		}
	}
	return newMetadata
}

// LIST returns full header names in UserMetadata. For HEAD and GET the
// full names are in Metadata and UserMetadata is a second, prefix-stripped
// view that can alias real headers (e.g. X-Amz-Meta-Content-Type).
func copySourceHeaders(c *ClientContent) map[string]string {
	if len(c.Metadata) != 0 {
		return c.Metadata
	}
	return c.UserMetadata
}

// Only forward writable S3 metadata. In particular, X-Amz-Tagging-Count is
// a response header, while X-Amz-Meta-X-Amz-Tagging-Count is user data.
func collectCopyMetadata(m map[string]string, c *ClientContent) {
	for k, v := range copySourceHeaders(c) {
		key := http.CanonicalHeaderKey(k)
		if c.URL.Type == objectStorage {
			switch key {
			case "Content-Type", "Content-Disposition", "Content-Encoding", "Content-Language", "Cache-Control",
				"Expires", "X-Amz-Website-Redirect-Location", AmzObjectLockLegalHold, AmzObjectLockMode, AmzObjectLockRetainUntilDate:
			default:
				if !strings.HasPrefix(key, copyMetaPrefix) && !strings.HasPrefix(key, "X-Minio-Meta-") {
					continue
				}
			}
		}
		m[key] = v
	}
}

func copyMetadata(source, target *ClientContent) map[string]string {
	m := make(map[string]string, len(copySourceHeaders(source))+len(target.UserMetadata))
	collectCopyMetadata(m, source)
	for k, v := range target.Metadata {
		m[http.CanonicalHeaderKey(k)] = v
	}
	mergeCopyAttributes(m, target.UserMetadata)
	return m
}

const copyMetaPrefix = "X-Amz-Meta-"

// isCopyHeader distinguishes HTTP headers from short --attr keys.
// The caller provides a canonical header name.
func isCopyHeader(key string) bool {
	switch key {
	case "Content-Type", "Content-Disposition", "Content-Encoding", "Content-Language", "Cache-Control", "Expires",
		"X-Amz-Tagging", AmzObjectLockLegalHold, AmzObjectLockMode, AmzObjectLockRetainUntilDate:
		return true
	}
	if strings.HasPrefix(key, copyMetaPrefix) || strings.HasPrefix(key, "X-Minio-") {
		return true
	}
	if !strings.HasPrefix(key, "X-Amz-") {
		return false
	}
	// The SDK treats some X-Amz-* extensions as user metadata. Ask it
	// about these uncommon names instead of duplicating its allowlist.
	h := minio.PutObjectOptions{UserMetadata: map[string]string{key: "1"}}.Header()
	return h.Get(key) != ""
}

// CopyObject strips the first X-Amz-Meta- and interprets names such as
// Content-Type as HTTP headers. PUT and multipart initiation keep them distinct.
func needsMetadataStream(values map[string]string) bool {
	for k := range values {
		if bare, ok := strings.CutPrefix(http.CanonicalHeaderKey(k), copyMetaPrefix); ok && isCopyHeader(bare) {
			return true
		}
	}
	return false
}

// Resolve short --attr names to their wire names before comparing or
// transferring. An explicitly prefixed attribute wins over a short one.
func mergeCopyAttributes(metadata, attrs map[string]string) {
	for k, v := range attrs {
		key := http.CanonicalHeaderKey(k)
		if bare, prefixed := strings.CutPrefix(key, copyMetaPrefix); prefixed {
			// Only a conflicting short name needs classification. A real
			// header such as Content-Type must coexist with its namesake.
			if _, exists := metadata[bare]; exists && !isCopyHeader(bare) {
				delete(metadata, bare)
			}
		} else if !isCopyHeader(key) {
			delete(metadata, key)
			key = copyMetaPrefix + key
			if _, explicit := attrs[key]; explicit {
				continue
			}
		}
		metadata[key] = strings.Trim(v, " \t")
	}
}

// Transfer metadata belongs to an exact object, including when the key
// ends in '/'. A prefix lookup cannot supply its headers or tags.
func statCopySource(ctx context.Context, alias string, source *ClientContent, sse encrypt.ServerSide, withTags bool) (*ClientContent, *probe.Error) {
	clnt, err := newClientFromAlias(alias, source.URL.String())
	if err != nil {
		return nil, err
	}
	if s3, ok := clnt.(*S3Client); ok {
		bucket, key := s3.url2BucketAndObject()
		opts := minio.StatObjectOptions{ServerSideEncryption: sse, VersionID: source.VersionID}
		if withTags {
			opts.Set("X-Amz-Tagging-Directive", "ACCESS")
		}
		return s3.getObjectStat(ctx, bucket, key, opts)
	}
	return clnt.Stat(ctx, StatOptions{preserve: true})
}

// Don't let mv delete the source if a server reports tags but omits
// some or all of them from a GET or HEAD with tag access.
func setCopyTags(metadata map[string]string, content *ClientContent, knownCount string) *probe.Error {
	count := content.Metadata["X-Amz-Tagging-Count"]
	if count == "" {
		count = knownCount
	}
	if count != "" && count != strconv.Itoa(len(content.Tags)) {
		return probe.NewError(errors.New("incomplete source object tags"))
	}
	if len(content.Tags) > 0 {
		tagSet, err := tags.NewTags(content.Tags, true)
		if err != nil {
			return probe.NewError(err)
		}
		metadata["X-Amz-Tagging"] = tagSet.String()
	}
	return nil
}

// uploadSourceToTargetURL uploads to targetURL from source.
func uploadSourceToTargetURL(ctx context.Context, uploadOpts uploadSourceToTargetURLOpts) URLs {
	sourceAlias := uploadOpts.urls.SourceAlias
	sourceURL := uploadOpts.urls.SourceContent.URL
	sourceVersion := uploadOpts.urls.SourceContent.VersionID
	targetAlias := uploadOpts.urls.TargetAlias
	targetURL := uploadOpts.urls.TargetContent.URL
	length := uploadOpts.urls.SourceContent.Size
	sourcePath := sourceAlias + mirrorKey(sourceURL, sourceURL.Path)
	targetPath := targetAlias + mirrorKey(targetURL, targetURL.Path)

	srcSSE := getSSE(sourcePath, uploadOpts.encKeyDB[sourceAlias])
	tgtSSE := getSSE(targetPath, uploadOpts.encKeyDB[targetAlias])

	var err *probe.Error
	var mode, until, legalHold string

	// add object retention fields in metadata for target, if target wants
	// to override defaults from source, usually happens in `cp` command.
	// for the most part source metadata is copied over.
	if uploadOpts.urls.TargetContent.RetentionEnabled {
		m := minio.RetentionMode(strings.ToUpper(uploadOpts.urls.TargetContent.RetentionMode))
		if !m.IsValid() {
			return uploadOpts.urls.WithError(probe.NewError(errors.New("invalid retention mode")).Trace(targetURL.String()))
		}

		var dur uint64
		var unit minio.ValidityUnit
		dur, unit, err = parseRetentionValidity(uploadOpts.urls.TargetContent.RetentionDuration)
		if err != nil {
			return uploadOpts.urls.WithError(err.Trace(targetURL.String()))
		}

		mode = uploadOpts.urls.TargetContent.RetentionMode

		until, err = getRetainUntilDate(dur, unit)
		if err != nil {
			return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
		}
	}

	// add object legal hold fields in metadata for target, if target wants
	// to override defaults from source, usually happens in `cp` command.
	// for the most part source metadata is copied over.
	if uploadOpts.urls.TargetContent.LegalHoldEnabled {
		switch minio.LegalHoldStatus(uploadOpts.urls.TargetContent.LegalHold) {
		case minio.LegalHoldDisabled:
		case minio.LegalHoldEnabled:
		default:
			return uploadOpts.urls.WithError(errInvalidArgument().Trace(uploadOpts.urls.TargetContent.LegalHold))
		}
		legalHold = uploadOpts.urls.TargetContent.LegalHold
	}

	source, target := uploadOpts.urls.SourceContent, uploadOpts.urls.TargetContent
	// A local empty directory represents a zero-byte marker. A remote key
	// ending in '/' can carry both object data and metadata.
	localDirMarker := sourceURL.Type == fileSystem && length == 0 && source.Type.IsDir()
	canCopy := !localDirMarker && sourceAlias == targetAlias && !uploadOpts.isZip && !uploadOpts.urls.checksum.IsSet()

	// A stream or multipart upload must reproduce the implicit COPY tags
	// unless the caller supplied a replacement, including --tags="".
	_, tagsSet := target.Metadata["X-Amz-Tagging"]
	_, tagsAttr := target.UserMetadata["X-Amz-Tagging"]
	// A preserved download also requests the source tags.
	copyTags := sourceURL.Type == objectStorage &&
		(uploadOpts.preserve || sourceAlias == targetAlias && !uploadOpts.isZip) && !tagsSet && !tagsAttr
	knownCount := source.Metadata["X-Amz-Tagging-Count"]

	// Only single-part CopyObject strips X-Amz-Meta- from user headers.
	// A known collision can go straight to GET without a preliminary HEAD.
	multipart := canCopy && sourceURL.Type == objectStorage && !source.RetentionEnabled &&
		useMultipartCopy(length, uploadOpts.urls.DisableMultipart)
	if canCopy && !multipart && (needsMetadataStream(copySourceHeaders(source)) || needsMetadataStream(target.UserMetadata)) {
		canCopy = false
	}

	// A LIST or watch event may lack headers. An existing HEAD is sufficient
	// unless multipart copy also needs the values of the reported tags.
	needMetadata := multipart || uploadOpts.preserve && (canCopy || localDirMarker || source.RetentionEnabled)
	haveMetadata := sourceURL.Type == objectStorage && len(source.Metadata) != 0 && source.UserMetadata != nil
	needTags := multipart && copyTags && knownCount != "" && knownCount != "0"
	if needMetadata && !haveMetadata || needTags {
		source, err = statCopySource(ctx, sourceAlias, source, srcSSE, multipart && copyTags)
		if err != nil {
			return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
		}
		if knownCount == "" {
			knownCount = source.Metadata["X-Amz-Tagging-Count"]
		}
		if canCopy && !multipart && needsMetadataStream(copySourceHeaders(source)) {
			canCopy = false
		}
	}

	if uploadOpts.urls.SourceContent.RetentionEnabled {
		err = putTargetRetention(ctx, targetAlias, targetURL.String(), copyMetadata(source, target))
		return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
	}

	if canCopy {
		metadata := copyMetadata(source, target)
		if multipart && copyTags {
			if err := setCopyTags(metadata, source, knownCount); err != nil {
				return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
			}
		}
		sourcePath := mirrorKey(sourceURL, sourceURL.Path)
		opts := CopyOptions{
			mirrorLocal:      uploadOpts.mirrorLocal,
			srcSSE:           srcSSE,
			tgtSSE:           tgtSSE,
			metadata:         filterMetadata(metadata),
			disableMultipart: uploadOpts.urls.DisableMultipart,
			isPreserve:       uploadOpts.preserve,
			storageClass:     uploadOpts.urls.TargetContent.StorageClass,
		}

		err = copySourceToTargetURL(ctx, targetAlias, targetURL.String(), sourcePath, sourceVersion, mode, until,
			legalHold, length, uploadOpts.progress, opts)
	} else {
		// Proceed with regular stream copy.
		var (
			content *ClientContent
			reader  io.ReadCloser
		)

		if localDirMarker {
			content = source
			reader = io.NopCloser(strings.NewReader(""))
		} else {
			reader, content, err = getSourceStream(ctx, sourceAlias, sourceURL.String(), getSourceOpts{
				GetOptions: GetOptions{
					VersionID: sourceVersion,
					SSE:       srcSSE,
					Zip:       uploadOpts.isZip,
					Preserve:  copyTags || sourceURL.Type == fileSystem && uploadOpts.preserve,
				},
			})
			if err != nil {
				return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
			}
		}
		defer reader.Close()

		if uploadOpts.updateProgressTotal && content.Size >= 0 {
			pg, ok := uploadOpts.progress.(*progressBar)
			if ok {
				pg.SetTotal(content.Size)
			}
		}

		metadata := copyMetadata(content, target)
		if copyTags {
			if err := setCopyTags(metadata, content, knownCount); err != nil {
				return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
			}
		}

		var e error
		var multipartSize uint64
		var multipartThreads int
		var v string
		if uploadOpts.multipartSize == "" {
			v = env.Get("MC_UPLOAD_MULTIPART_SIZE", "")
		} else {
			v = uploadOpts.multipartSize
		}
		if v != "" {
			multipartSize, e = humanize.ParseBytes(v)
			if e != nil {
				return uploadOpts.urls.WithError(probe.NewError(e))
			}
		}

		if uploadOpts.multipartThreads == "" {
			multipartThreads, e = strconv.Atoi(env.Get("MC_UPLOAD_MULTIPART_THREADS", "4"))
		} else {
			multipartThreads, e = strconv.Atoi(uploadOpts.multipartThreads)
		}
		if e != nil {
			return uploadOpts.urls.WithError(probe.NewError(e))
		}

		putOpts := PutOptions{
			mirrorLocal:      uploadOpts.mirrorLocal,
			metadata:         filterMetadata(metadata),
			sse:              tgtSSE,
			storageClass:     uploadOpts.urls.TargetContent.StorageClass,
			md5:              uploadOpts.urls.MD5,
			disableMultipart: uploadOpts.urls.DisableMultipart,
			isPreserve:       uploadOpts.preserve,
			multipartSize:    multipartSize,
			multipartThreads: uint(multipartThreads),
			ifNotExists:      uploadOpts.ifNotExists,
			checksum:         uploadOpts.urls.checksum,
		}

		if isReadAt(reader) || length == 0 {
			_, err = putTargetStream(ctx, targetAlias, targetURL.String(), mode, until,
				legalHold, reader, length, uploadOpts.progress, putOpts)
		} else {
			_, err = putTargetStream(ctx, targetAlias, targetURL.String(), mode, until,
				legalHold, io.LimitReader(reader, length), length, uploadOpts.progress, putOpts)
		}
	}
	if err != nil {
		return uploadOpts.urls.WithError(err.Trace(sourceURL.String()))
	}

	return uploadOpts.urls.WithError(nil)
}

// newClientFromAlias gives a new client interface for matching
// alias entry in the mc config file. If no matching host config entry
// is found, fs client is returned.
func newClientFromAlias(alias, urlStr string) (Client, *probe.Error) {
	alias, _, hostCfg, err := expandAlias(alias)
	if err != nil {
		return nil, err.Trace(alias, urlStr)
	}

	if hostCfg == nil {
		// No matching host config. So we treat it like a
		// filesystem.
		fsClient, fsErr := fsNew(urlStr)
		if fsErr != nil {
			return nil, fsErr.Trace(alias, urlStr)
		}
		return fsClient, nil
	}

	s3Config := NewS3Config(alias, urlStr, hostCfg)
	s3Client, err := S3New(s3Config)
	if err != nil {
		return nil, err.Trace(alias, urlStr)
	}
	return s3Client, nil
}

// urlRgx - verify if aliased url is real URL.
var urlRgx = regexp.MustCompile("^https?://")

// newClient gives a new client interface
func newClient(aliasedURL string) (Client, *probe.Error) {
	alias, urlStrFull, hostCfg, err := expandAlias(aliasedURL)
	if err != nil {
		return nil, err.Trace(aliasedURL)
	}
	// Verify if the aliasedURL is a real URL, fail in those cases
	// indicating the user to add alias.
	if hostCfg == nil && urlRgx.MatchString(aliasedURL) {
		return nil, errInvalidAliasedURL(aliasedURL).Trace(aliasedURL)
	}
	return newClientFromAlias(alias, urlStrFull)
}

// ParseForm parses a http.Request form and populates the array
func ParseForm(r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		return err
	}
	for k, v := range r.PostForm {
		if _, ok := r.Form[k]; !ok {
			r.Form[k] = v
		}
	}
	return nil
}

type uploadSourceToTargetURLOpts struct {
	mirrorLocal         *mirrorPublication
	urls                URLs
	progress            io.Reader
	encKeyDB            map[string][]prefixSSEPair
	preserve, isZip     bool
	multipartSize       string
	multipartThreads    string
	updateProgressTotal bool
	ifNotExists         bool
}
