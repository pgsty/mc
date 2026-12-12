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

	"github.com/minio/cli"
)

var tagSubcommands = []cli.Command{
	tagListCmd,
	tagRemoveCmd,
	tagSetCmd,
}

var tagCmd = cli.Command{
	Name:            "tag",
	Usage:           "manage tags for bucket and object(s)",
	Action:          mainTag,
	Before:          setGlobalsFromContext,
	Flags:           globalFlags,
	HideHelpCommand: true,
	Subcommands:     tagSubcommands,
}

func mainTag(ctx *cli.Context) error {
	commandNotFound(ctx, tagSubcommands)
	return nil
}

// List, set and remove must resolve the same object versions. Only recursive
// operations can consume siblings of the requested key.
func forEachTagTarget(cliCtx *cli.Context, apply func(context.Context, Client, string)) error {
	ctx, cancel := context.WithCancel(globalContext)
	defer cancel()

	target := cliCtx.Args().Get(0)
	id, at, versions, recursive := parseVersionFlags(cliCtx)
	excludeFolders := cliCtx.Bool("exclude-folders")
	if excludeFolders && !recursive {
		fatalIf(errInvalidArgument(), "--exclude-folders requires --recursive.")
	}
	clnt, err := newClient(target)
	fatalIf(err, "Unable to initialize target %s.", target)
	if !recursive && !versions {
		if !at.IsZero() {
			content, err := rewindObject(ctx, clnt, at)
			fatalIf(err.Trace(target), "Unable to resolve --rewind for %s.", target)
			id = content.VersionID
		}
		apply(ctx, clnt, id)
		return nil
	}

	alias, _, _ := mustExpandAlias(target)
	var failed error
	found := false
	for content := range clnt.List(ctx, objectListOptions(recursive, versions, at)) {
		if content.Err != nil {
			fatalIf(content.Err.Trace(target), "Unable to list target %s.", target)
		}
		if excludeFolders && content.Type.IsDir() {
			continue
		}
		found = true
		item, err := newClientFromAlias(alias, content.URL.String())
		if err != nil {
			errorIf(err.Trace(content.URL.String()), "Invalid URL")
			failed = exitStatus(globalErrorExitStatus)
			continue
		}
		apply(ctx, item, content.VersionID)
	}
	if !recursive && !found {
		errorIf(errTargetNotFound(target), "No object versions found for %s.", target)
		return exitStatus(globalErrorExitStatus)
	}
	return failed
}
