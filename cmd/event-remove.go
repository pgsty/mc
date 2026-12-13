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
	"errors"

	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var eventRemoveFlags = []cli.Flag{
	cli.BoolFlag{
		Name:  "force",
		Usage: "force removing all bucket notifications",
	},
	cli.StringFlag{
		Name:  "event",
		Value: "put,delete,get",
		Usage: "filter specific type of event. Defaults to all event",
	},
	cli.StringFlag{
		Name:  "prefix",
		Usage: "filter event associated to the specified prefix",
	},
	cli.StringFlag{
		Name:  "suffix",
		Usage: "filter event associated to the specified suffix",
	},
}

var eventRemoveCmd = cli.Command{
	Name:         "remove",
	ShortName:    "rm",
	Usage:        "remove a bucket notification; '--force' removes all bucket notifications",
	Action:       mainEventRemove,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(eventRemoveFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET ARN [FLAGS]
  {{.HelpName}} TARGET --force

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
  1. Remove bucket notification associated to a specific arn
    {{.Prompt}} {{.HelpName}} mysilo/mybucket arn:aws:sqs:us-west-2:444455556666:your-queue

  2. Remove all bucket notifications. --force flag is mandatory here
    {{.Prompt}} {{.HelpName}} mysilo/mybucket --force
`,
}

// A missing or empty selector must never broaden the removal to all rules.
func validateEventRemoveScope(ctx *cli.Context) error {
	if ctx.Bool("force") {
		if ctx.NArg() != 1 || ctx.IsSet("event") || ctx.IsSet("prefix") || ctx.IsSet("suffix") {
			return errors.New("--force removes all notifications and cannot be combined with an ARN or filters")
		}
		return nil
	}
	if ctx.NArg() != 2 || ctx.Args().Get(1) == "" {
		return errors.New("specify a non-empty ARN or use --force to remove all bucket notifications")
	}
	if ctx.IsSet("event") && ctx.String("event") == "" {
		return errors.New("--event cannot be empty")
	}
	return nil
}

// eventRemoveMessage container
type eventRemoveMessage struct {
	ARN    string `json:"arn"`
	Status string `json:"status"`
}

// JSON jsonified remove message.
func (u eventRemoveMessage) JSON() string {
	u.Status = "success"
	eventRemoveMessageJSONBytes, e := json.MarshalIndent(u, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(eventRemoveMessageJSONBytes)
}

func (u eventRemoveMessage) String() string {
	msg := console.Colorize("Event", "Successfully removed "+u.ARN)
	return msg
}

func mainEventRemove(cliCtx *cli.Context) error {
	ctx, cancelEventRemove := context.WithCancel(globalContext)
	defer cancelEventRemove()

	console.SetColor("Event", color.New(color.FgGreen, color.Bold))

	if cliCtx.NArg() == 0 || cliCtx.NArg() > 2 {
		showCommandHelpAndExit(cliCtx, 1)
	}
	if err := validateEventRemoveScope(cliCtx); err != nil {
		fatalIf(probe.NewError(err), "Invalid notification removal options.")
	}
	path, arn := cliCtx.Args().Get(0), cliCtx.Args().Get(1)

	client, err := newClient(path)
	if err != nil {
		fatalIf(err.Trace(), "Unable to parse the provided url.")
	}

	s3Client, ok := client.(*S3Client)
	if !ok {
		fatalIf(errDummy().Trace(), "The provided url doesn't point to a S3 server.")
	}

	if cliCtx.Bool("force") {
		err = s3Client.removeAllBucketNotifications(ctx)
	} else {
		err = s3Client.RemoveNotificationConfig(ctx, arn, cliCtx.String("event"), cliCtx.String("prefix"), cliCtx.String("suffix"))
	}
	if err != nil {
		fatalIf(err, "Unable to disable notification on the specified bucket.")
	}

	printMsg(eventRemoveMessage{ARN: arn})

	return nil
}
