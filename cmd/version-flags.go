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
