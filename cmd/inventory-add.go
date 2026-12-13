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

	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/cmd/inventory"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var inventoryAddFlags = []cli.Flag{
	cli.StringFlag{
		Name:  "destination",
		Usage: "destination bucket ARN for inventory reports, e.g. arn:minio:s3:::reports",
	},
	cli.StringFlag{
		Name:  "frequency",
		Value: inventory.FrequencyDaily,
		Usage: "report generation frequency: Daily or Weekly",
	},
	cli.StringFlag{
		Name:  "versions",
		Value: inventory.VersionsAll,
		Usage: "object versions to include: All or Current",
	},
	cli.StringFlag{
		Name:  "prefix",
		Usage: "restrict the inventory to keys with this prefix",
	},
	cli.StringFlag{
		Name:  "fields",
		Usage: "comma-separated optional fields, e.g. Size,LastModifiedDate",
	},
	cli.BoolFlag{
		Name:  "sse",
		Usage: "encrypt reports with SSE-S3 (server-managed keys)",
	},
	cli.StringFlag{
		Name:  "kms-key-id",
		Usage: "encrypt reports with SSE-KMS using this key id",
	},
	cli.BoolFlag{
		Name:  "disabled",
		Usage: "create the configuration in a disabled state",
	},
}

var inventoryAddCmd = cli.Command{
	Name:         "add",
	Usage:        "add a bucket inventory configuration",
	Action:       mainInventoryAdd,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(inventoryAddFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET ID [FLAGS]

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  Create a bucket inventory configuration that periodically writes an
  inventory of the bucket's objects to the destination bucket. The
  destination is given as an S3 ARN, for example arn:minio:s3:::reports.
  Only the CSV report format is supported.

EXAMPLES:
  1. Add a daily inventory of all objects to the 'reports' bucket
     {{.Prompt}} {{.HelpName}} mysilo/mybucket daily-all --destination arn:minio:s3:::reports

  2. Add a weekly inventory restricted to a prefix, with selected fields
     {{.Prompt}} {{.HelpName}} mysilo/mybucket weekly-photos --destination arn:minio:s3:::reports --frequency Weekly --versions Current --prefix photos/ --fields Size,LastModifiedDate

  3. Add a disabled configuration encrypted with a KMS key
     {{.Prompt}} {{.HelpName}} mysilo/mybucket secure --destination arn:minio:s3:::reports --kms-key-id my-key --disabled
`,
}

// checkInventoryAddSyntax - validate all the passed arguments
func checkInventoryAddSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 2 {
		showCommandHelpAndExit(ctx, globalErrorExitStatus) // last argument is exit code
	}
}

// inventoryAddMessage container
type inventoryAddMessage struct {
	Status      string `json:"status"`
	Target      string `json:"target"`
	ID          string `json:"id"`
	Destination string `json:"destination"`
	Frequency   string `json:"frequency"`
	Versions    string `json:"versions"`
}

// JSON jsonified add message.
func (u inventoryAddMessage) JSON() string {
	u.Status = "success"
	inventoryAddMessageJSONBytes, e := json.MarshalIndent(u, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(inventoryAddMessageJSONBytes)
}

func (u inventoryAddMessage) String() string {
	return console.Colorize("Inventory", "Successfully added inventory configuration '"+u.ID+"' to "+u.Target)
}

func mainInventoryAdd(cliCtx *cli.Context) error {
	ctx, cancelInventoryAdd := context.WithCancel(globalContext)
	defer cancelInventoryAdd()

	setInventoryColorScheme()
	checkInventoryAddSyntax(cliCtx)

	args := cliCtx.Args()
	path, id := args[0], args[1]

	destination := strings.TrimSpace(cliCtx.String("destination"))
	if destination == "" {
		fatalIf(errInvalidArgument().Trace(), "--destination is required")
	}

	s3Client, bucket := newInventoryS3Client(path)

	cfg := &inventory.Configuration{
		Id:                     id,
		IsEnabled:              !cliCtx.Bool("disabled"),
		Destination:            &inventory.Destination{S3BucketDestination: &inventory.S3BucketDestination{Format: inventory.FormatCSV, Bucket: destination}},
		Schedule:               &inventory.Schedule{Frequency: inventory.NormalizeFrequency(cliCtx.String("frequency"))},
		IncludedObjectVersions: inventory.NormalizeVersions(cliCtx.String("versions")),
	}
	if prefix := cliCtx.String("prefix"); prefix != "" {
		cfg.Filter = &inventory.Filter{Prefix: prefix}
	}
	if fields := cliCtx.String("fields"); strings.TrimSpace(fields) != "" {
		for _, field := range strings.Split(fields, ",") {
			if field = strings.TrimSpace(field); field != "" {
				cfg.OptionalFields = append(cfg.OptionalFields, field)
			}
		}
	}
	sse := cliCtx.Bool("sse")
	keyID := strings.TrimSpace(cliCtx.String("kms-key-id"))
	switch {
	case sse && keyID != "":
		fatalIf(errInvalidArgument().Trace(), "--sse and --kms-key-id are mutually exclusive")
	case sse:
		cfg.Destination.S3BucketDestination.Encryption = &inventory.Encryption{SSES3: &inventory.SSES3{}}
	case keyID != "":
		cfg.Destination.S3BucketDestination.Encryption = &inventory.Encryption{SSEKMS: &inventory.SSEKMS{KeyId: keyID}}
	}

	perr := s3Client.PutBucketInventoryConfig(ctx, bucket, id, cfg)
	fatalIf(perr, "Unable to add inventory configuration to the specified bucket.")

	printMsg(inventoryAddMessage{
		Target:      path,
		ID:          id,
		Destination: destination,
		Frequency:   cfg.Schedule.Frequency,
		Versions:    cfg.IncludedObjectVersions,
	})
	return nil
}
