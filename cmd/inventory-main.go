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
	"github.com/fatih/color"
	"github.com/minio/cli"
	"github.com/pgsty/silo-pkg/v3/console"
)

var inventoryFlags = []cli.Flag{}

var inventorySubcommands = []cli.Command{
	inventoryAddCmd,
	inventoryInfoCmd,
	inventoryListCmd,
	inventoryRemoveCmd,
}

var inventoryCmd = cli.Command{
	Name:            "inventory",
	Usage:           "manage bucket inventory configurations",
	HideHelpCommand: true,
	Action:          mainInventory,
	Before:          setGlobalsFromContext,
	Flags:           append(inventoryFlags, globalFlags...),
	Subcommands:     inventorySubcommands,
}

// mainInventory is the handle for "mc inventory" command.
func mainInventory(ctx *cli.Context) error {
	commandNotFound(ctx, inventorySubcommands)
	return nil
	// Sub-commands like "add", "info", "list" and "remove" have their own main.
}

// newInventoryS3Client resolves the S3 client and the target bucket name for
// an inventory command. Inventory configurations are bucket scoped, so the
// target must name a bucket.
func newInventoryS3Client(path string) (*S3Client, string) {
	client, err := newClient(path)
	if err != nil {
		fatalIf(err.Trace(), "Unable to parse the provided url.")
	}
	s3Client, ok := client.(*S3Client)
	if !ok {
		fatalIf(errDummy().Trace(), "The provided url doesn't point to a S3 server.")
	}
	bucket, _ := s3Client.url2BucketAndObject()
	if bucket == "" {
		fatalIf(errInvalidArgument().Trace(path), "The provided url doesn't point to a bucket.")
	}
	return s3Client, bucket
}

// setInventoryColorScheme registers the colors used by the inventory
// subcommands.
func setInventoryColorScheme() {
	console.SetColor("Inventory", color.New(color.FgGreen, color.Bold))
	console.SetColor("InventoryLabel", color.New(color.FgCyan, color.Bold))
	console.SetColor("InventoryValue", color.New(color.Bold))
}
