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
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

// du specific flags.
var (
	duFlags = []cli.Flag{
		cli.IntFlag{
			Name:  "depth, d",
			Usage: "print the total for a folder prefix only if it is N or fewer levels below the command line argument",
		},
		cli.BoolFlag{
			Name:  "recursive, r",
			Usage: "recursively print the total for a folder prefix",
		},
		cli.StringFlag{
			Name:  "rewind",
			Usage: "include all object versions no later than specified date",
		},
		cli.BoolFlag{
			Name:  "versions",
			Usage: "include all object versions",
		},
	}
)

// Summarize disk usage.
var duCmd = cli.Command{
	Name:         "du",
	Usage:        "summarize disk usage recursively",
	Action:       mainDu,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(duFlags, globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] TARGET

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}

EXAMPLES:
  1. Summarize disk usage of 'jazz-songs' bucket recursively.
     {{.Prompt}} {{.HelpName}} s3/jazz-songs

  2. Summarize disk usage of 'louis' prefix in 'jazz-songs' bucket upto two levels.
     {{.Prompt}} {{.HelpName}} --depth=2 s3/jazz-songs/louis/

  3. Summarize disk usage of 'jazz-songs' bucket at a fixed date/time
     {{.Prompt}} {{.HelpName}} --rewind "2020.01.01" s3/jazz-songs/

  4. Summarize disk usage of 'jazz-songs' bucket with all objects versions
     {{.Prompt}} {{.HelpName}} --versions s3/jazz-songs/
`,
}

// Structured message depending on the type of console.
type duMessage struct {
	Prefix     string `json:"prefix"`
	Size       int64  `json:"size"`
	Objects    int64  `json:"objects"`
	Status     string `json:"status"`
	IsVersions bool   `json:"isVersions"`
}

// Colorized message for console printing.
func (r duMessage) String() string {
	humanSize := strings.Join(strings.Fields(humanize.IBytes(uint64(r.Size))), "")
	cnt := fmt.Sprintf("%d object", r.Objects)
	if r.IsVersions {
		cnt = fmt.Sprintf("%d version", r.Objects)
	}
	if r.Objects != 1 {
		cnt += "s" // pluralize
	}
	if r.Status == "partial" {
		cnt += " (partial)"
	}
	return fmt.Sprintf("%s\t%s\t%s", console.Colorize("Size", humanSize),
		console.Colorize("Objects", cnt),
		console.Colorize("Prefix", r.Prefix))
}

// JSON'ified message for scripting.
func (r duMessage) JSON() string {
	msgBytes, e := json.MarshalIndent(r, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")
	return string(msgBytes)
}

// Preserve the first separator of a local root. On Windows a run of
// separators like "//" can itself be parsed as a UNC volume, so check
// for an empty base before asking for the volume name.
func duLocalPrefix(name string) string {
	end := len(name)
	for end > 0 && os.IsPathSeparator(name[end-1]) {
		end--
	}
	if end < len(name) && (end == 0 || end == len(filepath.VolumeName(name))) {
		return name[:end+1]
	}
	return strings.Trim(name, "/")
}

func du(ctx context.Context, urlStr string, timeRef time.Time, withVersions bool, depth int) (sz, objs int64, err error) {
	targetAlias, targetURL, _ := mustExpandAlias(urlStr)

	if !strings.HasSuffix(targetURL, "/") {
		targetURL += "/"
	}

	clnt, pErr := newClientFromAlias(targetAlias, targetURL)
	if pErr != nil {
		errorIf(pErr.Trace(urlStr), "Failed to summarize disk usage `%s`.", urlStr)
		return 0, 0, exitStatus(globalErrorExitStatus) // End of journey.
	}

	// No disk usage details below this level,
	// just do a recursive listing
	recursive := depth == 1

	// A listing may include the requested prefix's own marker. S3 keys
	// must match exactly, including repeated and trailing slashes.
	target := clnt.GetURL()
	if target.Type == fileSystem {
		target.Path = path.Clean(target.Path)
	}

	opts := ListOptions{
		TimeRef:           timeRef,
		WithOlderVersions: withVersions,
		Recursive:         recursive,
		ShowDir:           DirFirst,
	}
	if !recursive && target.Type == objectStorage && target.Path == "/" {
		// A version listing at the alias root includes both buckets and
		// their contents. Visit only buckets here and apply history options
		// when descending into each one.
		opts.TimeRef = time.Time{}
		opts.WithOlderVersions = false
	}
	contentCh := clnt.List(ctx, opts)
	size := int64(0)
	objects := int64(0)
	for content := range contentCh {
		if content.Err != nil {
			switch content.Err.ToGoError().(type) {
			case BrokenSymlink, TooManyLevelsSymlink, ObjectOnGlacier:
				continue
			case PathInsufficientPermission:
				errorIf(content.Err.Trace(clnt.GetURL().String()), "Unable to list folder.")
			default:
				errorIf(content.Err.Trace(urlStr), "Failed to find disk usage of `%s` recursively.", urlStr)
			}
			err = exitStatus(globalErrorExitStatus)
			continue
		}

		if content.URL.Path == target.Path {
			continue
		}

		if content.Type.IsDir() && !recursive {
			depth := depth
			if depth > 0 {
				depth--
			}

			// S3 paths already start with /bucket. Local paths have no alias.
			subDirAlias := targetAlias + content.URL.Path
			// A failed subtree still contributes the entries we could read.
			// Propagate its partial status up without losing later siblings.
			used, n, childErr := du(ctx, subDirAlias, timeRef, withVersions, depth)
			if childErr != nil {
				err = childErr
			}
			size += used
			objects += n
		} else {
			if !content.IsDeleteMarker && !content.Type.IsDir() {
				size += content.Size
				objects++
			}
		}
	}

	if depth != 0 {
		// Keep the original local path since fsNew makes relative paths absolute.
		var prefix string
		if target.Type == objectStorage {
			prefix = strings.Trim(target.Path, "/")
		} else {
			prefix = duLocalPrefix(targetURL)
		}

		status := "success"
		if err != nil {
			status = "partial"
		}
		printMsg(duMessage{
			Prefix:     prefix,
			Size:       size,
			Objects:    objects,
			Status:     status,
			IsVersions: withVersions,
		})
	}

	return size, objects, err
}

// isDuDir checks the namespace that du will traverse. A historical
// directory may have no current children or be shadowed by a live object.
// Probe the literal directory prefix in history, then apply the cutoff
// only when counting. An explicit trailing slash still permits an empty view.
func isDuDir(ctx context.Context, target string, history bool) bool {
	if history {
		if _, expanded, cfg := mustExpandAlias(target); cfg != nil {
			// Alias, bucket and explicit directory roots can be listed
			// directly. Only bare keys need disambiguation.
			if _, key := url2BucketAndObject(newClientURL(expanded)); key == "" || strings.HasSuffix(key, "/") {
				return true
			}
			_, entry, err := url2Stat(ctx, url2StatOptions{urlStr: target + "/", includeVersions: true})
			if err != nil && errors.As(err.ToGoError(), &ObjectMissing{}) {
				return false
			}
			fatalIf(err, "Unable to stat `"+target+"`.")
			return entry.Type.IsDir()
		}
	}
	isDir, _ := isAliasURLDir(ctx, target, nil, time.Time{}, false)
	return isDir
}

// main for du command.
func mainDu(cliCtx *cli.Context) error {
	if !cliCtx.Args().Present() {
		showCommandHelpAndExit(cliCtx, 1)
	}

	// Set colors.
	console.SetColor("Remove", color.New(color.FgGreen, color.Bold))
	console.SetColor("Prefix", color.New(color.FgCyan, color.Bold))
	console.SetColor("Objects", color.New(color.FgGreen))
	console.SetColor("Size", color.New(color.FgYellow))

	ctx, cancelRm := context.WithCancel(globalContext)
	defer cancelRm()

	// du specific flags.
	depth := cliCtx.Int("depth")
	if depth == 0 {
		if cliCtx.Bool("recursive") {
			if !cliCtx.IsSet("depth") {
				depth = -1
			}
		} else {
			depth = 1
		}
	}

	_, timeRef, withVersions, _ := parseSourceVersionFlags(cliCtx, cliCtx.Args())

	var duErr error
	for _, urlStr := range cliCtx.Args() {
		if !isDuDir(ctx, urlStr, withVersions || !timeRef.IsZero()) {
			fatalIf(errInvalidArgument().Trace(urlStr), fmt.Sprintf("Source `%s` is not a folder. Only folders are supported by 'du' command.", urlStr))
		}

		if _, _, err := du(ctx, urlStr, timeRef, withVersions, depth); duErr == nil {
			duErr = err
		}
	}

	return duErr
}
