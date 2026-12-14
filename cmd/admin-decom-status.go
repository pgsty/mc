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
	"fmt"
	"path/filepath"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var adminDecommissionStatusCmd = cli.Command{
	Name:         "status",
	Usage:        "show current decommissioning status",
	Action:       mainAdminDecommissionStatus,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        globalFlags,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} ALIAS [POOL]

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
  1. Show current decommissioning status.
     {{.Prompt}} {{.HelpName}} mysilo/ http://server{5...8}/disk{1...4}
  2. List all current decommissioning status of all pools.
     {{.Prompt}} {{.HelpName}} mysilo/
`,
}

// checkAdminDecommissionStatusSyntax - validate all the passed arguments
func checkAdminDecommissionStatusSyntax(ctx *cli.Context) {
	if len(ctx.Args()) > 2 || len(ctx.Args()) == 0 {
		showCommandHelpAndExit(ctx, 1) // last argument is exit code
	}
}

// CurrentSize and StartSize measure free space. Reject inconsistent readings
// before subtracting or converting the signed byte counts for display.
func decommissionUsage(d *madmin.PoolDecommissionInfo) (used, total uint64, ok bool) {
	if d == nil || d.CurrentSize < 0 || d.CurrentSize > d.TotalSize {
		return 0, 0, false
	}
	return uint64(d.TotalSize - d.CurrentSize), uint64(d.TotalSize), true
}

func decommissionProgress(d *madmin.PoolDecommissionInfo) string {
	used, total, ok := decommissionUsage(d)
	if !ok || d.StartSize < 0 || d.StartSize > d.TotalSize {
		return "Decommissioning in progress (capacity unavailable)."
	}
	elapsed := time.Since(d.StartTime).Seconds()
	if d.CurrentSize <= d.StartSize || elapsed <= 10 {
		return "Decommissioning is starting..."
	}
	speed := uint64(float64(d.CurrentSize-d.StartSize) / elapsed)
	return fmt.Sprintf("Decommissioning rate at %s/sec [%s/%s]\nStarted: %s",
		humanize.IBytes(speed), humanize.IBytes(used), humanize.IBytes(total),
		humanize.RelTime(time.Now().UTC(), d.StartTime, "", "ago"))
}

// mainAdminDecommissionStatus is the handle for "mc admin decommission status" command.
func mainAdminDecommissionStatus(ctx *cli.Context) error {
	checkAdminDecommissionStatusSyntax(ctx)

	// Get the alias parameter from cli
	args := ctx.Args()
	aliasedURL := args.Get(0)
	aliasedURL = filepath.Clean(aliasedURL)

	// Create a new MinIO Admin Client
	client, err := newAdminClient(aliasedURL)
	fatalIf(err, "Unable to initialize admin connection.")

	if pool := args.Get(1); pool != "" {
		poolStatus, e := client.StatusPool(globalContext, pool)
		fatalIf(probe.NewError(e).Trace(args...), "Unable to get status per pool")

		if globalJSON {
			statusJSONBytes, e := json.MarshalIndent(poolStatus, "", "    ")
			fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
			console.Println(string(statusJSONBytes))
			return nil
		}

		// An active pool can have just capacity information or omit the
		// optional decommission record altogether.
		msg := fmt.Sprintf("Active pool %s is not scheduled for decommissioning.", poolStatus.CmdLine)
		if d := poolStatus.Decommission; d != nil {
			switch {
			case d.Complete:
				msg = color.GreenString(fmt.Sprintf("Decommission of pool %s is complete, you may now remove it from server command line", poolStatus.CmdLine))
			case d.Failed:
				msg = color.GreenString(fmt.Sprintf("Decommission of pool %s failed, please retry again", poolStatus.CmdLine))
			case d.Canceled:
				msg = color.GreenString(fmt.Sprintf("Decommission of pool %s was canceled, you may start again", poolStatus.CmdLine))
			case !d.StartTime.IsZero():
				msg = color.GreenString(decommissionProgress(d))
			}
		}
		fmt.Println(msg)
		return nil
	}
	poolStatuses, e := client.ListPoolsStatus(globalContext)
	fatalIf(probe.NewError(e).Trace(args...), "Unable to get status for all pools")

	if globalJSON {
		statusJSONBytes, e := json.MarshalIndent(poolStatuses, "", "    ")
		fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
		console.Println(string(statusJSONBytes))
		return nil
	}

	rows := [][]string{{"ID", "Pools", "Drives Usage", "Status"}}
	for _, pool := range poolStatuses {
		capacity := "N/A"
		if used, total, ok := decommissionUsage(pool.Decommission); ok {
			capacity = formatDrivesUsage(used, total)
		}
		status := "Active"
		if d := pool.Decommission; d != nil {
			switch {
			case d.Complete:
				status = "Complete"
			case d.Failed:
				status = "Draining(Failed)"
			case d.Canceled:
				status = "Draining(Canceled)"
			case !d.StartTime.IsZero():
				status = "Draining"
			}
		}
		rows = append(rows, []string{humanize.Ordinal(pool.ID + 1), pool.CmdLine, capacity, status})
	}
	return newPoolTable(len(rows)).DisplayTable(rows)
}
