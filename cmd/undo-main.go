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
	"path/filepath"
	"strings"

	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

const (
	actionPut    = "PUT"
	actionDelete = "DELETE"
)

var undoFlags = []cli.Flag{
	cli.IntFlag{
		Name:  "last",
		Usage: "undo N last changes",
		Value: 1,
	},
	cli.BoolFlag{
		Name:  "recursive, r",
		Usage: "undo last S3 PUT/DELETE operations recursively",
	},
	cli.BoolFlag{
		Name:  "force",
		Usage: "force recursive operation",
	},
	cli.BoolFlag{
		Name:  "dry-run",
		Usage: "fake an undo operation",
	},
	cli.StringFlag{
		Name:  "action",
		Usage: "undo only if the latest version is of the following type [PUT/DELETE]",
	},
}

var undoCmd = cli.Command{
	Name:         "undo",
	Usage:        "undo PUT/DELETE operations",
	Action:       mainUndo,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(undoFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] TARGET

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
  1. Undo the last 3 uploads and/or removals of a particular object
     {{.Prompt}} {{.HelpName}} s3/backups/file.zip --last 3

  2. Undo the last upload/removal change of all objects under a prefix
     {{.Prompt}} {{.HelpName}} s3/backups/prefix/ --recursive --force
`,
}

// undoMessage container for undo message structure.
type undoMessage struct {
	Status         string `json:"status"`
	URL            string `json:"url,omitempty"`
	Key            string `json:"key,omitempty"`
	VersionID      string `json:"versionId,omitempty"`
	IsDeleteMarker bool   `json:"isDeleteMarker,omitempty"`
	DryRun         bool   `json:"dryRun,omitempty"`
}

// String colorized string message.
func (c undoMessage) String() string {
	yellow := color.New(color.FgYellow).SprintFunc()
	var msg string
	if c.IsDeleteMarker {
		msg = color.RedString("delete") + " of `" + yellow(c.Key) + "`"
	} else {
		msg = color.BlueString("upload") + " of `" + yellow(c.Key) + "` (vid=" + c.VersionID + ")"
	}
	if c.DryRun {
		return "DRYRUN: Would revert last " + msg + "."
	}
	return color.GreenString("\u2713 ") + "Last " + msg + " is reverted."
}

// JSON jsonified content message.
func (c undoMessage) JSON() string {
	c.Status = "success"
	jsonMessageBytes, e := json.MarshalIndent(c, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")

	return string(jsonMessageBytes)
}

// parseUndoSyntax performs command-line input validation for cat command.
func parseUndoSyntax(ctx *cli.Context) (targetAliasedURL string, last int, recursive, dryRun bool, action string) {
	targetAliasedURL = ctx.Args().Get(0)
	if targetAliasedURL == "" {
		fatalIf(errInvalidArgument().Trace(), "The argument should not be empty")
	}

	last = ctx.Int("last")
	if last < 1 {
		fatalIf(errInvalidArgument().Trace(), "--last value should be a positive integer")
	}

	recursive = ctx.Bool("recursive")
	force := ctx.Bool("force")
	if recursive && !force {
		fatalIf(errInvalidArgument().Trace(), "This is a dangerous operation, you need to provide --force flag as well")
	}

	dryRun = ctx.Bool("dry-run")
	action = strings.ToUpper(ctx.String("action"))
	if action != actionPut && action != actionDelete && action != "" {
		fatalIf(errInvalidArgument().Trace(), "unsupported action specified, supported actions are PUT, DELETE or empty (default)")
	}
	if (action == actionPut || action == actionDelete) && last != 1 {
		fatalIf(errInvalidArgument().Trace(), "--action if specified requires that you must specify --last=1")
	}
	return
}

// undoVersions handles one batch of versions for a single key.
func undoVersions(ctx context.Context, clnt Client, versions []*ClientContent, dryRun bool) (exitErr error) {
	prefixPath := filepath.ToSlash(clnt.GetURL().Path)
	prefixPath = strings.TrimPrefix(prefixPath[:strings.LastIndex(prefixPath, "/")+1], "./")
	printVersion := func(v *ClientContent) {
		key := strings.TrimPrefix(filepath.ToSlash(v.URL.Path), prefixPath)
		printMsg(undoMessage{
			Key:            getOSDependantKey(key, v.Type.IsDir()),
			URL:            v.URL.String(),
			VersionID:      v.VersionID,
			IsDeleteMarker: v.IsDeleteMarker,
			DryRun:         dryRun,
		})
	}
	if dryRun {
		for _, v := range versions {
			printVersion(v)
		}
		return nil
	}

	// The SDK can return successes before errors, regardless of request order.
	// Close the bounded input up front so cancellation cannot strand a sender.
	bucket, key := url2BucketAndObject(&versions[0].URL)
	pending := make(map[string]*ClientContent, len(versions))
	input := make(chan *ClientContent, len(versions))
	for _, v := range versions {
		if v.VersionID == "" {
			errorIf(probe.NewError(errors.New("missing version ID")), "Unable to undo `%s`.", key)
			return exitStatus(globalErrorExitStatus)
		}
		pending[v.VersionID] = v
		input <- v
	}
	close(input)

	for result := range clnt.Remove(ctx, false, false, false, false, input) {
		id := result.ObjectVersionID
		if id == "" && result.DeleteMarker {
			id = result.DeleteMarkerVersionID
		}
		v := pending[id]
		if result.BucketName != bucket || result.ObjectName != key || v == nil || (result.DeleteMarker && !v.IsDeleteMarker) {
			if result.Err == nil {
				result.Err = probe.NewError(errors.New("unexpected version removal result"))
			}
			errorIf(result.Err.Trace(), "Unable to undo `%s`.", key)
			exitErr = exitStatus(globalErrorExitStatus)
			continue
		}
		delete(pending, id)
		if result.Err != nil {
			errorIf(result.Err.Trace(), "Unable to undo `%s` (versionId=%s).", key, id)
			exitErr = exitStatus(globalErrorExitStatus)
			continue
		}
		printVersion(v)
	}

	// Some per-version errors (e.g. NoSuchVersion) are omitted by the SDK.
	if len(pending) != 0 && exitErr == nil {
		for _, v := range versions {
			if pending[v.VersionID] != nil {
				errorIf(probe.NewError(errors.New("version removal was not confirmed")), "Unable to undo `%s` (versionId=%s).", key, v.VersionID)
			}
		}
		exitErr = exitStatus(globalErrorExitStatus)
	}
	return exitErr
}

func undoURL(ctx context.Context, aliasedURL string, last int, recursive, dryRun bool, action string) (exitErr error) {
	clnt, err := newClient(aliasedURL)
	fatalIf(err.Trace(aliasedURL), "Unable to initialize target `"+aliasedURL+"`.")

	alias, _, _ := mustExpandAlias(aliasedURL)

	// S3 lists each key newest first. Keep at most one DeleteObjects request
	// in memory, even for a key with a long version history.
	const maxDeleteObjects = 1000
	var (
		lastObjectPath string
		versions       []*ClientContent
		remaining      int
		found          bool
	)
	flush := func() {
		if len(versions) == 0 {
			return
		}
		if err := undoVersions(ctx, clnt, versions, dryRun); err != nil {
			exitErr = err
		}
		versions = versions[:0]
	}
	for content := range clnt.List(ctx, ListOptions{
		Recursive:         recursive,
		WithOlderVersions: true,
		WithDeleteMarkers: true,
		ShowDir:           DirNone,
	}) {
		if content.Err != nil {
			fatalIf(content.Err.Trace(clnt.GetURL().String()), "Unable to list folder.")
		}

		if content.StorageClass == s3StorageClassGlacier {
			continue
		}

		if !recursive {
			if getStandardizedURL(alias+getKey(content)) != getStandardizedURL(aliasedURL) {
				break
			}
		}
		if lastObjectPath != content.URL.Path {
			flush()
			lastObjectPath = content.URL.Path
			remaining = last
			if content.IsLatest && ((action == actionDelete && !content.IsDeleteMarker) || (action == actionPut && content.IsDeleteMarker)) {
				remaining = 0
			}
		}
		if remaining == 0 {
			continue
		}
		if len(versions) == maxDeleteObjects {
			flush()
		}
		versions = append(versions, content)
		remaining--
		found = true
	}
	flush()

	if !found {
		errorIf(errDummy().Trace(clnt.GetURL().String()), "Unable to find any object version to undo.")
		exitErr = exitStatus(globalErrorExitStatus) // Set the exit status.
	}

	return
}

func checkIfBucketIsVersioned(ctx context.Context, aliasedURL string) (versioned bool) {
	client, err := newClient(aliasedURL)
	fatalIf(err, "Unable to parse `%s`", aliasedURL)

	versioningConfig, err := client.GetVersion(ctx)
	if err != nil {
		if errors.As(err.ToGoError(), &APINotImplemented{}) {
			return false
		}
		fatalIf(err.Trace(), "Unable to get bucket versioning info")
	}

	if versioningConfig.Status == "Enabled" {
		return true
	}
	return false
}

func checkUndoSyntax(cliCtx *cli.Context) {
	if !cliCtx.Args().Present() {
		showCommandHelpAndExit(cliCtx, 1)
	}
}

// mainUndo is the main entry point for undo command.
func mainUndo(cliCtx *cli.Context) error {
	checkUndoSyntax(cliCtx)

	ctx, cancelCat := context.WithCancel(globalContext)
	defer cancelCat()

	console.SetColor("Success", color.New(color.FgGreen, color.Bold))

	// check 'undo' cli arguments.
	targetAliasedURL, last, recursive, dryRun, action := parseUndoSyntax(cliCtx)

	if !checkIfBucketIsVersioned(ctx, targetAliasedURL) {
		fatalIf(errDummy().Trace(), "Undo command works only with S3 versioned-enabled buckets.")
	}

	return undoURL(ctx, targetAliasedURL, last, recursive, dryRun, action)
}
