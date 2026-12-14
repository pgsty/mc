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
	"maps"
	"os"
	"path/filepath"

	"github.com/fatih/color"
	"github.com/minio/cli"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/pgsty/silo-pkg/v3/console"
)

// mv command flags.
var (
	mvFlags = []cli.Flag{
		cli.BoolFlag{
			Name:  "recursive, r",
			Usage: "move recursively",
		},
		cli.StringFlag{
			Name:  "older-than",
			Usage: "move objects older than value in duration string (e.g. 7d10h31s)",
		},
		cli.StringFlag{
			Name:  "newer-than",
			Usage: "move objects newer than value in duration string (e.g. 7d10h31s)",
		},
		cli.StringFlag{
			Name:  "storage-class, sc",
			Usage: "set storage class for new object(s) on target",
		},
		cli.StringFlag{
			Name:  "attr",
			Usage: "add custom metadata for the object",
		},
		cli.BoolFlag{
			Name:  "preserve, a",
			Usage: "preserve filesystem attributes (mode, ownership, timestamps)",
		},
		cli.BoolFlag{
			Name:  "disable-multipart",
			Usage: "disable multipart upload feature",
		},
		cli.StringFlag{
			Name:  "tags",
			Usage: "apply one or more tags to the uploaded objects",
		},
		checksumFlag,
	}
)

// Move command.
var mvCmd = cli.Command{
	Name:         "mv",
	Usage:        "move objects",
	Action:       mainMove,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(append(mvFlags, encFlags...), globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] SOURCE [SOURCE...] TARGET

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}

ENVIRONMENT VARIABLES:
  MC_ENC_KMS: KMS encryption key in the form of (alias/prefix=key).
  MC_ENC_S3: S3 encryption key in the form of (alias/prefix=key).

EXAMPLES:
  01. Move a list of objects from local file system to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} Music/*.ogg s3/jukebox/

  02. Move a folder recursively from Silo/MinIO cloud storage to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --recursive mysilo/mybucket/ s3/mybucket/

  03. Move multiple local folders recursively to Silo/MinIO cloud storage.
      {{.Prompt}} {{.HelpName}} --recursive backup/2014/ backup/2015/ mysilo/archive/

  04. Move a bucket recursively from aliased Amazon S3 cloud storage to local filesystem on Windows.
      {{.Prompt}} {{.HelpName}} --recursive s3\documents\2014\ C:\Backups\2014

  05. Move files older than 7 days and 10 hours from Silo/MinIO cloud storage to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --older-than 7d10h mysilo/mybucket/myfolder/ s3/mybucket/

  06. Move files newer than 7 days and 10 hours from Silo/MinIO cloud storage to a local path.
      {{.Prompt}} {{.HelpName}} --newer-than 7d10h mysilo/mybucket/myfolder/ ~/latest/

  07. Move an object with name containing unicode characters to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} 本語 s3/andoria/

  08. Move a local folder with space separated characters to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --recursive 'workdir/documents/May 2014/' s3/mycloud

  09. Move a list of objects from local file system to Silo/MinIO cloud storage with specified metadata, separated by ";"
      {{.Prompt}} {{.HelpName}} --attr "key1=value1;key2=value2" Music/*.mp4 mysilo/mybucket/

  10. Move a list of objects from local file system to Silo/MinIO cloud storage and set tags to the uploaded objects
      {{.Prompt}} {{.HelpName}} --tag "key1=value1" Music/*.mp4 mysilo/mybucket/

  11. Move a folder recursively from Silo/MinIO cloud storage to Amazon S3 cloud storage with Cache-Control and custom metadata, separated by ";".
      {{.Prompt}} {{.HelpName}} --attr "Cache-Control=max-age=90000,min-fresh=9000;key1=value1;key2=value2" --recursive mysilo/mybucket/myfolder/ s3/mybucket/

  12. Move a text file to an object storage and assign REDUCED_REDUNDANCY storage-class to the uploaded object.
      {{.Prompt}} {{.HelpName}} --storage-class REDUCED_REDUNDANCY myobject.txt mysilo/mybucket

  13. Move a text file to an object storage and preserve the file system attribute as metadata.
      {{.Prompt}} {{.HelpName}} -a myobject.txt mysilo/mybucket

  14. Move a text file to an object storage and disable multipart upload feature.
      {{.Prompt}} {{.HelpName}} --disable-multipart myobject.txt mysilo/mybucket

  15. Move a folder using client provided encryption keys from Amazon S3 to Silo/MinIO cloud storage.
      {{.Prompt}} {{.HelpName}} --r --enc-c "s3/documents/=MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MBB" --enc-c "mysilo/documents/=MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDA" s3/documents/ mysilo/documents/

  16. Move a folder using specific server managed encryption keys from Amazon S3 to Silo/MinIO cloud storage.
      {{.Prompt}} {{.HelpName}} --r --enc-s3 "s3/documents" --enc-s3 "mysilo/documents" s3/documents/ mysilo/documents/

  17. Add SHA256 checksum to move a text file to Silo/MinIO cloud storage.
      {{.Prompt}} {{.HelpName}} --checksum SHA256 myobject.txt mysilo/mybucket
`,
}

// A local move may include both a file and links to it. Finish every
// read before removing any entry. Use the spillable inventory for regular
// files and keep the two FileInfo values needed to verify each symlink.
type localMovePlan struct {
	files mirrorQueue
	links []URLs
}

func (p *localMovePlan) add(u URLs) error {
	source := u.SourceContent
	if source.moveEntry == nil || source.openedFile == nil || !source.Type.IsRegular() {
		return errors.New("cannot identify local move source")
	}
	if source.moveEntry.Mode()&os.ModeSymlink != 0 {
		p.links = append(p.links, u)
		return nil
	}
	if !os.SameFile(source.moveEntry, source.openedFile) {
		return errors.New("local source changed during move")
	}
	id, err := listedMirrorID(source.URL.Path, source.openedFile)
	if err != nil {
		return err
	}
	// Only the identities and receipt fields must survive the transfer.
	u.SourceContent = &ClientContent{URL: source.URL, Type: source.Type, Size: source.Size, Time: source.Time, LocalID: id}
	u.TargetContent = &ClientContent{URL: u.TargetContent.URL}
	return p.files.add(u)
}

func (p *localMovePlan) finish(ctx context.Context, report func(URLs)) error {
	defer p.files.close()
	if err := p.files.flush(); err != nil {
		return err
	}
	// Verify all referents first: a second link can point through the first.
	for i, u := range p.links {
		if err := ctx.Err(); err != nil {
			return err
		}
		s := u.SourceContent
		target, err := os.Stat(s.URL.Path)
		if err == nil && (!os.SameFile(s.openedFile, target) || s.Size != target.Size() || !s.Time.Equal(target.ModTime())) {
			err = errors.New("local link target changed during move")
		}
		p.links[i] = moveResult(u, err)
	}
	for _, u := range p.links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if u.Error == nil {
			u = moveResult(u, removeMoveFile(u.SourceContent))
		}
		report(u)
	}
	return p.files.replay(ctx, func(u URLs) {
		report(moveResult(u, removeMoveFile(u.SourceContent)))
	})
}

// Inspect the entry actually claimed for removal. A pathname can be
// replaced between a successful stat and a subsequent unlink.
func removeMoveFile(source *ClientContent) error {
	dir, name := filepath.Split(source.URL.Path)
	if dir == "" {
		dir = "."
	}
	parent, err := os.OpenRoot(dir)
	if os.IsPermission(err) && source.LocalID != nil {
		return removeMoveWithoutListing(dir, source)
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	if source.LocalID != nil {
		removed, err := removeMirrorLocal(parent, parent, source)
		if err == nil && !removed {
			return errors.New("local source disappeared during move")
		}
		return err
	}

	// Copy through a symlink, but claim and remove only the link itself.
	current, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if current.Mode()&os.ModeSymlink == 0 || !os.SameFile(source.moveEntry, current) {
		return errors.New("local link changed during move")
	}
	stage, err := newMirrorStage(parent, name)
	if err != nil {
		return err
	}
	if err = claimMirrorOriginal(stage); err == nil {
		claimed, statErr := stage.dir.Lstat("original")
		if statErr == nil && os.SameFile(source.moveEntry, claimed) {
			err = stage.dir.Remove("original")
		} else {
			err = errors.Join(errors.New("local link changed during move"), statErr,
				mirrorRenameExclusive(stage.dir, "original", parent, name))
		}
	}
	return errors.Join(err, stage.close())
}

// A Unix directory can allow renaming a known file without granting
// permission to list the directory. Pin a private child in that case.
// Never fall back to unlinking the public name after a stat.
func removeMoveWithoutListing(dir string, source *ClientContent) (result error) {
	path := source.URL.Path
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	id, err := listedMirrorID(path, info)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || *id != *source.LocalID || info.Size() != source.Size || !info.ModTime().Equal(source.Time) {
		return errors.New("local source changed during move")
	}
	temp, err := os.MkdirTemp(dir, ".mcli-move-")
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, os.Remove(temp))
	}()
	stage, err := os.OpenRoot(temp)
	if err != nil {
		return err
	}
	defer stage.Close()
	claimed := filepath.Join(temp, "original")
	if err := os.Rename(path, claimed); err != nil {
		return err
	}
	if err := source.checkLocal(stage, "original", true); err != nil {
		// A concurrent save won the rename. Only restore it if the public
		// name is still free. Keep an unrecognized entry for recovery.
		if saved, statErr := stage.Lstat("original"); statErr == nil && saved.Mode().IsRegular() {
			if linkErr := os.Link(claimed, path); linkErr == nil {
				return errors.Join(err, stage.Remove("original"))
			}
		}
		return fmt.Errorf("%w: recover the original at %s", err, claimed)
	}
	return stage.Remove("original")
}

func moveResult(u URLs, err error) URLs {
	if err != nil {
		return u.WithError(probe.NewError(fmt.Errorf("copied to %s but failed to remove source: %w", u.TargetContent.URL, err)))
	}
	return u
}

// Keep a remote move and its conditional deletion in the same worker.
func removeMoveSource(ctx context.Context, urls URLs, keys map[string][]prefixSSEPair) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source := urls.SourceContent
	clnt, err := newClientFromAlias(urls.SourceAlias, source.URL.String())
	if err != nil {
		return err.ToGoError()
	}
	s3, ok := clnt.(*S3Client)
	if !ok || !validCopyETag(source.ETag) {
		return errors.New("cannot safely identify source for conditional deletion")
	}
	bucket, key := s3.url2BucketAndObject()
	// Recheck the current key, never a named historical version. A new
	// version can have the same ETag, as can a metadata-only replacement.
	opts := minio.StatObjectOptions{ServerSideEncryption: getSSE(urls.SourceAlias+source.URL.Path, keys[urls.SourceAlias])}
	if len(source.Tags) > 0 {
		opts.Set("X-Amz-Tagging-Directive", "ACCESS")
	}
	current, err := s3.getObjectStat(ctx, bucket, key, opts)
	if err != nil {
		return err.ToGoError()
	}
	before, after := make(map[string]string), make(map[string]string)
	collectCopyMetadata(before, source)
	collectCopyMetadata(after, current)
	if current.VersionID != source.VersionID || current.ETag != source.ETag || current.Size != source.Size ||
		!current.Time.Equal(source.Time) || !maps.Equal(before, after) || !maps.Equal(current.Tags, source.Tags) ||
		current.Metadata["X-Amz-Tagging-Count"] != source.Metadata["X-Amz-Tagging-Count"] {
		return errors.New("source changed during move")
	}

	// SILO evaluates If-Match under the delete lock. Do not set VersionID:
	// a normal move creates a marker in a versioned bucket and must never
	// purge the copied version or expose a previous one. Never retry a
	// failed condition with an unconditional or multi-object delete.
	var remove minio.RemoveObjectOptions
	remove.SetMatchETag(source.ETag)
	return s3.api.RemoveObject(ctx, bucket, key, remove)
}

// mainMove is the entry point for mv command.
func mainMove(cliCtx *cli.Context) error {
	ctx, cancelMove := context.WithCancel(globalContext)
	defer cancelMove()

	checkCopySyntax(cliCtx)
	console.SetColor("Copy", color.New(color.FgGreen, color.Bold))

	if cliCtx.NArg() == 2 {
		args := cliCtx.Args()
		srcURL := args.Get(0)
		dstURL := args.Get(1)
		if isURLPrefix(srcURL, dstURL) {
			fatalIf(errDummy().Trace(), fmt.Sprintf("The source %v and destination %v cannot be subdirectories of each other", srcURL, dstURL))
			return nil
		}
	}

	var err *probe.Error

	encKeyDB, err := validateAndCreateEncryptionKeys(cliCtx)
	fatalIf(err, "Unable to parse encryption keys.")

	return doCopySession(ctx, cancelMove, cliCtx, encKeyDB, true)
}
