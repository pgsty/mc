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
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/pgsty/silo-pkg/v3/console"
)

var rbFlags = []cli.Flag{
	cli.BoolFlag{
		Name:  "force",
		Usage: "force a recursive remove operation on all object versions",
	},
	cli.BoolFlag{
		Name:  "dangerous",
		Usage: "allow site-wide removal of objects",
	},
}

// remove a bucket.
var rbCmd = cli.Command{
	Name:         "rb",
	Usage:        "remove a bucket",
	Action:       mainRemoveBucket,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(rbFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] TARGET [TARGET...]

  Without --force, the bucket or local directory must be empty when removed.
  Object versions and delete markers also keep a bucket from being empty.
{{if .VisibleFlags}}
FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}{{end}}
EXAMPLES:
  1. Remove an empty bucket on Amazon S3 cloud storage
     {{.Prompt}} {{.HelpName}} s3/mybucket

  2. Remove an empty local directory.
     {{.Prompt}} {{.HelpName}} /tmp/this/new/dir1

  3. Remove bucket 'jazz-songs' and all its contents
     {{.Prompt}} {{.HelpName}} --force s3/jazz-songs

  4. Remove all buckets and objects recursively from S3 host
     {{.Prompt}} {{.HelpName}} --force --dangerous s3
`,
}

// removeBucketMessage is container for delete bucket success and failure messages.
type removeBucketMessage struct {
	Status string `json:"status"`
	Bucket string `json:"bucket"`
}

// String colorized delete bucket message.
func (s removeBucketMessage) String() string {
	return console.Colorize("RemoveBucket", fmt.Sprintf("Removed `%s` successfully.", s.Bucket))
}

// JSON jsonified remove bucket message.
func (s removeBucketMessage) JSON() string {
	removeBucketJSONBytes, e := json.Marshal(s)
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")

	return string(removeBucketJSONBytes)
}

type rbTarget struct {
	raw    string
	client Client
	root   bool
}

// Resolve every target before removing anything so invalid aliases or later
// root targets abort preflight without partially deleting earlier arguments.
func resolveRbTargets(cliCtx *cli.Context) ([]rbTarget, error) {
	if !cliCtx.Args().Present() {
		showCommandHelpAndExit(cliCtx, 1)
	}
	isForce := cliCtx.Bool("force")
	isDangerous := cliCtx.Bool("dangerous")

	targets := make([]rbTarget, 0, len(cliCtx.Args()))
	var cErr error
	for _, raw := range cliCtx.Args() {
		clnt, err := newClient(raw)
		if err != nil {
			errorIf(err.Trace(raw), "Invalid target `%s`.", raw)
			cErr = exitStatus(globalErrorExitStatus)
			continue
		}
		var aliasURL string
		if clnt.GetURL().Type == objectStorage {
			if _, _, aliasCfg, _ := expandAlias(raw); aliasCfg != nil {
				aliasURL = aliasCfg.URL
			}
		}
		root, invalid := classifyRbTarget(raw, aliasURL, clnt.GetURL())
		if invalid {
			if clnt.GetURL().Type == fileSystem {
				fatalIf(errInvalidArgument().Trace(raw),
					"Refusing to remove local root or relative directory `%s`.", raw)
			}
			errorIf(probe.NewError(BucketNameEmpty{}).Trace(raw), "Invalid target `%s`.", raw)
			cErr = exitStatus(globalErrorExitStatus)
			continue
		}
		if !root && clnt.GetURL().Type == objectStorage {
			u := clnt.GetURL()
			if _, object := url2BucketAndObject(&u); object != "" {
				errorIf(probe.NewError(BucketInvalid{u.Path}), "Invalid target %s. Use mcli rm for objects and prefixes.", raw)
				cErr = exitStatus(globalErrorExitStatus)
				continue
			}
		}
		if root && (!isForce || !isDangerous) {
			fatalIf(errDummy().Trace(),
				"This operation results in **site-wide** removal of buckets. If you are really sure, retry this command with ‘--force’ and ‘--dangerous’ flags.")
		}
		targets = append(targets, rbTarget{raw: raw, client: clnt, root: root})
	}
	return targets, cErr
}

// Return a list of aliased urls of buckets under the passed url
func listBucketsURLs(ctx context.Context, clnt Client, url string) ([]string, *probe.Error) {
	alias, _ := url2Alias(url)
	if alias == "" {
		alias = url
	}
	entries, err := clnt.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	buckets := make([]string, 0, len(entries))
	for _, entry := range entries {
		buckets = append(buckets, path.Join(alias, entry.URL.Path))
	}
	return buckets, nil
}

// Delete all versions and delete markers selected by a recursive operation.
func deleteBucket(ctx context.Context, clnt Client, url string, isForce bool) *probe.Error {
	targetAlias, _ := url2Alias(url)
	contentCh := make(chan *ClientContent)
	resultCh := clnt.Remove(ctx, false, false, false, false, contentCh)

	listCtx, cancelList := context.WithCancel(ctx)
	defer cancelList()
	listed := make(chan struct{})
	var listErr *probe.Error
	go func() {
		defer close(listed)
		defer close(contentCh)
		opts := ListOptions{
			Recursive:         true,
			WithOlderVersions: true,
			WithDeleteMarkers: true,
			ShowDir:           DirLast,
		}

		for content := range clnt.List(listCtx, opts) {
			if listCtx.Err() != nil {
				continue
			}
			if content.Err != nil {
				listErr = content.Err
				cancelList()
				continue
			}

			urlString := content.URL.Path

			select {
			case contentCh <- content:
			case <-listCtx.Done():
				continue
			}

			// list internally mimics recursive directory listing of object prefixes for s3 similar to FS.
			// The rmMessage needs to be printed only for actual buckets being deleted and not objects.
			tgt := strings.TrimPrefix(urlString, "/")
			if !strings.Contains(tgt, "/") && tgt != targetAlias {
				printMsg(removeBucketMessage{
					Bucket: targetAlias + urlString, Status: "success",
				})
			}
		}
	}()

	// Drain the remover even on error; the producer owns the input channel.
	var removeErr *probe.Error
	for result := range resultCh {
		if result.Err != nil && removeErr == nil {
			removeErr = result.Err
			cancelList()
		}
	}
	cancelList()
	<-listed
	if removeErr != nil {
		return removeErr.Trace(url)
	}
	if listErr != nil {
		return listErr.Trace(url)
	}
	if ctx.Err() != nil {
		return probe.NewError(ctx.Err())
	}
	// Remove a bucket without force flag first because force
	// won't work if a bucket has some locking rules, that's
	// why we start with regular bucket removal first.
	err := clnt.RemoveBucket(ctx, false)
	if err != nil {
		if isForce && minio.ToErrorResponse(err.ToGoError()).Code == "BucketNotEmpty" {
			return clnt.RemoveBucket(ctx, true)
		}
	}

	return err
}

// Classify against the resolved client URL so ./alias stays a local directory,
// genuine S3 site roots require --force --dangerous, and malformed empty-bucket
// S3 paths or local filesystem roots are rejected unconditionally.
func classifyRbTarget(raw, aliasURL string, u ClientURL) (siteRoot, invalid bool) {
	if u.Type == objectStorage {
		return classifyS3Removal(raw, aliasURL, u)
	}
	name := filepath.Base(raw)
	resolved := filepath.Clean(u.Path)
	if name == "." || name == ".." || filepath.Dir(resolved) == resolved {
		return false, true
	}
	return false, false
}

// mainRemoveBucket is entry point for rb command.
func mainRemoveBucket(cliCtx *cli.Context) error {
	ctx, cancelRemoveBucket := context.WithCancel(globalContext)
	defer cancelRemoveBucket()

	// Additional command specific theme customization.
	console.SetColor("RemoveBucket", color.New(color.FgGreen, color.Bold))

	targets, cErr := resolveRbTargets(cliCtx)
	if cErr != nil {
		return cErr
	}
	isForce := cliCtx.Bool("force")

	for _, t := range targets {
		targetURL, clnt := t.raw, t.client
		info, err := clnt.Stat(ctx, StatOptions{})
		if err != nil {
			switch err.ToGoError().(type) {
			case BucketNameEmpty:
			case BucketDoesNotExist:
				if isForce {
					continue
				}
				errorIf(err.Trace(targetURL), "Unable to validate target `%s`.", targetURL)
				cErr = exitStatus(globalErrorExitStatus)
				continue
			default:
				errorIf(err.Trace(targetURL), "Unable to validate target `%s`.", targetURL)
				cErr = exitStatus(globalErrorExitStatus)
				continue
			}
		}

		// DeleteBucket (and rmdir locally) checks emptiness at the instant of
		// removal. An earlier listing cannot authorize recursive deletion.
		if !isForce || clnt.GetURL().Type == fileSystem {
			if clnt.GetURL().Type == fileSystem && !info.Type.IsDir() {
				fatalIf(probe.NewError(PathNotADirectory{Path: targetURL}), "Failed to remove `%s`.", targetURL)
			}
			e := clnt.RemoveBucket(ctx, isForce)
			if e != nil && (minio.ToErrorResponse(e.ToGoError()).Code == "BucketNotEmpty" || isSysErrNotEmpty(e.ToGoError())) {
				fatalIf(e, "`%s` is not empty. Retry with ‘--force’ to remove its contents.", targetURL)
			}
			fatalIf(e.Trace(targetURL), "Failed to remove `%s`.", targetURL)
			printMsg(removeBucketMessage{Bucket: targetURL, Status: "success"})
			continue
		}

		var bucketsURL []string
		if t.root {
			bucketsURL, err = listBucketsURLs(ctx, clnt, targetURL)
			fatalIf(err.Trace(targetURL), "Failed to remove `"+targetURL+"`.")
		} else {
			bucketsURL = []string{targetURL}
		}

		for _, bucketURL := range bucketsURL {
			bucketClient := clnt
			if t.root {
				bucketClient, err = newClient(bucketURL)
				fatalIf(err.Trace(bucketURL), "Invalid target `%s`.", bucketURL)
			}
			e := deleteBucket(ctx, bucketClient, bucketURL, isForce)
			fatalIf(e.Trace(bucketURL), "Failed to remove `"+bucketURL+"`.")

			printMsg(removeBucketMessage{
				Bucket: bucketURL, Status: "success",
			})
		}
	}
	return cErr
}
