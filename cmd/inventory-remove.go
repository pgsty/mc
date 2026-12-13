// Copyright (c) 2026 PGSTY
//
// This file is part of PGSTY SILO mcli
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
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var inventoryRemoveFlags = []cli.Flag{}

var inventoryRemoveCmd = cli.Command{
	Name:         "remove",
	ShortName:    "rm",
	Usage:        "remove an inventory configuration",
	Action:       mainInventoryRemove,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(inventoryRemoveFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET ID

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  Remove the bucket inventory configuration identified by ID.

EXAMPLES:
  1. Remove the configuration 'daily-all'
     {{.Prompt}} {{.HelpName}} mysilo/mybucket daily-all
`,
}

// checkInventoryRemoveSyntax - validate all the passed arguments
func checkInventoryRemoveSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 2 {
		showCommandHelpAndExit(ctx, globalErrorExitStatus) // last argument is exit code
	}
}

// inventoryRemoveMessage container
type inventoryRemoveMessage struct {
	Status string `json:"status"`
	Target string `json:"target"`
	ID     string `json:"id"`
}

// JSON jsonified remove message.
func (u inventoryRemoveMessage) JSON() string {
	u.Status = "success"
	inventoryRemoveMessageJSONBytes, e := json.MarshalIndent(u, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(inventoryRemoveMessageJSONBytes)
}

func (u inventoryRemoveMessage) String() string {
	return console.Colorize("Inventory", "Successfully removed inventory configuration '"+u.ID+"' from "+u.Target)
}

func mainInventoryRemove(cliCtx *cli.Context) error {
	ctx, cancelInventoryRemove := context.WithCancel(globalContext)
	defer cancelInventoryRemove()

	setInventoryColorScheme()
	checkInventoryRemoveSyntax(cliCtx)

	args := cliCtx.Args()
	path, id := args[0], args[1]

	s3Client, bucket := newInventoryS3Client(path)

	perr := s3Client.RemoveBucketInventoryConfig(ctx, bucket, id)
	if isNoSuchInventoryConfiguration(perr) {
		fatalIf(errInvalidArgument().Trace(id), "Inventory configuration '"+id+"' not found.")
	}
	fatalIf(perr, "Unable to remove inventory configuration '"+id+"'.")

	printMsg(inventoryRemoveMessage{
		Target: path,
		ID:     id,
	})
	return nil
}
