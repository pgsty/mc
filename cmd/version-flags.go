// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"path"
	"strings"
	"time"

	"github.com/minio/cli"
)

// A missing ID selects the current object. An explicitly empty selector
// must never do so. The literal S3 version ID "null" is valid.
func versionIDFlag(ctx *cli.Context) string {
	id := ctx.String("version-id")
	if id == "" && (ctx.IsSet("version-id") || ctx.IsSet("vid")) {
		fatalIf(errInvalidArgument(), "--version-id cannot be empty.")
	}
	if ctx.IsSet("rewind") && ctx.String("rewind") == "" {
		fatalIf(errInvalidArgument(), "--rewind cannot be empty.")
	}
	if id != "" && (ctx.Bool("recursive") || ctx.Bool("versions") || ctx.IsSet("rewind")) {
		fatalIf(errInvalidArgument(), "--version-id cannot be combined with --recursive, --versions or --rewind.")
	}
	return id
}

// Commands that offer all four selectors share parsing, but decide separately
// whether to resolve an exact object, browse a prefix, or list all versions.
func parseVersionFlags(ctx *cli.Context) (id string, at time.Time, versions, recursive bool) {
	id = versionIDFlag(ctx)
	at = parseRewindFlag(ctx.String("rewind"))
	return id, at, ctx.Bool("versions"), ctx.Bool("recursive")
}

// Object operations use version listings as input to a subsequent request.
// Unlike a browser, they cannot proceed with a prefix or a missing version.
func objectListOptions(recursive, versions bool, at time.Time) ListOptions {
	return ListOptions{
		Recursive:         recursive,
		WithOlderVersions: versions,
		TimeRef:           at,
		versionAction:     versions || !at.IsZero(),
	}
}

// versionDisplayKey keeps the name of a slash-terminated object when it is
// the target itself. Its children are still relative to the requested prefix.
func versionDisplayKey(target, object string) string {
	if target == object {
		// Split off the bucket first. The entire key may consist of slashes.
		if strings.HasPrefix(object, "/") {
			if _, key, ok := strings.Cut(object[1:], "/"); ok {
				object = key
			}
		}
		target = strings.TrimRight(object, "/")
	}
	prefix, _ := path.Split(target)
	return strings.TrimPrefix(object, prefix)
}

// Validate every input before starting a transfer or printing any data. A
// filesystem entry or stdin has no version history. Do not inspect targets.
func parseSourceVersionFlags(ctx *cli.Context, sources []string) (id string, at time.Time, versions, recursive bool) {
	id, at, versions, recursive = parseVersionFlags(ctx)
	if id == "" && at.IsZero() && !versions {
		return
	}
	if len(sources) == 0 {
		fatalIf(errInvalidArgument(), "--rewind, --versions and --version-id require an S3 source.")
	}
	for _, src := range sources {
		_, expanded, cfg, err := expandAlias(src)
		fatalIf(err, "Invalid source `%s`.", src)
		if cfg == nil {
			fatalIf(errInvalidArgument().Trace(src), "--rewind, --versions and --version-id require an S3 source, got %s.", src)
		}
		if id != "" {
			bucket, key := url2BucketAndObject(newClientURL(expanded))
			if bucket == "" || key == "" {
				fatalIf(errInvalidArgument().Trace(src), "--version-id requires an object key, got %s.", src)
			}
		}
	}
	return
}
