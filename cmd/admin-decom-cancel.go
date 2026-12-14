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
	"path/filepath"
	"strings"

	humanize "github.com/dustin/go-humanize"
	"github.com/minio/cli"
	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
)

var adminDecommissionCancelCmd = cli.Command{
	Name:         "cancel",
	Usage:        "list pools being decommissioned or cancel decommissioning for one pool",
	Action:       mainAdminDecommissionCancel,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        globalFlags,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} ALIAS [POOL]

  Omit POOL to list ongoing decommissions without canceling any of them.
  To cancel one, use the exact command line shown in the Pools column.

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
  1. List pools currently being decommissioned.
     {{.Prompt}} {{.HelpName}} mysilo/

  2. Cancel decommissioning of the specified pool.
     {{.Prompt}} {{.HelpName}} mysilo/ http://server{5...8}/disk{1...4}
`,
}

// checkAdminDecommissionCancelSyntax - validate all the passed arguments
func checkAdminDecommissionCancelSyntax(ctx *cli.Context) {
	args := ctx.Args()
	if len(args) > 2 || strings.TrimSpace(args.Get(0)) == "" || (len(args) == 2 && strings.TrimSpace(args.Get(1)) == "") {
		showCommandHelpAndExit(ctx, 1) // last argument is exit code
	}
}

type cancelDecomMessage struct {
	Status string `json:"status"`
	Pool   string `json:"pool"`
}

func (m cancelDecomMessage) JSON() string { return toJSON(m) }

func (m cancelDecomMessage) String() string {
	return "Decommissioning canceled for pool `" + m.Pool + "`."
}

type drainingPools []madmin.PoolStatus

func (pools drainingPools) JSON() string { return toJSON(pools) }

func (pools drainingPools) String() string {
	if len(pools) == 0 {
		return "No pools are currently being decommissioned."
	}

	rows := [][]string{{"ID", "Pools", "Capacity", "Status"}}
	for _, pool := range pools {
		capacity := "N/A"
		if used, total, ok := decommissionUsage(pool.Decommission); ok {
			capacity = humanize.IBytes(used) + " (used) / " + humanize.IBytes(total) + " (total)"
		}
		rows = append(rows, []string{humanize.Ordinal(pool.ID + 1), pool.CmdLine, capacity, "Draining"})
	}
	var b strings.Builder
	err := newPoolTable(len(rows)).PopulateTable(&b, rows)
	fatalIf(probe.NewError(err), "Unable to display decommissioning pools.")
	return b.String()
}

// mainAdminDecommissionCancel is the handle for "mc admin decommission cancel" command.
func mainAdminDecommissionCancel(ctx *cli.Context) error {
	checkAdminDecommissionCancelSyntax(ctx)

	// Get the alias parameter from cli
	args := ctx.Args()
	aliasedURL := args.Get(0)
	aliasedURL = filepath.Clean(aliasedURL)

	// Create a new MinIO Admin Client
	client, err := newAdminClient(aliasedURL)
	fatalIf(err, "Unable to initialize admin connection.")

	if len(args) == 2 {
		pool := args.Get(1)
		e := client.CancelDecommissionPool(globalContext, pool)
		fatalIf(probe.NewError(e).Trace(args...), "Unable to cancel decommissioning for pool %s", pool)
		printMsg(cancelDecomMessage{Status: "success", Pool: pool})
		return nil
	}

	// An alias alone is a read-only query, even when only one pool is draining.
	poolStatuses, e := client.ListPoolsStatus(globalContext)
	fatalIf(probe.NewError(e).Trace(args...), "Unable to get status for all pools")

	draining := make(drainingPools, 0, len(poolStatuses))
	for _, pool := range poolStatuses {
		d := pool.Decommission
		if d != nil && !d.StartTime.IsZero() && !d.Complete && !d.Failed && !d.Canceled {
			draining = append(draining, pool)
		}
	}
	printMsg(draining)
	return nil
}
