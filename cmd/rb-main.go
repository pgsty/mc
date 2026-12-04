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
{{if .VisibleFlags}}
FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}{{end}}
EXAMPLES:
  1. Remove an empty bucket on Amazon S3 cloud storage
     {{.Prompt}} {{.HelpName}} s3/mybucket

  2. Remove a directory hierarchy.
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

// Validate command line arguments.
func checkRbSyntax(cliCtx *cli.Context) {
	if !cliCtx.Args().Present() {
		exitCode := 1
		showCommandHelpAndExit(cliCtx, exitCode)
	}
	// Set command flags from context.
	isForce := cliCtx.Bool("force")
	isDangerous := cliCtx.Bool("dangerous")

	for _, url := range cliCtx.Args() {
		if isS3NamespaceRemoval(url) {
			if isForce && isDangerous {
				continue
			}
			fatalIf(errDummy().Trace(),
				"This operation results in **site-wide** removal of buckets. If you are really sure, retry this command with ‘--force’ and ‘--dangerous’ flags.")
		}
	}
}

// Return a list of aliased urls of buckets under the passed url
func listBucketsURLs(ctx context.Context, url string) ([]string, *probe.Error) {
	clnt, err := newClient(url)
	if err != nil {
		return nil, err
	}
	entries, err := clnt.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	buckets := make([]string, 0, len(entries))
	for _, entry := range entries {
		buckets = append(buckets, path.Join(url, entry.URL.Path))
	}
	return buckets, nil
}

// Delete all eligible versions and delete markers. A retained key keeps its bucket.
func deleteBucket(ctx context.Context, url string, isForce bool, keep func(string) bool) *probe.Error {
	targetAlias, targetURL, _ := mustExpandAlias(url)
	clnt, pErr := newClientFromAlias(targetAlias, targetURL)
	if pErr != nil {
		return pErr
	}
	contentCh := make(chan *ClientContent)
	resultCh := clnt.Remove(ctx, false, false, false, false, contentCh)

	listCtx, cancelList := context.WithCancel(ctx)
	defer cancelList()
	listed := make(chan struct{})
	var retained bool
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
			if keep != nil && keep(strings.TrimPrefix(urlString, "/")) {
				retained = true
				continue
			}

			select {
			case contentCh <- content:
			case <-listCtx.Done():
				continue
			}

			// list internally mimics recursive directory listing of object prefixes for s3 similar to FS.
			// The rmMessage needs to be printed only for actual buckets being deleted and not objects.
			tgt := strings.TrimPrefix(urlString, string(filepath.Separator))
			if !strings.Contains(tgt, string(filepath.Separator)) && tgt != targetAlias {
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
	if retained {
		return nil
	}
	// Return early if prefix delete
	switch c := clnt.(type) {
	case *S3Client:
		_, object := c.url2BucketAndObject()
		if object != "" && isForce {
			return nil
		}
	default:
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

// isS3NamespaceRemoval returns true if alias
// is not qualified by bucket
func isS3NamespaceRemoval(url string) bool {
	// clean path for aliases like s3/.
	// Note: UNC path using / works properly in go 1.9.2 even though it breaks the UNC specification.
	url = filepath.ToSlash(filepath.Clean(url))
	// namespace removal applies only for non FS. So filter out if passed url represents a directory
	_, path := url2Alias(url)
	return (path == "")
}

// mainRemoveBucket is entry point for rb command.
func mainRemoveBucket(cliCtx *cli.Context) error {
	ctx, cancelRemoveBucket := context.WithCancel(globalContext)
	defer cancelRemoveBucket()

	// check 'rb' cli arguments.
	checkRbSyntax(cliCtx)
	isForce := cliCtx.Bool("force")

	// Additional command specific theme customization.
	console.SetColor("RemoveBucket", color.New(color.FgGreen, color.Bold))

	var cErr error
	for _, targetURL := range cliCtx.Args() {
		// Instantiate client for URL.
		clnt, err := newClient(targetURL)
		if err != nil {
			errorIf(err.Trace(targetURL), "Invalid target `%s`.", targetURL)
			cErr = exitStatus(globalErrorExitStatus)
			continue
		}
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
		if isS3NamespaceRemoval(targetURL) {
			bucketsURL, err = listBucketsURLs(ctx, targetURL)
			fatalIf(err.Trace(targetURL), "Failed to remove `"+targetURL+"`.")
		} else {
			bucketsURL = []string{targetURL}
		}

		for _, bucketURL := range bucketsURL {
			e := deleteBucket(ctx, bucketURL, isForce, nil)
			fatalIf(e.Trace(bucketURL), "Failed to remove `"+bucketURL+"`.")

			printMsg(removeBucketMessage{
				Bucket: bucketURL, Status: "success",
			})
		}
	}
	return cErr
}
