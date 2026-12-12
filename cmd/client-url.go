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
	"bytes"
	"context"
	"errors"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/mimedb"
)

// ClientURL url client url structure
type ClientURL struct {
	Type            ClientURLType
	Scheme          string
	Host            string
	Path            string
	SchemeSeparator string
	Separator       rune
}

// ClientURLType - enum of different url types
type ClientURLType int

// url2StatOptions - convert url to stat options
type url2StatOptions struct {
	urlStr, versionID       string
	fileAttr                bool
	encKeyDB                map[string][]prefixSSEPair
	timeRef                 time.Time
	includeVersions         bool
	isZip                   bool
	headOnly                bool
	incomplete              bool
	ignoreBucketExistsCheck bool
}

// enum types
const (
	objectStorage = iota // MinIO and S3 compatible cloud storage
	fileSystem           // POSIX compatible file systems
)

var urlSchemeRE = regexp.MustCompile("^[a-zA-Z]+$")

// Only the first delimiter introduces a scheme. Object keys may contain URLs.
func getScheme(rawurl string) (scheme, path string) {
	if scheme, rest, ok := strings.Cut(rawurl, "://"); ok && urlSchemeRE.MatchString(scheme) {
		return scheme, "//" + rest
	}
	return "", rawurl
}

// Assuming s is of the form [s delimiter s].
// If so, return s, [delimiter]s or return s, s if cutdelimiter == true
// If no delimiter found return s, "".
func splitSpecial(s, delimiter string, cutdelimiter bool) (string, string) {
	i := strings.Index(s, delimiter)
	if i < 0 {
		// if delimiter not found return as is.
		return s, ""
	}
	// if delimiter should be removed, remove it.
	if cutdelimiter {
		return s[0:i], s[i+len(delimiter):]
	}
	// return split strings with delimiter
	return s[0:i], s[i:]
}

// getHost - extract host from authority string, we do not support ftp style username@ yet.
func getHost(authority string) (host string) {
	i := strings.LastIndex(authority, "@")
	if i >= 0 {
		// TODO support, username@password style userinfo, useful for ftp support.
		return
	}
	return authority
}

// newClientURL returns an abstracted URL for filesystems and object storage.
func newClientURL(urlStr string) *ClientURL {
	scheme, rest := getScheme(urlStr)
	if (scheme == "http" || scheme == "https") && strings.HasPrefix(rest, "//") {
		// if rest has '//' prefix, skip them
		authority, urlPath := splitSpecial(rest[2:], "/", false)
		if urlPath == "" {
			urlPath = "/"
		}
		if host := getHost(authority); host != "" {
			return &ClientURL{
				Scheme:          scheme,
				Type:            objectStorage,
				Host:            host,
				Path:            urlPath,
				SchemeSeparator: "://",
				Separator:       '/',
			}
		}
	}
	return &ClientURL{
		Type:      fileSystem,
		Path:      rest,
		Separator: filepath.Separator,
	}
}

// joinURLs join two input urls and returns a url
func joinURLs(url1, url2 *ClientURL) *ClientURL {
	var url1Path, url2Path string
	url1Path = filepath.ToSlash(url1.Path)
	url2Path = filepath.ToSlash(url2.Path)
	if strings.HasSuffix(url1Path, "/") {
		url1.Path = url1Path + strings.TrimPrefix(url2Path, "/")
	} else {
		url1.Path = url1Path + "/" + strings.TrimPrefix(url2Path, "/")
	}
	return url1
}

// Clone the url into a new object.
func (u ClientURL) Clone() ClientURL {
	return ClientURL{
		Type:            u.Type,
		Scheme:          u.Scheme,
		Host:            u.Host,
		Path:            u.Path,
		SchemeSeparator: u.SchemeSeparator,
		Separator:       u.Separator,
	}
}

// String convert URL into its canonical form.
func (u ClientURL) String() string {
	var buf bytes.Buffer
	// if fileSystem no translation needed, return as is.
	if u.Type == fileSystem {
		return u.Path
	}
	// if objectStorage convert from any non standard paths to a supported URL path style.
	if u.Type == objectStorage {
		buf.WriteString(u.Scheme)
		buf.WriteByte(':')
		buf.WriteString("//")
		if h := u.Host; h != "" {
			buf.WriteString(h)
		}
		if u.Path != "" && u.Path[0] != '/' && u.Host != "" {
			buf.WriteByte('/')
		}
		buf.WriteString(u.Path)
	}
	return buf.String()
}

// urlJoinPath Join a path to existing URL.
func urlJoinPath(url1, url2 string) string {
	u1 := newClientURL(url1)
	u2 := newClientURL(url2)
	return joinURLs(u1, u2).String()
}

// appendURLKey appends an already relative key. Its slashes and any URL
// syntax belong to the object name.
func appendURLKey(base, key string) string {
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + key
}

// url2Stat returns stat info for URL - supports bucket, object and a prefixe with or without a trailing slash
func url2Stat(ctx context.Context, opts url2StatOptions) (client Client, content *ClientContent, err *probe.Error) {
	client, err = newClient(opts.urlStr)
	if err != nil {
		return nil, nil, err.Trace(opts.urlStr)
	}
	// A historical body or an exact stat cannot use a prefix as proof
	// of existence: an empty version ID would fetch today's object.
	if opts.headOnly && !opts.timeRef.IsZero() {
		content, err := rewindObject(ctx, client, opts.timeRef)
		if err != nil {
			return nil, nil, err.Trace(opts.urlStr)
		}
		if !opts.fileAttr {
			return client, content, nil
		}
		// stat needs headers omitted by ListObjectVersions. Fetch them
		// by the selected ID, just as for an explicit --version-id.
		opts.versionID, opts.timeRef = content.VersionID, time.Time{}
	}
	alias, _ := url2Alias(opts.urlStr)
	sse := getSSE(opts.urlStr, opts.encKeyDB[alias])

	content, err = client.Stat(ctx, StatOptions{
		preserve:           opts.fileAttr,
		incomplete:         opts.incomplete,
		sse:                sse,
		timeRef:            opts.timeRef,
		includeVersions:    opts.includeVersions,
		versionID:          opts.versionID,
		isZip:              opts.isZip,
		ignoreBucketExists: opts.ignoreBucketExistsCheck,
		headOnly:           opts.headOnly,
	})
	if err != nil {
		return nil, nil, err.Trace(opts.urlStr)
	}
	return client, content, nil
}

// firstURL2Stat returns the stat info of the first object having the specified prefix
func firstURL2Stat(ctx context.Context, prefix string, timeRef time.Time, isZip bool) (client Client, content *ClientContent, err *probe.Error) {
	client, err = newClient(prefix)
	if err != nil {
		return nil, nil, err.Trace(prefix)
	}
	if !timeRef.IsZero() && client.GetURL().Type != objectStorage {
		return nil, nil, probe.NewError(errors.New("--rewind requires an S3 source")).Trace(prefix)
	}
	// The first entry is only a probe. Stop the underlying version
	// iterator before the copy starts its own streaming listing.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	list := objectListOptions(true, false, timeRef)
	list.Count, list.ListZip = 1, isZip
	content = <-client.List(ctx, list)
	if content == nil {
		return nil, nil, probe.NewError(ObjectMissing{timeRef: timeRef}).Trace(prefix)
	}
	if content.Err != nil {
		return nil, nil, content.Err.Trace(prefix)
	}
	return client, content, nil
}

// url2Alias separates alias and path from the URL. Aliased URL is of
// the form alias/path/to/blah.
func url2Alias(aliasedURL string) (alias, path string) {
	// Save aliased url.
	urlStr := aliasedURL

	// Convert '/' on windows to filepath.Separator.
	urlStr = filepath.FromSlash(urlStr)

	if runtime.GOOS == "windows" {
		// Remove '/' prefix before alias if any to support '\\home' alias
		// style under Windows
		urlStr = strings.TrimPrefix(urlStr, string(filepath.Separator))
	}

	// Remove everything after alias (i.e. after '/').
	urlParts := strings.SplitN(urlStr, string(filepath.Separator), 2)
	if len(urlParts) == 2 {
		// Convert windows style path separator to Unix style.
		return urlParts[0], urlParts[1]
	}
	return urlParts[0], ""
}

// S3 removal must stay within the bucket the caller actually named. Alias
// expansion also accepts URL-shaped paths, so the resolved URL alone cannot
// establish intent to remove an entire site.
func classifyS3Removal(raw, aliasURL string, u ClientURL) (siteRoot, invalid bool) {
	bucket, object := url2BucketAndObject(&u)
	if scheme, _ := getScheme(raw); scheme == "http" || scheme == "https" {
		if (bucket == "" || bucket == ".") && object == "" {
			explicit := u.Path == "" || u.Path == "/"
			return explicit, !explicit
		}
		return false, bucket == "" || bucket == "." || bucket == ".." || (strings.HasSuffix(bucket, ":") && strings.HasPrefix(object, "/")) || path.Clean(u.Path) == "/"
	}
	_, suffix := url2Alias(raw)
	suffix = filepath.ToSlash(suffix)
	if aliasURL != "" {
		if baseBucket, _ := url2BucketAndObject(newClientURL(aliasURL)); baseBucket != "" {
			part, rest, _ := strings.Cut(suffix, "/")
			invalidSuffix := strings.HasPrefix(suffix, "/") || strings.HasSuffix(part, ":") && strings.HasPrefix(rest, "/")
			return false, invalidSuffix || bucket != baseBucket || path.Clean(u.Path) == "/"
		}
	}
	rawBucket, rest, _ := strings.Cut(suffix, "/")
	if strings.HasSuffix(rawBucket, ":") && strings.HasPrefix(rest, "/") {
		return false, true
	}
	if (bucket == "" || bucket == ".") && object == "" {
		explicit := suffix == ""
		return explicit, !explicit
	}
	if bucket == "" || bucket == "." || bucket == ".." || (strings.HasSuffix(bucket, ":") && strings.HasPrefix(object, "/")) {
		return false, true
	}
	return false, bucket != rawBucket || path.Clean(u.Path) == "/"
}

// guessURLContentType - guess content-type of the URL.
// on failure just return 'application/octet-stream'.
func guessURLContentType(urlStr string) string {
	url := newClientURL(urlStr)
	contentType := mimedb.TypeByExtension(filepath.Ext(url.Path))
	return contentType
}

// urlParts - split URL into parts.
func urlParts(urlStr string) []string {
	// Convert '/' on windows to filepath.Separator.
	urlStr = filepath.FromSlash(urlStr)

	if runtime.GOOS == "windows" {
		// Remove '/' prefix before alias if any to support '\\home' alias
		// style under Windows
		urlStr = strings.TrimPrefix(urlStr, string(filepath.Separator))
	}

	// Remove everything after alias (i.e. after '/').
	return strings.Split(urlStr, string(filepath.Separator))
}

// isURLPrefix - check if source and destination be subdirectories of each other
func isURLPrefix(src string, dest string) bool {
	srcURLParts := urlParts(src)
	dstURLParts := urlParts(dest)
	minIndex := min(len(srcURLParts), len(dstURLParts))
	isPrefix := true
	for i := range minIndex {
		// if one of the URLs ends with '/' and other does not
		if (i == minIndex-1) && (dstURLParts[i] == "" || srcURLParts[i] == "" || dstURLParts[i] == "*" || srcURLParts[i] == "*") {
			continue
		}
		if srcURLParts[i] != dstURLParts[i] {
			isPrefix = false
			break
		}
	}
	return isPrefix
}
