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
	"fmt"
	"strings"

	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/cmd/inventory"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var inventoryInfoFlags = []cli.Flag{}

var inventoryInfoCmd = cli.Command{
	Name:         "info",
	Usage:        "show an inventory configuration",
	Action:       mainInventoryInfo,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(inventoryInfoFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET ID

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  Display a bucket inventory configuration, including its destination,
  schedule, version scope, filter, and optional fields.

EXAMPLES:
  1. Show the configuration 'daily-all'
     {{.Prompt}} {{.HelpName}} mysilo/mybucket daily-all
`,
}

// checkInventoryInfoSyntax - validate all the passed arguments
func checkInventoryInfoSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 2 {
		showCommandHelpAndExit(ctx, globalErrorExitStatus) // last argument is exit code
	}
}

// inventoryInfoMessage container
type inventoryInfoMessage struct {
	Status        string                   `json:"status"`
	Target        string                   `json:"target"`
	Configuration *inventory.Configuration `json:"configuration"`
}

// JSON jsonified info message.
func (u inventoryInfoMessage) JSON() string {
	u.Status = "success"
	inventoryInfoMessageJSONBytes, e := json.MarshalIndent(u, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(inventoryInfoMessageJSONBytes)
}

func (u inventoryInfoMessage) String() string {
	cfg := u.Configuration
	var b strings.Builder
	field := func(label, value string) {
		fmt.Fprintf(&b, "%s %s\n",
			console.Colorize("InventoryLabel", fmt.Sprintf("%-15s", label+":")),
			console.Colorize("InventoryValue", value))
	}

	enabled := "false"
	if cfg.IsEnabled {
		enabled = "true"
	}
	frequency, versions := "", ""
	if cfg.Schedule != nil {
		frequency = cfg.Schedule.Frequency
	}
	versions = cfg.IncludedObjectVersions

	destination, encryption := "", "None"
	if cfg.Destination != nil && cfg.Destination.S3BucketDestination != nil {
		destination = cfg.Destination.S3BucketDestination.Bucket
		if enc := cfg.Destination.S3BucketDestination.Encryption; enc != nil {
			switch {
			case enc.SSES3 != nil:
				encryption = "SSE-S3"
			case enc.SSEKMS != nil:
				encryption = "SSE-KMS (key: " + enc.SSEKMS.KeyId + ")"
			}
		}
	}

	field("ID", cfg.Id)
	field("Enabled", enabled)
	field("Destination", destination)
	field("Format", inventory.FormatCSV)
	field("Frequency", frequency)
	field("Versions", versions)
	if cfg.Filter != nil && cfg.Filter.Prefix != "" {
		field("Prefix", cfg.Filter.Prefix)
	}
	if len(cfg.OptionalFields) > 0 {
		field("Fields", strings.Join(cfg.OptionalFields, ", "))
	}
	field("Encryption", encryption)
	return b.String()
}

func mainInventoryInfo(cliCtx *cli.Context) error {
	ctx, cancelInventoryInfo := context.WithCancel(globalContext)
	defer cancelInventoryInfo()

	setInventoryColorScheme()
	checkInventoryInfoSyntax(cliCtx)

	args := cliCtx.Args()
	path, id := args[0], args[1]

	s3Client, bucket := newInventoryS3Client(path)

	cfg, perr := s3Client.GetBucketInventoryConfig(ctx, bucket, id)
	if isNoSuchInventoryConfiguration(perr) {
		fatalIf(errInvalidArgument().Trace(id), "Inventory configuration '"+id+"' not found.")
	}
	fatalIf(perr, "Unable to retrieve inventory configuration '"+id+"'.")

	printMsg(inventoryInfoMessage{
		Target:        path,
		Configuration: cfg,
	})
	return nil
}
