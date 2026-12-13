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
	"strings"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/cmd/inventory"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var inventoryListFlags = []cli.Flag{}

var inventoryListCmd = cli.Command{
	Name:         "list",
	ShortName:    "ls",
	Usage:        "list bucket inventory configurations",
	Action:       mainInventoryList,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(inventoryListFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  List all bucket inventory configurations with their destination,
  schedule, version scope, and filter prefix.

EXAMPLES:
  1. List all inventory configurations on 'mybucket'
     {{.Prompt}} {{.HelpName}} mysilo/mybucket

  2. List all inventory configurations as JSON
     {{.Prompt}} {{.HelpName}} --json mysilo/mybucket
`,
}

// checkInventoryListSyntax - validate all the passed arguments
func checkInventoryListSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 1 {
		showCommandHelpAndExit(ctx, globalErrorExitStatus) // last argument is exit code
	}
}

// inventoryListMessage container
type inventoryListMessage struct {
	Status         string                    `json:"status"`
	Target         string                    `json:"target"`
	Configurations []inventory.Configuration `json:"configurations"`
}

// JSON jsonified list message.
func (u inventoryListMessage) JSON() string {
	u.Status = "success"
	inventoryListMessageJSONBytes, e := json.MarshalIndent(u, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(inventoryListMessageJSONBytes)
}

func (u inventoryListMessage) String() string {
	if len(u.Configurations) == 0 {
		return console.Colorize("Inventory", "No inventory configurations found.")
	}

	t := table.NewWriter()
	t.SetStyle(table.StyleLight)
	t.AppendHeader(table.Row{"ID", "Enabled", "Destination", "Frequency", "Versions", "Prefix"})
	for _, cfg := range u.Configurations {
		destination, frequency, prefix := "", "", ""
		if cfg.Destination != nil && cfg.Destination.S3BucketDestination != nil {
			destination = cfg.Destination.S3BucketDestination.Bucket
		}
		if cfg.Schedule != nil {
			frequency = cfg.Schedule.Frequency
		}
		if cfg.Filter != nil {
			prefix = cfg.Filter.Prefix
		}
		t.AppendRow(table.Row{cfg.Id, cfg.IsEnabled, destination, frequency, cfg.IncludedObjectVersions, prefix})
	}
	var b strings.Builder
	t.SetOutputMirror(&b)
	t.Render()
	return strings.TrimSuffix(b.String(), "\n")
}

func mainInventoryList(cliCtx *cli.Context) error {
	ctx, cancelInventoryList := context.WithCancel(globalContext)
	defer cancelInventoryList()

	setInventoryColorScheme()
	checkInventoryListSyntax(cliCtx)

	path := cliCtx.Args().First()

	s3Client, bucket := newInventoryS3Client(path)

	configs, perr := s3Client.ListBucketInventoryConfigs(ctx, bucket)
	fatalIf(perr, "Unable to list inventory configurations.")

	printMsg(inventoryListMessage{
		Target:         path,
		Configurations: configs,
	})
	return nil
}
