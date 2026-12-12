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
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
)

// ilm restore specific flags.
var (
	ilmRestoreFlags = []cli.Flag{
		cli.IntFlag{
			Name:  "days",
			Value: 1,
			Usage: "keep the restored copy for N days",
		},
		cli.BoolFlag{
			Name:  "recursive, r",
			Usage: "apply recursively",
		},
		cli.BoolFlag{
			Name:  "versions",
			Usage: "restore all object versions of the selected key or recursive prefix",
		},
		cli.StringFlag{
			Name:  "version-id, vid",
			Usage: "select a specific version id",
		},
	}
)

var ilmRestoreCmd = cli.Command{
	Name:         "restore",
	Usage:        "restore archived objects",
	Action:       mainILMRestore,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(append(ilmRestoreFlags, encCFlag), globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET

DESCRIPTION:
  Restore a copy of one or more objects from its remote tier. This copy automatically expires
  after the specified number of days (Default 1 day).

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}

EXAMPLES:
  1. Restore one specific object
     {{.Prompt}} {{.HelpName}} mysilo/mybucket/path/to/object

  2. Restore a specific object version
     {{.Prompt}} {{.HelpName}} --vid "CL3sWgdSN2pNntSf6UnZAuh2kcu8E8si" mysilo/mybucket/path/to/object

  3. Restore all objects under a specific prefix
     {{.Prompt}} {{.HelpName}} --recursive mysilo/mybucket/dir/

  4. Restore all objects with all versions under a specific prefix
     {{.Prompt}} {{.HelpName}} --recursive --versions mysilo/mybucket/dir/

  5. Restore an SSE-C encrypted object.
     {{.Prompt}} {{.HelpName}} --enc-c "mysilo/mybucket/=MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDA" mysilo/mybucket/myobject.txt
`,
}

// checkILMRestoreSyntax - validate arguments passed by user
func checkILMRestoreSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 1 {
		showCommandHelpAndExit(ctx, globalErrorExitStatus)
	}

	if ctx.Int("days") <= 0 {
		fatalIf(errDummy().Trace(), "--days should be equal or greater than 1")
	}
}

type restoreTarget struct {
	url, versionID string
	client         Client // nil if the request failed
}

type restoreResult struct {
	err     *probe.Error
	message string
}

// List once and pass the exact requested versions to the status checker.
func sendRestoreRequests(ctx context.Context, targetAlias, targetURL, targetVersionID string, recursive, applyOnVersions bool, days int, pending chan<- restoreTarget, sent chan<- restoreResult) {
	defer close(pending)
	defer close(sent)

	var prev string
	send := func(url, versionID string) {
		client, err := newClientFromAlias(targetAlias, url)
		if err == nil {
			err = client.Restore(ctx, versionID, days)
		}
		if err != nil {
			sent <- restoreResult{err.Trace(), "Unable to send restore request."}
			// Keep failures in version order so a partially restored key
			// is not counted as fully restored.
			client = nil
		} else if prev != url {
			prev = url
			sent <- restoreResult{}
		}
		pending <- restoreTarget{url, versionID, client}
	}

	if !recursive && !applyOnVersions {
		if ctx.Err() == nil {
			send(targetURL, targetVersionID)
		}
		return
	}

	client, err := newClientFromAlias(targetAlias, targetURL)
	if err != nil {
		sent <- restoreResult{err.Trace(), "Unable to list folder."}
		return
	}
	seen := false
	for content := range client.List(ctx, objectListOptions(recursive, applyOnVersions, time.Time{})) {
		if ctx.Err() != nil {
			continue // Drain the listing without issuing more requests.
		}
		seen = true
		if content.Err != nil {
			sent <- restoreResult{content.Err.Trace(client.GetURL().String()), "Unable to list restore targets."}
			if applyOnVersions && prev != "" {
				// A malformed version identifies its key. A failed page can
				// interrupt the last key in this bucket, never another bucket.
				bucket, key := url2BucketAndObject(&content.URL)
				prevBucket, _ := url2BucketAndObject(newClientURL(prev))
				if bucket == prevBucket && (key == "" || content.URL.String() == prev) {
					pending <- restoreTarget{url: prev}
				}
			}
			continue
		}
		send(content.URL.String(), content.VersionID)
	}
	if !recursive && !seen && ctx.Err() == nil {
		sent <- restoreResult{probe.NewError(ObjectMissing{}).Trace(targetURL), "No object versions found to restore."}
	}
}

func waitRestoreObject(ctx context.Context, targetAlias string, target restoreTarget, encKeyDB map[string][]prefixSSEPair) *probe.Error {
	opts := StatOptions{
		versionID: target.versionID,
		sse:       getSSE(targetAlias+target.client.GetURL().Path, encKeyDB[targetAlias]),
		headOnly:  true,
	}
	for {
		st, err := target.client.Stat(ctx, opts)
		if err != nil {
			return err
		}
		if st.Restore == nil {
			return probe.NewError(fmt.Errorf("`%s` did not receive restore request", target.url))
		}
		if !st.Restore.OngoingRestore {
			return nil
		}
		select {
		case <-ctx.Done():
			return probe.NewError(ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

func checkRestoreStatus(ctx context.Context, targetAlias string, encKeyDB map[string][]prefixSSEPair, pending <-chan restoreTarget, finished chan<- *probe.Error) {
	defer close(finished)

	// Versions of a key are adjacent in the listing. Count the object
	// once, after every selected version has finished.
	var prev string
	var complete bool
	for target := range pending {
		if ctx.Err() != nil {
			continue
		}
		if target.url != prev {
			if complete {
				finished <- nil
			}
			prev, complete = target.url, true
		}
		if target.client == nil {
			complete = false
			continue
		}
		if err := waitRestoreObject(ctx, targetAlias, target, encKeyDB); err != nil {
			complete = false
			finished <- err
		}
	}
	if complete && ctx.Err() == nil {
		finished <- nil
	}
}

var dotCycle = 0

// Clear and print text in the same line
func printStatus(msg string, args ...any) {
	if globalJSON {
		return
	}

	dotCycle++
	dots := bytes.Repeat([]byte{'.'}, dotCycle%3+1)
	fmt.Print("\n\033[1A\033[K")
	fmt.Printf(msg+string(dots), args...)
}

// Consume both stages concurrently so a slow restore does not block new requests.
func showRestoreStatus(ctx context.Context, requests <-chan restoreResult, restores <-chan *probe.Error) error {
	var sent, finished int
	var failed bool
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for requests != nil || restores != nil {
		select {
		case result, ok := <-requests:
			if !ok {
				requests = nil
				if !globalJSON {
					fmt.Println()
				}
			} else if result.err != nil {
				failed = true
				errorIf(result.err, "%s", result.message)
			} else {
				sent++
			}
		case err, ok := <-restores:
			if !ok {
				restores = nil
			} else if err != nil {
				failed = true
				errorIf(err.Trace(), "Unable to check for restore status")
			} else {
				finished++
			}
		case <-ticker.C:
		}
		if requests != nil {
			printStatus("Sent restore requests to %d object(s)", sent)
		} else {
			printStatus("%d/%d object(s) successfully restored", finished, sent)
		}
	}

	if !globalJSON {
		fmt.Println()
	}
	if err := ctx.Err(); err != nil {
		if !failed {
			errorIf(probe.NewError(err), "Restore canceled.")
		}
		return exitStatus(globalCancelExitStatus)
	}
	if globalJSON && (!failed || sent > 0) {
		type ilmRestore struct {
			Status   string `json:"status"`
			Restored int    `json:"restored"`
		}
		msg := ilmRestore{Status: "success", Restored: finished}
		if failed {
			msg.Status = "failure"
		}
		msgBytes, _ := json.Marshal(msg)
		fmt.Println(string(msgBytes))
	}
	if failed {
		return exitStatus(globalErrorExitStatus)
	}
	return nil
}

func mainILMRestore(cliCtx *cli.Context) error {
	ctx, cancelILMRestore := context.WithCancel(globalContext)
	defer cancelILMRestore()

	checkILMRestoreSyntax(cliCtx)

	args := cliCtx.Args()
	aliasedURL := args.Get(0)

	versionID := versionIDFlag(cliCtx)
	recursive := cliCtx.Bool("recursive")
	includeVersions := cliCtx.Bool("versions")
	days := cliCtx.Int("days")

	encKeyDB, err := validateAndCreateEncryptionKeys(cliCtx)
	fatalIf(err, "Unable to parse encryption keys.")

	targetAlias, targetURL, _ := mustExpandAlias(aliasedURL)
	if targetAlias == "" {
		fatalIf(errDummy().Trace(), "Unable to restore the given URL")
	}

	// Bound the number of outstanding versions to one S3 listing page.
	pending := make(chan restoreTarget, 1000)
	requests := make(chan restoreResult)
	restores := make(chan *probe.Error)
	go sendRestoreRequests(ctx, targetAlias, targetURL, versionID, recursive, includeVersions, days, pending, requests)
	go checkRestoreStatus(ctx, targetAlias, encKeyDB, pending, restores)
	return showRestoreStatus(ctx, requests, restores)
}
