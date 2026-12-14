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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dustin/go-humanize"
	"golang.org/x/net/http/httpguts"

	"github.com/fatih/color"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/notification"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/minio/minio-go/v7/pkg/set"
	"github.com/pgsty/silo-pkg/v3/console"
	xnet "github.com/pgsty/silo-pkg/v3/net"
	"github.com/pgsty/silo-pkg/v3/wildcard"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// mirror specific flags.
var (
	mirrorFlags = []cli.Flag{
		cli.BoolFlag{
			Name:   "force",
			Usage:  "force allows forced overwrite or removal of object(s) on target",
			Hidden: true, // Hidden since this option is deprecated.
		},
		cli.BoolFlag{
			Name:  "overwrite",
			Usage: "overwrite object(s) on target if it differs from source",
		},
		cli.BoolFlag{
			Name:   "fake",
			Usage:  "perform a fake mirror operation",
			Hidden: true, // deprecated 2022
		},
		cli.BoolFlag{
			Name:  "dry-run",
			Usage: "preview the selected mirror operations without making changes",
		},
		cli.BoolFlag{
			Name:  "watch, w",
			Usage: "watch and synchronize changes (kqueue and inotify require readable source directories; local empty directories are included in the initial scan only)",
		},
		cli.BoolFlag{
			Name:  "remove",
			Usage: "remove extraneous object(s) on target (large plans need writable temporary storage)",
		},
		cli.StringFlag{
			Name:  "region",
			Usage: "specify region when creating new bucket(s) on target",
			Value: "us-east-1",
		},
		cli.BoolFlag{
			Name:  "preserve, a",
			Usage: "preserve file(s)/object(s) attributes and bucket(s) policy/locking configuration(s) on target bucket(s)",
		},
		cli.BoolFlag{
			Name:   "md5",
			Usage:  "force all upload(s) to calculate md5sum checksum",
			Hidden: true,
		},
		cli.BoolFlag{
			Name:   "multi-master",
			Usage:  "enable multi-master multi-site setup",
			Hidden: true,
		},
		cli.BoolFlag{
			Name:  "active-active",
			Usage: "enable active-active multi-site setup",
		},
		cli.BoolFlag{
			Name:  "disable-multipart",
			Usage: "disable multipart upload feature",
		},
		cli.StringSliceFlag{
			Name:  "exclude",
			Usage: "exclude object(s) that match specified object name pattern",
		},
		cli.StringSliceFlag{
			Name:  "exclude-bucket",
			Usage: "exclude bucket(s) that match specified bucket name pattern",
		},
		cli.StringSliceFlag{
			Name:  "exclude-storageclass",
			Usage: "exclude object(s) that match the specified storage class",
		},
		cli.StringFlag{
			Name:  "older-than",
			Usage: "filter object(s) older than value in duration string (e.g. 7d10h31s)",
		},
		cli.StringFlag{
			Name:  "newer-than",
			Usage: "filter object(s) newer than value in duration string (e.g. 7d10h31s)",
		},
		cli.StringFlag{
			Name:  "storage-class, sc",
			Usage: "specify storage class for new object(s) on target",
		},
		cli.StringFlag{
			Name:  "attr",
			Usage: "add custom metadata for all objects",
		},
		cli.StringFlag{
			Name:  "monitoring-address",
			Usage: "if specified, a new prometheus endpoint will be created to report mirroring activity. (eg: localhost:8081)",
		},
		cli.BoolFlag{
			Name:  "retry",
			Usage: "if specified, will enable retrying on a per object basis if errors occur",
		},
		cli.BoolFlag{
			Name:  "summary",
			Usage: "print a summary of the mirror session",
		},
		cli.BoolFlag{
			Name:  "skip-errors",
			Usage: "skip any errors when mirroring",
		},
		cli.IntFlag{
			Name:  "max-workers",
			Usage: "maximum number of concurrent copies (default: autodetect)",
		},
		checksumFlag,
	}
)

// Mirror folders recursively from a single source to many destinations
var mirrorCmd = cli.Command{
	Name:         "mirror",
	Usage:        "synchronize object(s) to a remote site",
	Action:       mainMirror,
	OnUsageError: onUsageError,
	Before:       setGlobalsFromContext,
	Flags:        append(append(mirrorFlags, encFlags...), globalFlags...),
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] SOURCE TARGET

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}

ENVIRONMENT VARIABLES:
  TMPDIR: temporary directory for large --remove plans on Unix. Use a writable volume in read-only containers.
  MC_ENC_KMS: KMS encryption key in the form of (alias/prefix=key).
  MC_ENC_S3: S3 encryption key in the form of (alias/prefix=key).

NOTES:
  Source and target must be different roots. In-place attribute updates are unsupported.
  When mirroring an S3 bucket or prefix to S3, include a bucket in the target path.
  The source cannot be inside the target. A copy-only mirror skips a target subtree inside the source.
  With --overwrite, --remove, --watch or --active-active, the roots must not overlap.
  For reciprocal --active-active mirrors, stop both jobs and upgrade both SILO sites
  and both clients together. In addition to normal read/write/delete permissions,
  grant s3:ReplicateObject and s3:ReplicateDelete on the destination keys.
  Use one pair per key. Same-alias roots require SILO write origin support and
  source HEAD Bucket access. Versioned server-side copies read a pinned source version.
  Whole-site active-active jobs require bucket origin support on both sites.
  Grant replication on the destination bucket's full object namespace for bucket
  creation and deletion. Prefix-only grants do not cover these operations.
  For whole-site --preserve, allow reading bucket lock settings. Existing target
  buckets must support the source lock and match any source default retention.
  Live copies into locked buckets recheck the rules on both sites. If they
  differ, reconcile the rules and rerun the mirror to copy skipped objects.
  Older servers may miss user copies or add versions, especially in mixed deployments.
  Retrying a local download reclaims abandoned, marked staging files in visited directories and copies the object again.
  A .mcli-replace-<UUID> directory that is empty or contains only an empty restore-target marker is left in place.
  Older clients left unmarked UUID-named files. Confirm their origin before removing them manually.
  With --remove, object copies and removals wait for both object listings to finish.
  A target-only object is kept if the source S3 key still exists or cannot be checked.
  Without --overwrite, mirror sends a creation condition on uploads and server-side
  copies. Copies and previews also check the exact destination key with HEAD.
  A filename conflict with an excluded local backup is reported as an error.
  A local lost+found directory that cannot be read is skipped. This also protects a destination
  lost+found and skips source objects that would be copied into it.
  A dry run does not create probe files. Two new names may still collide on the destination volume.

EXAMPLES:
  01. Mirror a bucket recursively from Silo/MinIO cloud storage to a bucket on Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} mysilo/photos/2014 s3/backup-photos

  02. Mirror a local folder recursively to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} backup/ s3/archive

  03. Only mirror files that are newer than 7 days, 10 hours and 30 minutes to Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --newer-than "7d10h30m" backup/ s3/archive

  04. Mirror a bucket from aliased Amazon S3 cloud storage to a folder on Windows.
      {{.Prompt}} {{.HelpName}} s3\documents\2014\ C:\backup\2014

  05. Mirror a bucket from aliased Amazon S3 cloud storage to a local folder use '--overwrite' to overwrite destination.
      {{.Prompt}} {{.HelpName}} --overwrite s3/mycloud mycloud-backup

  06. Mirror a bucket from Silo/MinIO cloud storage to a bucket on Amazon S3 cloud storage and remove any extraneous
      files on Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --remove mysilo/photos/2014 s3/backup-photos/2014

  07. Continuously mirror a local folder recursively to Silo/MinIO cloud storage. '--watch' continuously watches for
      new objects, uploads and removes extraneous files on Amazon S3 cloud storage.
      {{.Prompt}} {{.HelpName}} --remove --watch /var/lib/backups mysilo/backups

  08. Continuously mirror all buckets and objects from site 1 to site 2, removed buckets and objects will be reflected as well.
      {{.Prompt}} {{.HelpName}} --remove --watch site1-alias/ site2-alias/

  09. Mirror a bucket from aliased Amazon S3 cloud storage to a local folder.
      Exclude all .* files and *.temp files when mirroring. If an excluded source prefix and a local directory
      refer to the same entry under different spellings, --remove retains target-only files in that directory.
      {{.Prompt}} {{.HelpName}} --exclude ".*" --exclude "*.temp" s3/test ~/test

  10. Mirror all buckets from aliased Amazon S3 cloud storage to a local folder.
      Exclude test* buckets and backup* buckets when mirroring.
      {{.Prompt}} {{.HelpName}} --exclude-bucket 'test*' --exclude 'backup*' s3 ~/test

  11. Mirror objects newer than 10 days from bucket test to a local folder.
      {{.Prompt}} {{.HelpName}} --newer-than 10d s3/test ~/localfolder

  12. Mirror objects older than 30 days from Amazon S3 bucket test to a local folder.
      {{.Prompt}} {{.HelpName}} --older-than 30d s3/test ~/test

  13. Mirror server encrypted objects from Amazon S3 cloud storage to a bucket on Amazon S3 cloud storage
      {{.Prompt}} {{.HelpName}} --enc-c "mysilo/archive=MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDA" --enc-c "s3/archive=MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5BBB" s3/archive/ mysilo/archive/

  14. Mirror video files to another bucket and set Cache-Control on the destination objects.
      {{.Prompt}} {{.HelpName}} --overwrite --attr "Cache-Control=max-age=90000" mysilo/video-files/ mysilo/video-backup/

  15. Mirror a local folder recursively to Amazon S3 cloud storage and preserve all local file attributes.
      {{.Prompt}} {{.HelpName}} -a backup/ s3/archive

  16. Cross mirror between sites in a active-active deployment.
      Site-A: {{.Prompt}} {{.HelpName}} --active-active siteA siteB
      Site-B: {{.Prompt}} {{.HelpName}} --active-active siteB siteA
`,
}

var (
	mirrorTotalOps = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mc_mirror_total_s3ops",
		Help: "The total number of mirror operations",
	})
	mirrorTotalUploadedBytes = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mc_mirror_total_s3uploaded_bytes",
		Help: "The total number of bytes uploaded",
	})
	mirrorFailedOps = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mc_mirror_failed_s3ops",
		Help: "The total number of failed mirror operations",
	})
	mirrorRestarts = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mc_mirror_total_restarts",
		Help: "The number of mirror restarts",
	})
	mirrorReplicationDurations = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "mc_mirror_replication_duration",
			Help:    "Histogram of replication time in ms per object sizes",
			Buckets: prometheus.ExponentialBuckets(1, 20, 5),
		},
		[]string{"object_size"},
	)
)

const uaMirrorAppName = "mc-mirror"

type mirrorJob struct {
	// the global watcher object, which receives notifications of created
	// and deleted files
	watcher      *Watcher
	site         *mirrorSite // only the target of a whole-site active-active mirror
	bucketRegion string
	bucketStates map[string]mirrorBucketState // before workers start, then under parallel.barrierSync
	failedSetup  set.StringSet                // inventory only; a new creation can recover in the watch

	// Hold operation status information
	status Status

	parallel *ParallelManager

	// channel for status messages
	statusCh chan URLs

	TotalObjects int64
	TotalBytes   int64

	sourceURL              string
	targetURL              string
	sourceRoot, targetRoot ClientURL
	localSource            *os.Root // pinned for the lifetime of a filesystem watch
	watchReady             chan struct{}
	startup                mirrorInventory
	watchTails             sync.Map // destination object path -> completion of the last queued task
	watchNames             *mirrorNames
	retainedBuckets        map[string]Client // populated before object workers start
	previewedBuckets       set.StringSet     // purges already reported by the initial bucket pass

	opts mirrorOptions
}

// mirrorMessage container for file mirror messages
type mirrorMessage struct {
	Status         string                 `json:"status"`
	DryRun         bool                   `json:"dryRun,omitempty"`
	Action         string                 `json:"action,omitempty"`
	Source         string                 `json:"source"`
	Target         string                 `json:"target"`
	VersionID      string                 `json:"versionId,omitempty"`
	IsDeleteMarker bool                   `json:"isDeleteMarker,omitempty"`
	Size           int64                  `json:"size"`
	TotalCount     int64                  `json:"totalCount"`
	TotalSize      int64                  `json:"totalSize"`
	EventTime      string                 `json:"eventTime"`
	EventType      notification.EventType `json:"eventType"`
}

// String colorized mirror message
func (m mirrorMessage) String() string {
	var msg string
	if m.EventTime != "" {
		msg = console.Colorize("Time", fmt.Sprintf("[%s] ", m.EventTime))
	}
	if m.Action == "retention" || m.Action == "legal-hold" {
		if m.DryRun {
			msg += "DRYRUN: "
		}
		return msg + "Updating " + m.Action + " on " + console.Colorize("Mirror", fmt.Sprintf("`%s`", m.Target))
	}
	if m.Action == "remove" || m.EventType == notification.ObjectRemovedDelete || m.EventType == notification.BucketRemovedAll {
		if m.DryRun {
			msg += "DRYRUN: Removing "
		} else {
			msg += "Removed "
		}
		if m.EventType == notification.BucketRemovedAll {
			msg += "bucket "
		} else if m.IsDeleteMarker {
			msg += "delete marker "
		}
		msg += console.Colorize("Removed", fmt.Sprintf("`%s`", m.Target))
		if m.VersionID != "" {
			msg += fmt.Sprintf(" (versionId=%s)", m.VersionID)
		}
		return msg
	}
	if m.DryRun {
		msg += "DRYRUN: Copying "
	}
	switch m.EventType {
	case notification.ObjectRemovedDeleteMarkerCreated:
		return msg + "Removed (Delete Marker)" + console.Colorize("Removed", fmt.Sprintf("`%s`", m.Target))
	case notification.ILMDelMarkerExpirationDelete:
		return msg + "Removed (ILM)" + console.Colorize("Removed", fmt.Sprintf("`%s`", m.Target))
	}
	if m.EventTime != "" {
		msg += console.Colorize("Size", fmt.Sprintf("%6s ", humanize.IBytes(uint64(m.Size))))
	}
	return msg + console.Colorize("Mirror", fmt.Sprintf("`%s` -> `%s`", m.Source, m.Target))
}

// JSON jsonified mirror message
func (m mirrorMessage) JSON() string {
	m.Status = "success"
	mirrorMessageBytes, e := json.MarshalIndent(m, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")

	return string(mirrorMessageBytes)
}

func (mj *mirrorJob) doCreateBucket(ctx context.Context, sURLs URLs) URLs {
	if mj.opts.isFake {
		return sURLs.WithError(nil)
	}

	// Construct proper path with alias.
	aliasedURL := filepath.Join(sURLs.TargetAlias, sURLs.TargetContent.URL.Path)
	clnt, pErr := newClient(aliasedURL)
	if pErr != nil {
		return sURLs.WithError(pErr)
	}

	err := clnt.MakeBucket(ctx, "", mj.opts.isOverwrite, false)
	if err != nil {
		return sURLs.WithError(err)
	}

	return sURLs.WithError(nil)
}

// A successful service listing can contain only the buckets visible to
// this identity. Require an exact absence check before purging a bucket.
func (mj *mirrorJob) checkMissingSourceBucket(ctx context.Context, bucket string) *probe.Error {
	if ctx.Err() != nil {
		return probe.NewError(ctx.Err())
	}
	if mj.sourceRoot.Type == fileSystem {
		return probe.NewError(checkMissingBucketDir(mj.sourceRoot.Path, bucket))
	}
	gone, err := mj.removalSourceGone(ctx, bucket, "")
	if err != nil {
		return err
	}
	if !gone {
		return probe.NewError(fmt.Errorf("source bucket %q exists, keeping target", bucket))
	}
	return nil
}

// Bucket reconciliation runs before the progress counter and workers start.
// Count removals as operations, never as transferred bytes.
func (mj *mirrorJob) reportBucketRemoval(msg mirrorMessage) {
	mj.TotalObjects++
	if mj.opts.isSummary {
		return
	}
	msg.TotalCount = mj.TotalObjects
	if mj.opts.isFake {
		msg.DryRun, msg.Action = true, "remove"
	}
	printMsg(msg)
}

// An excluded version (including a delete marker) keeps its bucket. Leave
// its current keys to the object pass. A late listing error cannot authorize
// a partial purge.
func (mj *mirrorJob) removeMirrorBucket(ctx context.Context, bucket string) *probe.Error {
	if err := mj.checkMissingSourceBucket(ctx, bucket); err != nil {
		return err
	}
	target := path.Join(mj.targetURL, bucket)
	client, err := newClient(target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var versions mirrorQueue
	defer versions.close()
	// A purge needs explicit version IDs. Never fall back to a listing
	// of current keys when the server cannot return the history.
	opts := objectListOptions(true, true, time.Time{})
	opts.WithDeleteMarkers = true
	for content := range client.List(ctx, opts) {
		if content.Err != nil {
			return content.Err
		}
		if matchExcludeOptions(mj.opts.excludeOptions, strings.TrimPrefix(content.URL.Path, "/"), objectStorage) {
			mj.retainedBuckets[bucket] = client
			return nil
		}
		item := &ClientContent{URL: content.URL, VersionID: content.VersionID, IsDeleteMarker: content.IsDeleteMarker}
		if err := versions.add(URLs{TargetContent: item}); err != nil {
			return probe.NewError(err)
		}
	}
	if err := versions.flush(); err != nil {
		return probe.NewError(err)
	}
	// Listing every destination version can take a long time. Recheck
	// after planning, before handing the first version to the remover.
	if err := mj.checkMissingSourceBucket(ctx, bucket); err != nil {
		return err
	}
	bucketMsg := mirrorMessage{Target: target, EventType: notification.BucketRemovedAll}
	if mj.opts.isFake {
		if err := versions.replay(ctx, func(u URLs) {
			item := u.TargetContent
			mj.reportBucketRemoval(mirrorMessage{
				Target:         strings.TrimSuffix(mj.targetURL, "/") + item.URL.Path,
				EventType:      notification.ObjectRemovedDelete,
				VersionID:      item.VersionID,
				IsDeleteMarker: item.IsDeleteMarker,
			})
		}); err != nil {
			return probe.NewError(err)
		}
		mj.reportBucketRemoval(bucketMsg)
		if mj.previewedBuckets == nil {
			mj.previewedBuckets = set.NewStringSet()
		}
		mj.previewedBuckets.Add(bucket)
		return nil
	}
	items := make(chan *ClientContent)
	replayed := make(chan error, 1)
	go func() {
		defer close(items)
		replayed <- versions.replay(ctx, func(u URLs) {
			select {
			case items <- u.TargetContent:
			case <-ctx.Done():
			}
		})
	}()
	var removeErr *probe.Error
	for result := range client.Remove(ctx, false, false, false, false, items) {
		if result.Err != nil {
			if removeErr == nil {
				removeErr = result.Err
				cancel()
			}
			continue
		}
		receipt := rmResultMessage(mj.targetURL, result)
		mj.reportBucketRemoval(mirrorMessage{
			Target:         receipt.Key,
			EventType:      notification.ObjectRemovedDelete,
			VersionID:      receipt.VersionID,
			IsDeleteMarker: receipt.RemovedDeleteMarker,
		})
	}
	replayErr := <-replayed
	if removeErr != nil {
		return removeErr
	}
	if replayErr != nil {
		return probe.NewError(replayErr)
	}
	if mj.site != nil {
		err = mj.site.remove(ctx, bucket, false)
	} else {
		err = client.RemoveBucket(ctx, false)
	}
	if err == nil {
		mj.reportBucketRemoval(bucketMsg)
	}
	return err
}

func (mj *mirrorJob) doDeleteBucket(ctx context.Context, sURLs URLs, event EventInfo, bucket string) URLs {
	target := sURLs.TargetContent
	if target.URL.Type == fileSystem {
		parent, err := openMirrorRemoval(mj.opts.localRoot, mj.targetRoot.Path, bucket+"/", target, true)
		if err != nil || parent == nil {
			return sURLs.WithError(probe.NewError(err))
		}
		defer parent.Close()
		if !mj.opts.isFake {
			_, err = removeMirrorLocal(mj.opts.localRoot, parent, target)
			return sURLs.WithError(probe.NewError(err))
		}
		// A real directory removal silently leaves a nonempty backup in place.
		if err := checkEmptyRemovalDir(filepath.Base(target.URL.Path), parent.Open); err != nil {
			if isSysErrNotEmpty(err) || os.IsNotExist(err) {
				return sURLs.WithError(nil)
			}
			return sURLs.WithError(probe.NewError(err))
		}
	}
	if mj.opts.isFake {
		// Under a named S3 target the source bucket maps to a prefix,
		// which the S3 client cannot remove as a bucket.
		if target.URL.Type == objectStorage && mj.targetRoot.Path != "/" {
			return sURLs.WithError(nil)
		}
		mj.preview("remove", mirrorMessage{
			Target:     sURLs.TargetAlias + mirrorKey(target.URL, target.URL.Path),
			TotalCount: mj.status.GetCounts(),
			TotalSize:  mj.status.Get(),
			EventTime:  event.Time,
			EventType:  event.Type,
		})
		return sURLs.WithError(nil)
	}

	// Construct proper path with alias.
	aliasedURL := filepath.Join(sURLs.TargetAlias, sURLs.TargetContent.URL.Path)
	clnt, pErr := newClient(aliasedURL)
	if pErr != nil {
		return sURLs.WithError(pErr)
	}

	contentCh := make(chan *ClientContent, 1)
	contentCh <- &ClientContent{URL: clnt.GetURL()}
	close(contentCh)

	for result := range clnt.Remove(ctx, false, true, false, false, contentCh) {
		if result.Err != nil {
			return sURLs.WithError(result.Err)
		}
	}

	return sURLs.WithError(nil)
}

// A suspended DELETE can replace even a noncurrent null version. S3 has no
// delete precondition on that version's absence, so a prior HEAD or version
// listing cannot make the deletion safe.
func (mj *mirrorJob) checkRetainedRemoval(ctx context.Context, target *ClientURL) *probe.Error {
	if len(mj.retainedBuckets) == 0 {
		return nil
	}
	bucket, key := url2BucketAndObject(target)
	client := mj.retainedBuckets[bucket]
	if client == nil || key == "" {
		return nil
	}
	// Read at removal time: the bucket scan can precede the delete by an
	// entire object inventory, or longer for a running watch.
	config, err := client.GetVersion(ctx)
	if err != nil {
		return probe.NewError(fmt.Errorf("reading versioning for retained bucket %q: %w", bucket, err.ToGoError()))
	}
	if config.Status == "" && len(config.ExcludedPrefixes) == 0 && !config.ExcludeFolders {
		return nil // never versioned: ordinary removal
	}
	if !config.Enabled() && !config.Suspended() {
		return probe.NewError(fmt.Errorf("unknown bucket versioning status %q", config.Status))
	}
	// SILO targets the null version of a directory object even when the
	// bucket is enabled and ExcludeFolders is false.
	if strings.HasSuffix(key, "/") {
		return probe.NewError(errors.New("removing a directory object in this retained bucket could discard its null version"))
	}
	// Match SILO's versioning exclusions on the exact S3 key.
	if config.Suspended() ||
		slices.ContainsFunc(config.ExcludedPrefixes, func(p minio.ExcludedPrefix) bool {
			return wildcard.MatchSimple(p.Prefix+"*", key)
		}) {
		return probe.NewError(errors.New("versioning is suspended for this key in the retained bucket and removal could discard a null version"))
	}
	return nil // enabled: the delete adds a new versioned marker
}

func (mj *mirrorJob) preview(action string, msg mirrorMessage) {
	if !mj.opts.isSummary {
		msg.DryRun, msg.Action = true, action
		mj.status.PrintMsg(msg)
	}
}

// doRemove - removes files on target.
func (mj *mirrorJob) doRemove(ctx context.Context, sURLs URLs, event EventInfo, key string) URLs {
	target := sURLs.TargetContent
	if state := mj.bucketState(target.URL.Path); state.blocked {
		return sURLs.WithError(probe.NewError(errMirrorBucketLock))
	}
	targetWithAlias := sURLs.TargetAlias + target.URL.Path
	msg := mirrorMessage{
		Target:     targetWithAlias,
		TotalCount: sURLs.TotalCount,
		TotalSize:  sURLs.TotalSize,
		EventTime:  event.Time,
		EventType:  cmp.Or(event.Type, notification.ObjectRemovedDelete),
	}
	// A successful LIST can omit a live key below a stored parent. Check
	// target-only candidates even for a one-shot mirror and its preview.
	watching := event.Type != "" || mj.opts.isWatch || mj.opts.activeActive
	if mj.opts.isRemove && event.Type == "" && mj.sourceRoot.Type == objectStorage && (!watching || mj.opts.isFake) {
		gone, err := mj.removalSourceGone(ctx, key, "")
		if err != nil {
			return sURLs.WithError(err)
		}
		if !gone {
			return sURLs.WithError(probe.NewError(fmt.Errorf("source listing omitted %q, keeping target", key)))
		}
	}
	if mj.opts.isFake {
		if err := mj.checkRetainedRemoval(ctx, &target.URL); err != nil {
			return sURLs.WithError(err)
		}
		msg.Target = mirrorKey(target.URL, targetWithAlias)
		mj.preview("remove", msg)
		return sURLs.WithError(nil)
	}

	var parent *os.Root
	if target.URL.Type == fileSystem {
		var err error
		parent, err = openMirrorRemoval(mj.opts.localRoot, mj.targetRoot.Path, key, target, event.Type != "")
		if err != nil {
			return sURLs.WithError(probe.NewError(err))
		}
		if parent != nil {
			defer parent.Close()
		}
	}
	if watching {
		if gone, err := mj.removalSourceGone(ctx, key, event.Path); !gone {
			return sURLs.WithError(err)
		}
	}
	if target.URL.Type == fileSystem {
		if parent == nil {
			return sURLs.WithError(nil)
		}
		removed, err := removeMirrorLocal(mj.opts.localRoot, parent, target)
		if removed && !mj.opts.isSummary {
			mj.status.PrintMsg(msg)
		}
		return sURLs.WithError(probe.NewError(err))
	}

	config, pErr := s3AliasConfig(targetWithAlias)
	if pErr != nil {
		return sURLs.WithError(pErr)
	}
	// The factory keys SDK clients by app info. Select the removal identity
	// before lookup so ordinary requests keep their own User-Agent.
	replay := mj.opts.activeActive && mj.sourceRoot.Type == objectStorage
	sourceAlias := sURLs.SourceAlias
	if replay && sourceAlias == "" {
		// Initial --remove inventory has no source entry for target-only keys.
		sourceAlias, _, _ = mustExpandAlias(mj.sourceURL)
	}
	config.AppName = uaMirrorAppName
	if sourceAlias != "" {
		config.AppName += ":" + sourceAlias
	}
	clnt, pErr := S3New(config)
	if pErr != nil {
		return sURLs.WithError(pErr.Trace(config.Alias, config.HostURL))
	}
	if err := mj.checkRetainedRemoval(ctx, &sURLs.TargetContent.URL); err != nil {
		return sURLs.WithError(err)
	}
	if replay {
		dst, ok := clnt.(*S3Client)
		if !ok {
			return sURLs.WithError(errInvalidArgument())
		}
		removed, err := dst.removeMirrorReplay(ctx, config.AppName)
		if removed && !mj.opts.isSummary {
			mj.status.PrintMsg(msg)
		}
		return sURLs.WithError(probe.NewError(err))
	}
	contentCh := make(chan *ClientContent, 1)
	contentCh <- &ClientContent{URL: *newClientURL(sURLs.TargetContent.URL.Path)}
	close(contentCh)
	isRemoveBucket := false
	resultCh := clnt.Remove(ctx, false, isRemoveBucket, false, false, contentCh)
	for result := range resultCh {
		if result.Err != nil {
			return sURLs.WithError(result.Err)
		}
		if !mj.opts.isSummary {
			mj.status.PrintMsg(msg)
		}
	}

	return sURLs.WithError(nil)
}

// checkCreateTarget checks the current key, never its descendants. A watch
// can legitimately see an existing object. In a create-only inventory this
// means the target list was incomplete, so report a conflict.
func (mj *mirrorJob) checkCreateTarget(ctx context.Context, u URLs, sse encrypt.ServerSide, watch bool) *probe.Error {
	target := u.TargetContent.URL
	cl, err := newClientFromAlias(u.TargetAlias, target.String())
	if err != nil {
		return err
	}
	_, err = cl.Stat(ctx, StatOptions{sse: sse, headOnly: true})
	if err == nil {
		if watch {
			return probe.NewError(ObjectAlreadyExists{})
		}
		return probe.NewError(fmt.Errorf("target listing omitted %q, refusing to overwrite", target.Path))
	}
	if target.Type == fileSystem || errors.As(err.ToGoError(), &ObjectMissing{}) {
		return nil
	}
	if errors.As(err.ToGoError(), &BucketDoesNotExist{}) {
		// A site preview only plans the destination bucket. For a named
		// bucket or a real transfer, don't silently skip the missing bucket.
		if mj.opts.isFake && mj.targetRoot.Path == "/" {
			return nil
		}
		return probe.NewError(fmt.Errorf("checking mirror target %q: %w", target.Path, err.ToGoError()))
	}
	return err
}

func (mj *mirrorJob) doMirrorWatch(ctx context.Context, tgtSSE encrypt.ServerSide, sURLs URLs, event EventInfo) URLs {
	if mj.bucketState(sURLs.TargetContent.URL.Path).blocked {
		return sURLs.WithError(probe.NewError(errMirrorBucketLock))
	}
	// Lock changes are version-specific control operations, never data copies.
	if isLockNotification(event.Type) {
		return mj.mirrorLockEvent(ctx, sURLs, event)
	}
	if !mj.opts.isOverwrite && !mj.opts.activeActive {
		if sURLs.TargetContent.URL.Type == objectStorage && sURLs.SourceAlias == sURLs.TargetAlias {
			ctx = probeCopyCondition(ctx)
		}
		if err := mj.checkCreateTarget(ctx, sURLs, tgtSSE, true); err != nil {
			return sURLs.WithError(err)
		}
	}
	mj.status.Add(sURLs.SourceContent.Size)
	mj.status.SetTotal(mj.status.Get()).Update()
	mj.status.AddCounts(1)
	sURLs.TotalSize = mj.status.Get()
	sURLs.TotalCount = mj.status.GetCounts()
	return mj.doMirror(ctx, sURLs, event, sURLs.TargetContent.URL.Path, mj.opts.localRoot)
}

func convertSizeToTag(size int64) string {
	switch {
	case size < 1024:
		return "LESS_THAN_1_KiB"
	case size < 1024*1024:
		return "LESS_THAN_1_MiB"
	case size < 10*1024*1024:
		return "LESS_THAN_10_MiB"
	case size < 100*1024*1024:
		return "LESS_THAN_100_MiB"
	case size < 1024*1024*1024:
		return "LESS_THAN_1_GiB"
	default:
		return "GREATER_THAN_1_GiB"
	}
}

// doMirror - Mirror an object to multiple destination. URLs status contains a copy of sURLs and error if any.
func (mj *mirrorJob) doMirror(ctx context.Context, sURLs URLs, event EventInfo, displayTarget string, anchor *os.Root) URLs {
	if sURLs.Error != nil { // Erroneous sURLs passed.
		return sURLs.WithError(sURLs.Error.Trace())
	}

	sourceAlias := sURLs.SourceAlias
	sourceURL := sURLs.SourceContent.URL
	targetAlias := sURLs.TargetAlias
	targetURL := sURLs.TargetContent.URL
	state := mj.bucketState(targetURL.Path)
	if state.blocked {
		return sURLs.WithError(probe.NewError(errMirrorBucketLock))
	}
	length := sURLs.SourceContent.Size
	createOnly := targetURL.Type == objectStorage && (!mj.opts.isOverwrite && !mj.opts.activeActive || sURLs.MirrorCreateOnly)
	// Keep the exact check for older servers that ignore COPY conditions
	// and for previews that never issue a write. Watch already checked it.
	if createOnly && event.Type == "" && (sourceAlias == targetAlias || mj.opts.isFake) {
		ctx = probeCopyCondition(ctx)
		sse := getSSE(targetAlias+targetURL.Path, mj.opts.encKeyDB[targetAlias])
		if err := mj.checkCreateTarget(ctx, sURLs, sse, false); err != nil {
			return sURLs.WithError(err)
		}
	}
	msg := mirrorMessage{
		Source:     sourceAlias + mirrorKey(sourceURL, sourceURL.Path),
		Target:     targetAlias + mirrorKey(targetURL, displayTarget),
		Size:       length,
		TotalCount: sURLs.TotalCount,
		TotalSize:  sURLs.TotalSize,
		EventTime:  event.Time,
		EventType:  event.Type,
	}
	if mj.opts.isFake {
		mj.preview("copy", msg)
		return sURLs.WithError(nil)
	}

	var local *mirrorPublication
	if targetURL.Type == fileSystem {
		if strings.HasSuffix(filepath.ToSlash(targetURL.Path), "/") && length != 0 {
			return sURLs.WithError(probe.NewError(fmt.Errorf("directory object %s has size %d", sourceURL.Path, length)))
		}
		var err error
		local, err = prepareMirrorPublication(anchor, sURLs.TargetContent, event.Type != "", mj.opts.activeActive || mj.opts.isOverwrite)
		if err != nil {
			return sURLs.WithError(probe.NewError(err))
		}
		defer local.parent.Close()
	}

	mj.status.SetCaption(sourceURL.String() + ":")

	// Initialize target metadata.
	sURLs.TargetContent.Metadata = make(map[string]string)

	if mj.opts.storageClass != "" {
		sURLs.TargetContent.StorageClass = mj.opts.storageClass
	}

	if mj.opts.activeActive {
		srcModTime := sURLs.SourceContent.mirrorOrigin()
		// If the source object already has source modtime attribute set, then
		// use it in target. Otherwise use the S3 modtime instead.
		if srcModTime != "" {
			sURLs.TargetContent.Metadata[activeActiveSourceModTimeKey] = srcModTime
		} else {
			sURLs.TargetContent.Metadata[activeActiveSourceModTimeKey] = sURLs.SourceContent.Time.Format(time.RFC3339Nano)
		}
	}

	// Initialize additional target user metadata.
	sURLs.TargetContent.UserMetadata = mj.opts.userMetadata

	sURLs.MD5 = mj.opts.md5 || state.md5
	sURLs.checksum = mj.opts.checksum
	sURLs.DisableMultipart = mj.opts.disableMultipart

	var replay *mirrorWrite
	transfer := func() URLs {
		if state.lockedBucket != "" && event.Type != "" {
			md5, err := mj.liveBucketMD5(ctx, state.lockedBucket)
			if err != nil {
				return sURLs.WithError(err)
			}
			sURLs.MD5 = mj.opts.md5 || md5
		}
		// A retry must not acknowledge the source of a failed attempt.
		if mj.opts.activeActive && sourceURL.Type == objectStorage && targetURL.Type == objectStorage {
			replay = &mirrorWrite{}
			if event.Type == "" {
				replay.inventory = &mj.startup
			}
		}
		start := time.Now()
		result := uploadSourceToTargetURL(ctx, uploadSourceToTargetURLOpts{
			mirrorReplay: replay, mirrorLocal: local, urls: sURLs, progress: mj.status,
			encKeyDB: mj.opts.encKeyDB, preserve: mj.opts.isMetadata, ifNotExists: createOnly,
		})
		if result.Error == nil {
			if replay != nil && replay.receipt != nil {
				replay.receipt.copied.Store(true)
			}
			msg.Size = result.SourceContent.Size
			mirrorReplicationDurations.With(prometheus.Labels{"object_size": convertSizeToTag(msg.Size)}).Observe(float64(time.Since(start).Milliseconds()))
		} else if event.Type == "" && isErrIgnored(result.Error) {
			// A scheduled inventory transfer really failed. Only a watch
			// event may legitimately have disappeared before we read it.
			result.Error = probe.NewError(fmt.Errorf("mirror transfer failed: %w", result.Error.ToGoError()))
		}
		if quiet, ok := mj.status.(*QuietStatus); ok {
			quiet.recordCopy(msg, result.Error == nil, !mj.opts.isSummary)
		}
		return result
	}
	if !mj.opts.isRetriable {
		return transfer()
	}
	var ret URLs
	newRetryManager(ctx, time.Second, 3).retry(func(rm *retryManager) *probe.Error {
		if rm.retries > 0 {
			printMsg(retryMessage{
				SourceURL: sURLs.SourceContent.URL.String(),
				TargetURL: sURLs.TargetContent.URL.String(),
				Retries:   rm.retries,
			})
		}
		ret = transfer()
		// Pre-commit errors (including failed parts) can be retried. A
		// lost commit response must not create another protected version.
		if replay != nil && replay.commitSent.Load() {
			rm.cancelRetry()
		}
		return ret.Error
	})

	return ret
}

// Update progress status
func (mj *mirrorJob) monitorMirrorStatus(cancel context.CancelFunc) (errDuringMirror bool) {
	errDuringMirror = len(mj.opts.failedBuckets) > 0 || len(mj.failedSetup) > 0
	// now we want to start the progress bar
	mj.status.Start()
	defer func() {
		if status, ok := mj.status.(*QuietStatus); ok && (errDuringMirror || mj.opts.isFake) {
			// completedStat stops the accounter. Finish would print a second, empty summary.
			stat := status.completedStat()
			if errDuringMirror && !mj.opts.isSummary {
				return
			}
			if mj.opts.isFake {
				// The scan and watch schedulers count planned bytes in the progress counter.
				stat = accountStat{DryRun: true, Total: stat.Transferred, Duration: stat.Duration}
			}
			if errDuringMirror {
				stat.Status = "failure"
			}
			printMsg(stat)
			return
		}
		mj.status.Finish()
	}()

	var cancelInProgress bool

	defer func() {
		// make sure we always cancel the context
		if !cancelInProgress {
			cancel()
		}
	}()

	for sURLs := range mj.statusCh {
		if cancelInProgress {
			// Do not need to print any error after
			// canceling the context, just draining
			// the status channel here.
			continue
		}

		// Update prometheus fields
		mirrorTotalOps.Inc()

		if sURLs.Error != nil {
			var ignoreErr bool
			cause := sURLs.Error.ToGoError()
			_, permissionDenied := cause.(PathInsufficientPermission)
			permissionDenied = permissionDenied || errors.Is(cause, errMirrorReplayAccess) || errors.Is(cause, errMirrorWriteAccess)
			// Listing and watcher failures must retain cancellation/retry;
			// only per-object permission errors can continue the current scan.
			permissionDenied = permissionDenied && (sURLs.SourceContent != nil || sURLs.TargetContent != nil)

			switch {
			case sURLs.SourceContent != nil:
				if isErrIgnored(sURLs.Error) {
					ignoreErr = true
				} else {
					errorIf(sURLs.Error.Trace(sURLs.SourceContent.URL.String()),
						"Failed to copy `%s`.", sURLs.SourceContent.URL)
				}
			case sURLs.TargetContent != nil:
				// When sURLs.SourceContent is nil, we know that we have an error related to removing
				errorIf(sURLs.Error.Trace(sURLs.TargetContent.URL.String()),
					"Failed to remove `%s`.", sURLs.TargetContent.URL.String())
			default:
				if strings.Contains(sURLs.Error.ToGoError().Error(), "Overwrite not allowed") {
					ignoreErr = true
				}
				if sURLs.ErrorCond == differInUnknown {
					errorIf(sURLs.Error.Trace(), "Failed to perform mirroring")
				} else {
					errorIf(sURLs.Error.Trace(),
						"Failed to perform mirroring, with error condition (%s)", sURLs.ErrorCond)
				}
			}

			if !ignoreErr {
				mirrorFailedOps.Inc()
				errDuringMirror = true
				// Keep processing permission failures, including unreadable local
				// files, without restarting an entire watch scan on every failure.
				if errors.Is(cause, errMirrorStreamEnded) || (!mj.opts.skipErrors && !permissionDenied && sURLs.ErrorCond != differInLocalName) {
					cancel()
					cancelInProgress = true
				}
			}

			continue
		}

		if !mj.opts.isFake && sURLs.SourceContent != nil {
			mirrorTotalUploadedBytes.Add(float64(sURLs.SourceContent.Size))
		}
	}

	return
}

// removalBucket returns the source spelling to check for a local site entry.
// An empty result means the entry cannot represent a SILO bucket.
func (mj *mirrorJob) removalBucket(bucket string) (string, error) {
	listed := mj.opts.localBucketNames
	if listed.Contains(bucket) || s3utils.CheckValidBucketNameStrict(bucket) == nil {
		return bucket, nil
	}
	// useBucketNames already aligned aliases of listed buckets. If the
	// bucket was missing from LIST, a case-insensitive volume can still
	// map this entry to a valid name. Check without changing exclusions.
	lower := strings.ToLower(bucket)
	if listed.Contains(lower) || s3utils.CheckValidBucketNameStrict(lower) != nil {
		return "", nil
	}
	root := mj.targetRoot.Path
	candidate, err := os.Lstat(filepath.Join(root, lower))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	local, err := os.Lstat(filepath.Join(root, bucket))
	if err != nil {
		return "", err
	}
	if os.SameFile(local, candidate) {
		return lower, nil
	}
	return "", nil
}

// Both inventory replay and queued deletes may outlive their source observation.
// The source check and a deletion on another endpoint cannot be atomic.
func (mj *mirrorJob) removalSourceGone(ctx context.Context, key, eventPath string) (bool, *probe.Error) {
	if mj.sourceRoot.Type == fileSystem {
		gone, err := mirrorLocalSourceGone(mj.localSource, key)
		if os.IsPermission(err) {
			return false, probe.NewError(PathInsufficientPermission{Path: filepath.Join(mj.sourceRoot.Path, filepath.FromSlash(key))})
		}
		return gone, probe.NewError(err)
	}
	alias, _, _ := mustExpandAlias(mj.sourceURL)
	if eventPath != "" {
		return mj.sourceObjectGone(ctx, alias, *newClientURL(eventPath))
	}
	if mj.sourceRoot.Path == "/" && mj.targetRoot.Type == fileSystem && mj.opts.localBucketNames != nil {
		bucket, _, _ := strings.Cut(key, "/")
		name, err := mj.removalBucket(bucket)
		if err != nil || name == "" {
			return err == nil, probe.NewError(err)
		}
		if name != bucket {
			key = name + key[len(bucket):]
		}
	}
	source := mj.sourceRoot
	source.Path = strings.TrimSuffix(source.Path, "/") + "/" + key
	gone, err := mj.sourceObjectGone(ctx, alias, source)
	// In an alias-root inventory a target-only bucket can be retained by
	// exclusions. Its objects have no source bucket to HEAD.
	if mj.sourceRoot.Path == "/" && err != nil && errors.As(err.ToGoError(), &BucketDoesNotExist{}) {
		return true, nil
	}
	return gone, err
}

// A notification or an older list page can describe a key that is visible
// again. HEAD the exact key and return nil if it has no visible version.
func (mj *mirrorJob) currentSourceObject(ctx context.Context, alias string, url ClientURL) (*ClientContent, *probe.Error) {
	client, err := newClientFromAlias(alias, url.String())
	if err != nil {
		return nil, err
	}
	source, ok := client.(*S3Client)
	if !ok {
		return nil, probe.NewError(fmt.Errorf("source alias %s is not S3", alias))
	}
	bucket, object := source.url2BucketAndObject()
	// At the alias root a top-level local directory represents a bucket.
	// An object HEAD with an empty key cannot establish its absence.
	if mj.sourceRoot.Path == "/" && bucket != "" && object == "" {
		exists, e := source.api.BucketExists(ctx, bucket)
		if e != nil || !exists {
			return nil, probe.NewError(e)
		}
		return &ClientContent{URL: url, Type: os.ModeDir}, nil
	}
	sse := getSSE(alias+url.Path, mj.opts.encKeyDB[alias])
	current, err := source.getObjectStat(ctx, bucket, object, minio.StatObjectOptions{ServerSideEncryption: sse})
	if err == nil {
		// minio-go preserves the HEAD storage class in metadata. S3 omits it for STANDARD.
		current.StorageClass = cmp.Or(current.Metadata["X-Amz-Storage-Class"], current.StorageClass, "STANDARD")
		return current, nil
	}
	if errors.As(err.ToGoError(), &ObjectMissing{}) || errors.As(err.ToGoError(), &ObjectIsDeleteMarker{}) {
		return nil, nil
	}
	return nil, err
}

func (mj *mirrorJob) sourceObjectGone(ctx context.Context, alias string, url ClientURL) (bool, *probe.Error) {
	current, err := mj.currentSourceObject(ctx, alias, url)
	return current == nil && err == nil, err
}

// queueWatchObject runs on the single watch reader. Register the previous
// operation before dispatch: acquiring a mutex inside a worker would still
// allow the later worker to win. The queue is unbuffered, so every predecessor
// already has a worker and the chain is bounded by the number of workers.
// Only an in-flight tail is retained for each exact path on this destination.
func (mj *mirrorJob) queueWatchObject(target ClientURL, lock bool, fn func() URLs, size int64) {
	if lock || target.Type == fileSystem {
		// Lock changes must follow the data they protect. Local spellings
		// may also alias one another, so preserve the existing full barrier.
		mj.parallel.queueTaskWithBarrier(fn, size)
		return
	}
	done := make(chan struct{})
	prev, queued := mj.watchTails.Swap(target.Path, done)
	mj.parallel.queueTask(func() URLs {
		defer close(done)
		defer mj.watchTails.CompareAndDelete(target.Path, done)
		if queued {
			<-prev.(chan struct{})
		}
		return fn()
	}, size)
}

func (mj *mirrorJob) watchMirrorEvents(ctx context.Context, events []EventInfo) {
	targetAlias, _, _ := mustExpandAlias(mj.targetURL)
	// Use the same root as the initial scan. A relative local argument
	// cannot be resolved against the absolute directory opened by mirror.
	targetRoot := &mj.targetRoot
	if mj.watchReady != nil {
		select {
		case <-mj.watchReady:
		case <-ctx.Done():
			return
		}
	}
	var watchNorm mirrorNormNames
	if mj.watchNames != nil {
		watchNorm = mj.watchNames.remap
	}
	for _, event := range events {
		lockEvent := isLockNotification(event.Type)
		if lockEvent && targetRoot.Type != objectStorage {
			// A policy notification cannot change a local name or its contents.
			continue
		}
		// It will change the expanded alias back to the alias
		// again, by replacing the sourceUrlFull with the sourceAlias.
		// This url will be used to mirror.
		sourceAlias, sourceURLFull, _ := mustExpandAlias(mj.sourceURL)

		// If the passed source URL points to fs, fetch the absolute src path
		// to correctly calculate targetPath
		if sourceAlias == "" {
			tmpSrcURL, e := filepath.Abs(sourceURLFull)
			if e == nil {
				sourceURLFull = tmpSrcURL
			}
		}
		eventPath := event.Path
		switch runtime.GOOS {
		case "darwin":
			if sourceAlias == "" {
				resolved, err := filepath.EvalSymlinks(sourceURLFull)
				if err != nil {
					mj.statusCh <- URLs{Error: probe.NewError(err)}
					continue
				}
				rel, err := filepath.Rel(resolved, eventPath)
				if err != nil || !filepath.IsLocal(rel) {
					// Some watchers return the configured spelling.
					rel, err = filepath.Rel(sourceURLFull, eventPath)
				}
				if err != nil || !filepath.IsLocal(rel) || rel == "." {
					continue
				}
				eventPath = filepath.Join(sourceURLFull, rel)
			}
		case "windows":
			// Shared folder as source URL and if event path is an absolute path.
			eventPath = getEventPathURLWin(mj.sourceURL, eventPath)
		}

		sourceURL := newClientURL(eventPath)

		// build target path, it is the relative of the eventPath with the sourceUrl
		// joined to the targetURL.
		base := appendURLKey(mirrorKey(*sourceURL, sourceURLFull), "")
		objectKey, ok := strings.CutPrefix(mirrorKey(*sourceURL, eventPath), base)
		if !ok || objectKey == "" {
			continue
		}
		// Match the local scan even for removal events after the file is gone.
		if sourceAlias == "" && strings.HasSuffix(objectKey, partSuffix) {
			continue
		}
		bucketEvent := event.Type == notification.BucketCreatedAll || event.Type == notification.BucketRemovedAll
		if mj.opts.excludesBucket(objectKey) {
			continue
		}
		bucket := strings.TrimSuffix(objectKey, "/")
		if bucketEvent && (mj.site != nil || mj.opts.preserveBuckets) && !validMirrorBucketKey(bucket) {
			select {
			case mj.statusCh <- URLs{Error: probe.NewError(BucketInvalid{bucket})}:
			case <-ctx.Done():
				return
			}
			continue
		}
		var bucketReplay bool
		if bucketEvent && mj.site != nil {
			switch event.mirrorReplay {
			case mirrorReplayActive:
				if !mj.opts.preserveBuckets {
					continue
				}
				bucketReplay = true
			case "local":
			default:
				select {
				case mj.statusCh <- URLs{Error: probe.NewError(errMirrorBucketOrigin)}:
				case <-ctx.Done():
					return
				}
				continue
			}
		}
		deleteEvent := event.Type == notification.ObjectRemovedDelete ||
			event.Type == notification.ObjectRemovedDeleteMarkerCreated ||
			event.Type == notification.ILMDelMarkerExpirationDelete
		created := strings.HasPrefix(string(event.Type), "s3:ObjectCreated:")
		excludedByName := !bucketEvent && matchExcludeOptions(mj.opts.excludeOptions, objectKey, sourceURL.Type)
		excluded := excludedByName
		if sc, ok := event.UserMetadata["x-amz-storage-class"]; ok {
			excluded = excluded || slices.Contains(mj.opts.excludeStorageClasses, sc)
		}
		if (created || deleteEvent) && mj.watchNames != nil && mj.watchNames.watchExcluded != nil {
			names := mj.watchNames.watchExcluded
			tracked := names.keys.Contains(objectKey)
			present := created
			var statErr *probe.Error
			hasMetadataExclusions := len(mj.opts.excludeStorageClasses) != 0 || mj.opts.olderThan != "" || mj.opts.newerThan != ""
			if sourceAlias != "" && (tracked || excludedByName || hasMetadataExclusions) {
				// A version removal can expose an older object, even for an untracked name.
				var current *ClientContent
				current, statErr = mj.currentSourceObject(ctx, sourceAlias, *sourceURL)
				present = current != nil
				if present {
					excluded = excludedByName || slices.Contains(mj.opts.excludeStorageClasses, current.StorageClass) ||
						isOlder(current.Time, mj.opts.olderThan) || isNewer(current.Time, mj.opts.newerThan)
				}
			}
			if sourceAlias == "" && created && hasMetadataExclusions {
				info, err := os.Stat(eventPath)
				if err != nil {
					statErr = probe.NewError(err)
				} else {
					excluded = excluded || isOlder(info.ModTime(), mj.opts.olderThan) || isNewer(info.ModTime(), mj.opts.newerThan)
				}
			}

			// With --skip-errors, even a newly seen spelling must guard its aliases until HEAD succeeds.
			if protect := statErr != nil || (present && excluded); protect != tracked {
				mj.parallel.barrierSync.Lock()
				names.update(objectKey, protect)
				mj.parallel.barrierSync.Unlock()
			}
			if statErr != nil {
				mj.statusCh <- URLs{Error: statErr}
				continue
			}
			// Retiring an exclusion leaves its backup in place for the next selected event.
			if (created && !present) || (deleteEvent && (present || tracked)) {
				continue
			}
		}
		if excluded {
			continue
		}

		targetKey := objectKey
		if targetRoot.Type == objectStorage && mj.sourceRoot.Type == fileSystem && mj.watchNames != nil {
			remote := watchNorm.mappedKey(mj.sourceRoot.Path, objectKey, false)
			if err := mj.watchNames.conflict(remote); err != nil {
				mj.statusCh <- URLs{Error: probe.NewError(err), ErrorCond: differInLocalName}
				continue
			}
			if matchExcludeOptions(mj.opts.excludeOptions, remote, objectStorage) {
				continue
			}
			targetKey = remote
		}

		targetURL := newClientURL(appendURLKey(mirrorKey(*targetRoot, targetRoot.String()), targetKey))
		// Permissions and directory contents can change between watch events.
		var scan *mirrorScan
		hidden, lookupErr := scan.hides(*newClientURL(sourceURLFull), objectKey)
		if lookupErr == nil && !hidden {
			hidden, lookupErr = scan.hidesTarget(*targetRoot, objectKey, nil)
		}
		if lookupErr != nil {
			mj.statusCh <- URLs{Error: probe.NewError(lookupErr)}
			continue
		}
		if hidden {
			continue
		}
		if targetRoot.Type == fileSystem && len(watchNorm) > 0 &&
			matchExcludeOptions(mj.opts.excludeOptions, watchNorm.mappedKey(targetRoot.Path, objectKey, true), fileSystem) {
			continue
		}
		guard := func() *probe.Error {
			if targetRoot.Type != fileSystem {
				return nil
			}
			key := mirrorRelative(*targetRoot, *targetURL)
			if err := mj.watchNames.conflict(key); err != nil {
				return probe.NewError(err)
			}
			if mj.watchNames != nil {
				protected, err := mj.watchNames.watchExcluded.protects(targetRoot.Path, key)
				if err != nil {
					return probe.NewError(err)
				}
				if protected {
					if deleteEvent || event.Type == notification.BucketRemovedAll {
						return probe.NewError(fmt.Errorf("%s is protected by an excluded source name", targetURL.Path))
					}
					if err := checkExcludedMirrorCopy(targetRoot.Path, strings.TrimSuffix(key, "/")); err != nil {
						return probe.NewError(err)
					}
				}
			}
			return probe.NewError(checkMirrorEventName(targetRoot.Path, key, mj.opts.localBucketNames, watchNorm))
		}
		tgtSSE := getSSE(targetAlias+targetURL.Path, mj.opts.encKeyDB[targetAlias])

		if created {
			sourceModTime, _ := time.Parse(time.RFC3339Nano, event.Time)
			mirrorURL := URLs{
				SourceAlias: sourceAlias,
				SourceContent: &ClientContent{
					URL:      *sourceURL,
					Size:     event.Size,
					Time:     sourceModTime,
					Metadata: event.UserMetadata,
				},
				TargetAlias:      targetAlias,
				TargetContent:    &ClientContent{URL: *targetURL},
				MD5:              mj.opts.md5,
				checksum:         mj.opts.checksum,
				DisableMultipart: mj.opts.disableMultipart,
				encKeyDB:         mj.opts.encKeyDB,
			}
			// Lock mutations are separate operations on a specific version.
			if mj.opts.activeActive && !lockEvent && targetRoot.Type == objectStorage {
				skip, err := event.skipMirrorWrite(mirrorURL.SourceContent)
				if err != nil {
					mj.statusCh <- URLs{Error: probe.NewError(err)}
					continue
				}
				if skip {
					continue
				}
			}
			if mj.opts.activeActive && !lockEvent {
				if !event.objectTime.IsZero() {
					mirrorURL.SourceContent.Time = event.objectTime
				}
				mirrorURL.SourceContent.applyMetadataMtime()
			}
			size := mirrorURL.SourceContent.Size
			if lockEvent {
				size = 0
			}
			mj.queueWatchObject(*targetURL, lockEvent, func() URLs {
				if err := guard(); err != nil {
					mirrorURL.ErrorCond = differInLocalName
					return mirrorURL.WithError(err)
				}
				return mj.doMirrorWatch(ctx, tgtSSE, mirrorURL, event)
			}, size)
		} else if deleteEvent {
			skip, err := event.skipMirrorDelete(targetAlias, mj.opts.activeActive)
			if err != nil {
				mj.statusCh <- URLs{Error: probe.NewError(err)}
				continue
			}
			if skip {
				continue
			}
			mirrorURL := URLs{
				SourceAlias:      sourceAlias,
				SourceContent:    nil,
				TargetAlias:      targetAlias,
				TargetContent:    &ClientContent{URL: *targetURL},
				MD5:              mj.opts.md5,
				checksum:         mj.opts.checksum,
				DisableMultipart: mj.opts.disableMultipart,
				encKeyDB:         mj.opts.encKeyDB,
			}
			mirrorURL.TotalCount = mj.status.GetCounts()
			mirrorURL.TotalSize = mj.status.Get()
			if mirrorURL.TargetContent != nil && (mj.opts.isRemove || mj.opts.activeActive || mj.opts.isWatch) {
				mj.queueWatchObject(*targetURL, false, func() URLs {
					if err := guard(); err != nil {
						mirrorURL.ErrorCond = differInLocalName
						return mirrorURL.WithError(err)
					}
					return mj.doRemove(ctx, mirrorURL, event, objectKey)
				}, 0)
			}
		} else if event.Type == notification.BucketCreatedAll {
			mirrorURL := URLs{
				SourceAlias:   sourceAlias,
				SourceContent: &ClientContent{URL: *sourceURL},
				TargetAlias:   targetAlias,
				TargetContent: &ClientContent{URL: *targetURL},
			}
			mj.parallel.queueTaskWithBarrier(func() URLs {
				if err := guard(); err != nil {
					mirrorURL.ErrorCond = differInLocalName
					return mirrorURL.WithError(err)
				}
				if bucketReplay {
					return mirrorURL.WithError(mj.refreshBucket(ctx, bucket))
				}
				if mj.site != nil || mj.opts.preserveBuckets {
					return mirrorURL.WithError(mj.prepareBucket(ctx, bucket, false, true))
				}
				return mj.doCreateBucket(ctx, mirrorURL)
			}, 0)
		} else if event.Type == notification.BucketRemovedAll && (mj.opts.isRemove || mj.opts.preserveBuckets) {
			mirrorURL := URLs{
				TargetAlias:   targetAlias,
				TargetContent: &ClientContent{URL: *targetURL},
			}
			mj.parallel.queueTaskWithBarrier(func() URLs {
				if err := guard(); err != nil {
					mirrorURL.ErrorCond = differInLocalName
					return mirrorURL.WithError(err)
				}
				if mj.sourceRoot.Type != objectStorage || mj.sourceRoot.Path != "/" {
					return mirrorURL
				}
				if !validMirrorBucketKey(bucket) {
					return mirrorURL.WithError(probe.NewError(BucketInvalid{bucket}))
				}
				remove := mj.opts.isRemove && !bucketReplay
				state, tracked := mj.bucketStates[bucket]
				if !remove && !tracked {
					return mirrorURL
				}
				// A delayed removal must not clear the protection of a new
				// incarnation. Never send an echoed deletion back to its origin.
				if gone, err := mj.removalSourceGone(ctx, bucket, event.Path); !gone {
					return mirrorURL.WithError(err)
				}
				delete(mj.bucketStates, bucket)
				if !remove || state.blocked {
					return mirrorURL
				}
				if mj.site != nil {
					return mirrorURL.WithError(mj.site.remove(ctx, bucket, true))
				}
				return mj.doDeleteBucket(ctx, mirrorURL, event, bucket)
			}, 0)
		}

	}
}

// Only retain pending notifications, never the entire bucket. Once the
// bounded queue fills the normal watch channel provides backpressure.
// Keep servicing watcher errors even while the baseline is in progress.
func (mj *mirrorJob) watchMirror(ctx context.Context) {
	defer mj.watcher.Stop()
	var ready <-chan struct{}
	if mj.opts.activeActive && mj.sourceRoot.Type == objectStorage && mj.targetRoot.Type == objectStorage {
		ready = mj.watchReady
	}
	var pending []EventInfo
	eventsCh := mj.watcher.Events()
	for {
		select {
		case <-ready:
			ready = nil
			eventsCh = mj.watcher.Events()
			pending = mj.startup.remaining(pending)
			if len(pending) != 0 {
				mj.watchMirrorEvents(ctx, pending)
				pending = nil
			}
		case events, ok := <-eventsCh:
			if !ok {
				return
			}
			if ready != nil {
				for _, ev := range events {
					mj.startup.track(ev)
				}
				pending = append(pending, events...)
				if len(pending) >= 1024 {
					eventsCh = nil
				}
				continue
			}
			mj.watchMirrorEvents(ctx, events)
		case err, ok := <-mj.watcher.Errors():
			if !ok {
				return
			}
			switch err.ToGoError().(type) {
			case APINotImplemented:
				errorIf(err.Trace(),
					"Unable to Watch on source, perhaps source doesn't support Watching for events")
				return
			}
			if err != nil {
				mj.parallel.queueTask(func() URLs {
					return URLs{Error: err}
				}, 0)
			}
		case <-ctx.Done():
			return
		}
	}
}

// Restarting a stream also interrupts events from healthy peers. A new
// inventory can reconcile missing deletes and changed values only for
// a one-way mirror explicitly allowed to remove and overwrite objects.
func (mj *mirrorJob) rescanOnPeerLoss() bool {
	return mj.opts.isWatch && mj.opts.isRemove && mj.opts.isOverwrite &&
		!mj.opts.activeActive && !mj.opts.isFake &&
		mj.sourceRoot.Type == objectStorage && mj.targetRoot.Type == objectStorage
}

func (mj *mirrorJob) watchURL(ctx context.Context, sourceClient Client) *probe.Error {
	if mj.rescanOnPeerLoss() {
		ctx = context.WithValue(ctx, mirrorRescanKey{}, true)
	}
	return mj.watcher.Join(ctx, sourceClient, true)
}

// mirrorPass holds the work shared by the initial scan and its copy workers.
type mirrorPass struct {
	reported         set.StringSet
	job              *mirrorJob
	opts             mirrorOptions
	deferDeletes     bool
	pending          sync.WaitGroup
	failedCopies     mirrorScan
	remoteCopyFailed atomic.Bool
	replacements     map[string]*mirrorDirReplacement
	previewDir       *mirrorPreviewDir
}

// The removal queue visits children before their parent. Keep only the
// active path, even when a plan spills to disk. The scheduler owns the
// links. Parallel file previews increment their immediate parent's count.
type mirrorPreviewDir struct {
	prefix  string
	parent  *mirrorPreviewDir
	removed atomic.Int64
}

func (p *mirrorPass) previewRemovalDirs(key string) (dir, parent *mirrorPreviewDir) {
	for p.previewDir != nil {
		if key == p.previewDir.prefix {
			dir = p.previewDir
		} else if strings.HasPrefix(key, p.previewDir.prefix) {
			break
		}
		p.previewDir = p.previewDir.parent
	}
	if name := mirrorParent(strings.TrimSuffix(key, "/")); name != "" {
		if p.previewDir == nil || p.previewDir.prefix != name+"/" {
			p.previewDir = &mirrorPreviewDir{prefix: name + "/", parent: p.previewDir}
		}
		parent = p.previewDir
	}
	return dir, parent
}

// Release each staged tree after its last planned copy. A stage pins its
// parent, directory and ownership lock, even with only one transfer worker.
func (p *mirrorPass) replayCopies(ctx context.Context, copies *mirrorQueue) error {
	schedule := func(u URLs) { p.schedule(ctx, u) }
	if len(p.replacements) == 0 {
		return copies.replay(ctx, schedule)
	}
	rootOf := func(u URLs) string {
		key := mirrorRelative(p.job.targetRoot, u.TargetContent.URL)
		return p.opts.names.replacementRoot(key)
	}
	if err := copies.replay(ctx, func(u URLs) {
		if r := p.replacements[rootOf(u)]; r != nil {
			r.remaining++
		}
	}); err != nil {
		return err
	}
	return copies.replay(ctx, func(u URLs) {
		schedule(u)
		root := rootOf(u)
		r := p.replacements[root]
		if r == nil {
			return
		}
		r.remaining--
		if r.remaining == 0 {
			p.pending.Wait()
			if err := r.finish(ctx.Err() == nil); err != nil {
				p.job.statusCh <- URLs{Error: probe.NewError(err)}
			}
			delete(p.replacements, root)
		}
	})
}

func (p *mirrorPass) schedule(ctx context.Context, u URLs) {
	mj, opts := p.job, p.opts
	key := mirrorRelative(mj.targetRoot, u.TargetContent.URL)
	if ctx.Err() != nil {
		return
	}
	err := opts.names.conflict(key)
	if err == nil {
		err = opts.sourceNames.conflict(key)
	}
	if err == nil && u.SourceContent != nil {
		err = opts.names.checkCopy(mj.targetRoot.Path, key)
	}
	if err != nil {
		if !p.reported.Contains(err.Error()) {
			p.reported.Add(err.Error())
			mj.statusCh <- URLs{Error: probe.NewError(err), ErrorCond: differInLocalName}
		}
		return
	}
	if u.SourceContent != nil {
		if p.deferDeletes && mj.targetRoot.Type == fileSystem {
			hidden, err := opts.scan.hidesTarget(mj.targetRoot, key, nil)
			if err != nil {
				mj.statusCh <- u.WithError(probe.NewError(err))
			}
			if hidden || err != nil {
				return
			}
		}
		mj.status.Add(u.SourceContent.Size)
	}
	mj.status.SetTotal(mj.status.Get()).Update()
	mj.status.AddCounts(1)
	u.TotalSize, u.TotalCount = mj.status.Get(), mj.status.GetCounts()
	if u.SourceContent != nil {
		var replacement *mirrorDirReplacement
		actual := u
		anchor := opts.localRoot
		if len(p.replacements) != 0 {
			parent := opts.names.replacementRoot(key)
			replacement = p.replacements[parent]
			if replacement != nil {
				dest := *u.TargetContent
				where, err := replacement.destination(strings.TrimPrefix(key, parent))
				if err != nil {
					replacement.failed.Store(true)
					mj.statusCh <- u.WithError(probe.NewError(err))
					return
				}
				dest.URL.Path = where
				actual.TargetContent = &dest
				anchor = replacement.stage.dir
			}
		}
		p.pending.Add(1)
		mj.parallel.queueTask(func() URLs {
			defer p.pending.Done()
			result := mj.doMirror(ctx, actual, EventInfo{}, u.TargetContent.URL.Path, anchor)
			result.TargetContent = u.TargetContent
			if replacement != nil && result.Error != nil {
				replacement.failed.Store(true)
			}
			if p.deferDeletes && result.Error != nil && opts.scan == nil {
				p.remoteCopyFailed.Store(true)
			} else if p.deferDeletes && result.Error != nil {
				scope := p.localPath(mirrorCopyScope(key))
				info, _ := os.Lstat(scope)
				p.failedCopies.record(scope, info)
			}
			return result
		}, u.SourceContent.Size)
	} else if opts.isRemove {
		previewLocal := opts.isFake && u.TargetContent.URL.Type == fileSystem
		var dir, parent *mirrorPreviewDir
		if previewLocal {
			dir, parent = p.previewRemovalDirs(key)
		}
		remove := func() URLs {
			if ctx.Err() != nil {
				return u.WithError(probe.NewError(ctx.Err()))
			}
			if p.deferDeletes && opts.scan != nil {
				if opts.names.keepsTarget(key) {
					return u
				}
				if failed, err := p.copyFailed(key); failed || err != nil {
					return u.WithError(probe.NewError(err))
				}
				if hidden, err := opts.scan.hides(mj.sourceRoot, key); hidden || err != nil {
					return u.WithError(probe.NewError(err))
				}
				if hidden, err := opts.scan.hidesTarget(mj.targetRoot, key, u.TargetContent); hidden || err != nil {
					return u.WithError(probe.NewError(err))
				}
			}
			if previewLocal && u.TargetContent.Type.IsDir() {
				// The directory barrier has drained all of its children. A
				// skipped or failed child also keeps every enclosing directory.
				var removed int64
				if dir != nil {
					removed = dir.removed.Load()
				}
				if removed != u.TargetContent.LocalEntries {
					return u
				}
			}
			result := mj.doRemove(ctx, u, EventInfo{}, key)
			if parent != nil && result.Error == nil {
				parent.removed.Add(1)
			}
			return result
		}
		if p.deferDeletes && u.TargetContent.URL.Type == fileSystem && u.TargetContent.Type.IsDir() {
			mj.parallel.queueTaskWithBarrier(remove, 0)
		} else {
			mj.parallel.queueTask(remove, 0)
		}
	}
}

// Fetch urls that need to be mirrored
func (mj *mirrorJob) startMirror(ctx context.Context) bool {
	opts := mj.opts
	if len(mj.failedSetup) > 0 {
		opts.failedBuckets = opts.failedBuckets.Union(mj.failedSetup)
	}
	// The preview left these buckets intact. Skip their current keys in
	// this inventory only, without marking the job failed or filtering watches.
	if len(mj.previewedBuckets) > 0 {
		opts.failedBuckets = opts.failedBuckets.Union(mj.previewedBuckets)
	}

	if mj.sourceRoot.Type == fileSystem || mj.targetRoot.Type == fileSystem {
		opts.scan = &mirrorScan{}
	}
	deferDeletes := opts.isRemove || mj.watchReady != nil
	for {
		if deferDeletes && mj.targetRoot.Type == fileSystem {
			opts.names = &mirrorNames{
				root: filepath.Clean(mj.targetRoot.Path), dryRun: opts.isFake,
				blocked: make(map[string]error), fileDirs: set.NewStringSet(), keepTargets: set.NewStringSet(),
				discoverNorm: opts.normNames == nil, aligned: opts.normNames,
			}
		} else if deferDeletes && mj.sourceRoot.Type == fileSystem {
			opts.sourceNames = &mirrorNames{root: filepath.Clean(mj.sourceRoot.Path), discoverNorm: opts.normNames == nil, aligned: opts.normNames, blocked: make(map[string]error)}
		}

		if mj.watchReady != nil && (len(opts.excludeOptions) != 0 || len(opts.excludeStorageClasses) != 0 || opts.olderThan != "" || opts.newerThan != "") {
			opts.watchExcluded = &mirrorExcludedNames{remote: mj.targetRoot.Type == objectStorage}
		}

		relist, complete := mj.runMirrorPass(ctx, opts, deferDeletes)
		if !relist {
			if complete && mj.watchReady != nil {
				// A subscription starts before listing. Release its notifications
				// only after all initial mutations and spelling checks have finished.
				mj.parallel.barrierSync.Lock()
				names := opts.names
				if opts.sourceNames != nil {
					names = opts.sourceNames
				}
				if names != nil {
					mj.watchNames = &mirrorNames{blocked: names.blocked, watchExcluded: opts.watchExcluded, remap: opts.normNames}
				} else if opts.watchExcluded != nil {
					mj.watchNames = &mirrorNames{watchExcluded: opts.watchExcluded}
				}
				close(mj.watchReady)
				mj.parallel.barrierSync.Unlock()
			}
			return complete
		}
		if opts.sourceNames != nil {
			opts.normNames = opts.sourceNames.remap
		} else {
			opts.normNames = opts.names.remap
		}
	}
}

func (mj *mirrorJob) runMirrorPass(ctx context.Context, opts mirrorOptions, deferDeletes bool) (relist, complete bool) {
	var copies, deletes mirrorQueue
	defer func() {
		if err := errors.Join(copies.close(), deletes.close()); err != nil {
			mj.statusCh <- URLs{Error: probe.NewError(err)}
		}
	}()
	var dirs []URLs // pending local directories, outermost first
	var planErr error
	incomplete := false
	flushDirs := func(next string) {
		for len(dirs) > 0 {
			last := dirs[len(dirs)-1]
			if strings.HasPrefix(next, last.TargetContent.URL.Path) {
				break
			}
			if planErr == nil {
				planErr = deletes.add(last)
			}
			dirs = dirs[:len(dirs)-1]
		}
	}

	// A source directory may replace a regular file only when both its
	// removal and its replacement were selected by the completed comparison.
	replacements := make(map[string]*mirrorDirReplacement)
	p := mirrorPass{job: mj, opts: opts, reported: set.NewStringSet(), deferDeletes: deferDeletes, replacements: replacements}
	schedule := func(u URLs) { p.schedule(ctx, u) }

	for u := range prepareMirrorURLs(ctx, mj.sourceURL, mj.targetURL, opts) {
		if ctx.Err() != nil || planErr != nil {
			continue
		} // drain the merge on cancellation
		switch {
		case u.Error != nil:
			incomplete = incomplete || u.ErrorCond == differInUnknown
			mj.statusCh <- u
		case deferDeletes && u.SourceContent == nil:
			flushDirs(u.TargetContent.URL.Path)
			if u.TargetContent.URL.Type == fileSystem && u.TargetContent.Type.IsDir() {
				dirs = append(dirs, u)
			} else if planErr == nil {
				planErr = deletes.add(u)
			}
		case deferDeletes:
			planErr = copies.add(u)
		default:
			schedule(u)
		}
	}
	flushDirs("")
	if planErr == nil {
		// Detect a full temporary volume before publishing copies or removals.
		planErr = errors.Join(copies.flush(), deletes.flush())
	}
	if !incomplete && planErr == nil && ctx.Err() == nil && opts.names != nil && len(opts.names.normRoots) != 0 {
		opts.names.dirs = nil
		planErr = copies.replay(ctx, func(u URLs) {
			opts.names.collectNormalization(mirrorRelative(mj.sourceRoot, u.SourceContent.URL))
		})
		if planErr == nil && len(opts.names.remap) != 0 {
			return true, false
		}
	}
	if !incomplete && planErr == nil && ctx.Err() == nil {
		if opts.sourceNames != nil && len(opts.sourceNames.remap) != 0 {
			return true, false
		}
		if opts.isRemove && opts.names != nil && opts.isOverwrite && len(opts.names.fileDirs) > 0 {
			opts.names.protectReplacements(mj.sourceRoot, opts.scan)
			if !opts.isFake {
				planErr = deletes.replay(ctx, func(u URLs) {
					key := mirrorRelative(mj.targetRoot, u.TargetContent.URL)
					if opts.names.fileDirs.Contains(key) && opts.names.conflict(key) == nil {
						replacements[key] = &mirrorDirReplacement{anchor: opts.localRoot, target: u.TargetContent}
					}
				})
			}
		}
		if planErr == nil {
			planErr = p.replayCopies(ctx, &copies)
		}
		if deferDeletes {
			p.pending.Wait()
			for _, repl := range replacements {
				if err := repl.finish(ctx.Err() == nil && planErr == nil); err != nil {
					mj.statusCh <- URLs{Error: probe.NewError(err)}
				}
			}
		}
		if deferDeletes && planErr == nil && !p.remoteCopyFailed.Load() {
			planErr = deletes.replay(ctx, schedule)
		}
	}
	if planErr != nil && ctx.Err() == nil {
		mj.statusCh <- URLs{Error: probe.NewError(planErr)}
	}
	if opts.scan != nil {
		for _, err := range opts.scan.errs {
			mj.statusCh <- URLs{Error: err}
		}
		incomplete = incomplete || len(opts.scan.errs) != 0
	}
	return false, !incomplete && planErr == nil && ctx.Err() == nil
}

// when using a struct for copying, we could save a lot of passing of variables
func (mj *mirrorJob) mirror(ctx context.Context) bool {
	if mj.sourceRoot.Type == fileSystem && (mj.opts.isWatch || mj.opts.activeActive) && !mj.opts.isFake {
		root, err := os.OpenRoot(mj.sourceRoot.Path)
		if err != nil {
			mj.watcher.Stop()
			errorIf(probe.NewError(err), "Unable to open mirror source.")
			return true
		}
		defer root.Close()
		mj.localSource = root
	}
	if mj.targetRoot.Type == fileSystem && !mj.opts.isFake {
		anchor, err := openMirrorAnchor(mj.targetRoot.Path, false)
		if err != nil {
			// Preflight may already have subscribed, before watchMirror
			// takes ownership of stopping the watcher.
			mj.watcher.Stop()
			errorIf(probe.NewError(err), "Unable to open mirror destination.")
			return true
		}
		defer anchor.Close()
		mj.opts.localRoot = anchor
	}
	mj.initStatus()
	mj.parallel.startWorkers()
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)

	doneCh := make(chan struct{})

	// Starts watcher loop for watching for new events.
	if mj.opts.isWatch || mj.opts.activeActive {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mj.watchMirror(ctx)
		}()
	}

	// Start mirroring.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if !mj.startMirror(ctx) && mj.watchReady != nil {
			// Even with --skip-errors, watch needs a complete baseline. The
			// outer watch loop establishes a new subscription and retries.
			cancel()
		}
	}()

	// Close statusCh when both watch & mirror quits
	go func() {
		wg.Wait()
		mj.parallel.stopAndWait()
		close(mj.statusCh)
		close(doneCh)
	}()

	ret := mj.monitorMirrorStatus(cancel)
	<-doneCh
	return ret
}

func newMirrorJob(srcURL, dstURL string, opts mirrorOptions) *mirrorJob {
	mj := mirrorJob{
		sourceURL: srcURL,
		targetURL: dstURL,
		opts:      opts,
		statusCh:  make(chan URLs),
		watcher:   NewWatcher(UTCNow()),
	}

	if opts.isWatch || opts.activeActive {
		mj.watchReady = make(chan struct{})
	}
	mj.parallel = newParallelManager(mj.statusCh, opts.maxWorkers)
	return &mj
}

func (mj *mirrorJob) usesQuietStatus() bool {
	return globalQuiet || globalJSON || mj.opts.isSummary || mj.opts.isFake
}

// Both status implementations start background work. Create them only once
// monitorMirrorStatus can take responsibility for finishing them.
func (mj *mirrorJob) initStatus() {
	if mj.usesQuietStatus() {
		mj.status = NewQuietStatus(mj.parallel)
	} else {
		mj.status = NewProgressStatus(mj.parallel)
	}
	mj.status.SetCounts(mj.TotalObjects)
}

// copyBucketPolicies - copy policies from source to dest
func copyBucketPolicies(ctx context.Context, srcClt, dstClt Client, isOverwrite bool) *probe.Error {
	rules, err := srcClt.GetAccessRules(ctx)
	if err != nil {
		switch err.ToGoError().(type) {
		case APINotImplemented:
			return nil
		}
		return err
	}
	// Set found rules to target bucket if permitted
	for _, r := range rules {
		originalRule, _, err := dstClt.GetAccess(ctx)
		if err != nil {
			return err
		}
		// Set rule only if it doesn't exist in the target bucket
		// or force flag is activated
		if originalRule == "none" || isOverwrite {
			err = dstClt.SetAccess(ctx, r, false)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func getEventPathURLWin(srcURL, eventPath string) string {
	// A rename or move or sometimes even write event sets eventPath as an absolute filepath.
	// If the watch folder is a shared folder the write events show the entire event path,
	// from which we need to deduce the correct path relative to the source URL
	var eventRelPath, lastPathPrefix string
	var lastPathPrefixPos int
	sourceURLpathList := strings.Split(srcURL, slashSeperator)
	lenSrcURLSlice := len(sourceURLpathList)
	shdModifyEventPath := filepath.IsAbs(eventPath) && !filepath.IsAbs(srcURL) && lenSrcURLSlice > 1

	if shdModifyEventPath {
		lastPathPrefix = sourceURLpathList[lenSrcURLSlice-1]
		lastPathPrefixPos = strings.Index(eventPath, lastPathPrefix)
	}
	canModifyEventPath := shdModifyEventPath && lastPathPrefix != "" && lastPathPrefixPos > 0
	canModifyEventPath = canModifyEventPath && lastPathPrefixPos+len(lastPathPrefix) < len(eventPath)
	if canModifyEventPath {
		eventRelPath = filepath.ToSlash(eventPath[lastPathPrefixPos+len(lastPathPrefix):])
		eventPath = srcURL + eventRelPath
	}
	return eventPath
}

// A directory symlink is absent from the recursive file listing. It cannot
// stand in for a bucket, on either side of a root mirror.
func checkMirrorBucketDir(root, bucket string, allowMissing bool) error {
	name := filepath.Join(root, bucket)
	info, err := os.Lstat(name)
	if os.IsNotExist(err) && allowMissing {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a bucket directory", name)
	}
	return nil
}

// ListBuckets only lists directories. Confirm the source bucket path is
// absent, and that the root itself still exists, before removing a whole bucket.
func checkMissingBucketDir(root, bucket string) error {
	name := filepath.Join(root, bucket)
	_, err := os.Lstat(name)
	if err == nil {
		return fmt.Errorf("%s exists at the source bucket path", name)
	}
	if os.IsNotExist(err) {
		_, err = os.Stat(root)
	}
	return err
}

// Retry a transient failure to re-subscribe after a running mirror lost
// its stream. Keep the first preflight and permanent failures fatal.
func retryMirrorListen(restarting bool, err error) bool {
	if !restarting || err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		switch resp.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || xnet.IsNetworkOrHostDown(err, false)
}

func runMirror(ctx context.Context, srcURL, dstURL string, cli *cli.Context, encKeyDB map[string][]prefixSSEPair, restarting bool) bool {
	// Parse metadata.
	userMetadata := make(map[string]string)
	if cli.String("attr") != "" {
		var err *probe.Error
		userMetadata, err = getMetaDataEntry(cli.String("attr"))
		fatalIf(err, "Unable to parse attribute %v", cli.String("attr"))
		// Invalid attributes would be compared on every run but silently
		// discarded during upload, so the mirror could never converge.
		for k, v := range userMetadata {
			if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
				fatalIf(errInvalidArgument(), "Invalid mirror attribute %q: expected a valid HTTP header name and value.", k)
			}
		}
	}

	srcClt, err := newClient(srcURL)
	fatalIf(err, "Unable to initialize `"+srcURL+"`.")

	dstClt, err := newClient(dstURL)
	fatalIf(err, "Unable to initialize `"+dstURL+"`.")

	// This is kept for backward compatibility, `--force` means --overwrite.
	isOverwrite := cli.Bool("force")
	if !isOverwrite {
		isOverwrite = cli.Bool("overwrite")
	}

	isWatch := cli.Bool("watch") || cli.Bool("multi-master")
	isActiveActive := cli.Bool("active-active")
	isRemove := cli.Bool("remove")

	// Check again on watch restarts, before bucket reconciliation or subscription.
	srcRoot, dstRoot := srcClt.GetURL(), dstClt.GetURL()
	nestedTarget, overlap, rootErr := mirrorRootOverlap(srcRoot, dstRoot)
	fatalIf(probe.NewError(rootErr), "Unable to check mirror roots.")
	if overlap && (nestedTarget == "" || isRemove || isOverwrite || isWatch || isActiveActive) {
		fatalIf(errInvalidArgument(), "Mirror source and target roots must not overlap.")
	}
	if nestedTarget != "" && srcRoot.Type == fileSystem {
		nestedTarget, rootErr = mirrorListedPrefix(srcRoot.Path, nestedTarget)
		fatalIf(probe.NewError(rootErr), "Unable to resolve nested mirror target.")
	}

	// A named S3 source lists objects under that root, but ListBuckets
	// always covers the entire site. Never reconcile those two scopes.
	createDstBuckets := dstRoot.Type == objectStorage && dstRoot.Path == string(dstRoot.Separator)
	mirrorSrcBuckets := srcRoot.Type == objectStorage && srcRoot.Path == string(srcRoot.Separator)
	if createDstBuckets && srcRoot.Type == objectStorage && !mirrorSrcBuckets {
		fatalIf(errInvalidArgument(), "Specify a target bucket when mirroring an S3 bucket or prefix to S3.")
	}

	md5, checksum := parseChecksum(cli)

	// preserve is also expected to be overwritten if necessary
	isMetadata := cli.Bool("a") || isWatch || len(userMetadata) > 0
	isFake := cli.Bool("fake") || cli.Bool("dry-run")
	if isActiveActive && !isFake && srcRoot.Type == objectStorage && dstRoot.Type == objectStorage {
		srcAlias, _, _ := mustExpandAlias(srcURL)
		dstAlias, _, _ := mustExpandAlias(dstURL)
		if srcAlias == dstAlias {
			s3, ok := srcClt.(*S3Client)
			if !ok {
				fatalIf(errInvalidArgument(), "Cannot verify active-active write origin.")
			}
			originErr := s3.checkMirrorWriteOrigin(ctx)
			if ctx.Err() != nil {
				return false
			}
			fatalIf(probe.NewError(originErr), "Same-alias active-active mirrors require SILO write origin support.")
		}
	}

	mopts := mirrorOptions{
		nestedTarget:          nestedTarget,
		includeEmptyDirs:      true,
		isFake:                isFake,
		isRemove:              isRemove,
		isOverwrite:           isOverwrite,
		isWatch:               isWatch,
		isMetadata:            isMetadata,
		isSummary:             cli.Bool("summary"),
		isRetriable:           cli.Bool("retry"),
		md5:                   md5,
		checksum:              checksum,
		disableMultipart:      cli.Bool("disable-multipart"),
		skipErrors:            cli.Bool("skip-errors"),
		excludeOptions:        cli.StringSlice("exclude"),
		excludeBuckets:        cli.StringSlice("exclude-bucket"),
		excludeStorageClasses: cli.StringSlice("exclude-storageclass"),
		olderThan:             cli.String("older-than"),
		newerThan:             cli.String("newer-than"),
		storageClass:          cli.String("storage-class"),
		userMetadata:          userMetadata,
		encKeyDB:              encKeyDB,
		activeActive:          isActiveActive,
		maxWorkers:            cli.Int("max-workers"),
	}

	// If we are not using active/active and we are not removing
	// files from the remote, then we can exit the listing once
	// local files have been checked for diff.
	if !mopts.activeActive && !mopts.isRemove && !mopts.isWatch {
		mopts.sourceListingOnly = true
	}

	// Create a new mirror job and execute it
	mj := newMirrorJob(srcURL, dstURL, mopts)

	mj.bucketRegion = cli.String("region")

	mj.sourceRoot, mj.targetRoot = srcRoot, dstRoot
	mirrorBucketsToBuckets := mirrorSrcBuckets && createDstBuckets
	if cli.Bool("preserve") && mirrorBucketsToBuckets && !isFake {
		mj.opts.preserveBuckets = true
		mj.bucketStates = make(map[string]mirrorBucketState)
		mj.failedSetup = set.NewStringSet()
	}
	localBucketTarget := mirrorSrcBuckets && dstRoot.Type == fileSystem
	localBucketSource := createDstBuckets && srcRoot.Type == fileSystem
	if localBucketTarget || localBucketSource {
		mj.opts.localBucketNames = set.NewStringSet()
	}

	// Subscribe before either inventory. Even the bucket pass can
	// modify the destination. mirror takes ownership after preflight.
	started := false
	if mj.opts.isWatch || mj.opts.activeActive {
		if err := mj.watchURL(ctx, srcClt); err != nil {
			// Let mainMirror return the signal's exit status, without
			// treating an intentional shutdown as a subscription failure.
			if ctx.Err() != nil {
				return false
			}
			if mj.opts.activeActive || (mj.sourceRoot.Type == objectStorage && retryMirrorListen(restarting, err.ToGoError())) {
				errorIf(err, "Failed to start monitoring, retrying")
				return true
			}
			fatalIf(err, "Failed to start monitoring.")
		}
		defer func() {
			if !started {
				mj.watcher.Stop()
			}
		}()
	}
	if mirrorSrcBuckets || createDstBuckets {
		mj.opts.failedBuckets = set.NewStringSet()
		mj.retainedBuckets = make(map[string]Client)
		// Reconcile buckets before comparing the objects inside them.
		from, to := srcClt, dstClt
		if isActiveActive && mirrorBucketsToBuckets && !isFake {
			mj.site = &mirrorSite{Client: dstClt}
			from, to = &mirrorSite{Client: srcClt}, mj.site
		}
		for d := range bucketDifference(ctx, from, to, mj.opts) {
			if ctx.Err() != nil {
				// Drain any differences buffered before cancellation.
				continue
			}
			if d.Error != nil {
				if errors.Is(d.Error.ToGoError(), errMirrorBucketOrigin) {
					fatalIf(d.Error, "Cannot start whole-site active-active mirroring.")
				}
				if mj.opts.activeActive {
					errorIf(d.Error, "Failed to start mirroring.. retrying")
					return true
				}
				errorIf(d.Error, "Failed to list mirror buckets.")
				mj.opts.failedBuckets.Add("") // the bucket inventory is incomplete
				continue
			}

			if d.Diff == differInSecond {
				bucket := filepath.Base(d.secondContent.URL.Path)
				if !isRemove || !createDstBuckets || mj.opts.excludesBucket(bucket) {
					continue
				}
				if err := mj.removeMirrorBucket(ctx, bucket); err != nil {
					errorIf(err, "Unable to remove bucket `%s`.", bucket)
					mj.opts.failedBuckets.Add(bucket)
				}
				continue
			}

			sourceSuffix := filepath.Base(d.firstContent.URL.Path)
			if mj.opts.localBucketNames != nil {
				mj.opts.localBucketNames.Add(sourceSuffix)
			}
			if mj.opts.excludesBucket(sourceSuffix) {
				continue
			}
			var dirErr error
			if localBucketSource {
				dirErr = checkMirrorBucketDir(srcRoot.Path, sourceSuffix, false)
			} else if localBucketTarget {
				dirErr = checkMirrorBucketDir(dstRoot.Path, sourceSuffix, true)
			}
			if dirErr != nil {
				errorIf(probe.NewError(dirErr), "Unable to mirror bucket `%s`.", sourceSuffix)
				mj.opts.failedBuckets.Add(sourceSuffix)
				continue
			}
			existing := d.Diff != differInFirst
			if existing && !mj.opts.preserveBuckets || (!createDstBuckets && !localBucketTarget) || isFake {
				continue
			}
			if !existing && mj.usesQuietStatus() {
				printMsg(mirrorMessage{Source: path.Join(srcURL, sourceSuffix), Target: path.Join(dstURL, sourceSuffix)})
			}
			if err := mj.prepareBucket(ctx, sourceSuffix, existing, false); err != nil {
				errorIf(err, "Unable to prepare bucket at `%s`.", path.Join(dstURL, sourceSuffix))
				if mj.opts.preserveBuckets {
					mj.failedSetup.Add(sourceSuffix)
				} else {
					mj.opts.failedBuckets.Add(sourceSuffix)
				}
			}
		}
	}

	if ctx.Err() != nil {
		return false
	}
	// A subscription cannot replay objects already present at startup.
	// Rescan after backoff unless the user opted to isolate failed buckets.
	if len(mj.failedSetup) > 0 && mj.watchReady != nil && !mj.opts.skipErrors {
		return true
	}
	if mj.opts.failedBuckets.Contains("") {
		mj.parallel.stopAndWait()
		close(mj.statusCh)
		mj.initStatus()
		return mj.monitorMirrorStatus(func() {})
	}
	started = true
	return mj.mirror(ctx)
}

// Main entry point for mirror command.
func mainMirror(cliCtx *cli.Context) (result error) {
	done := make(chan struct{})
	mirrorSignal.Lock()
	mirrorSignal.done = done
	mirrorSignal.Unlock()
	defer func() {
		mirrorSignal.Lock()
		defer mirrorSignal.Unlock()
		if mirrorSignal.code != 0 {
			result = exitStatus(mirrorSignal.code)
		}
		mirrorSignal.done = nil
		close(done)
	}()

	// Additional command specific theme customization.
	console.SetColor("Mirror", color.New(color.FgGreen, color.Bold))

	ctx, cancelMirror := context.WithCancel(globalContext)
	defer cancelMirror()

	encKeyDB, err := validateAndCreateEncryptionKeys(cliCtx)
	fatalIf(err, "Unable to parse encryption keys.")

	// check 'mirror' cli arguments.
	srcURL, tgtURL := checkMirrorSyntax(ctx, cliCtx, encKeyDB)

	if prometheusAddress := cliCtx.String("monitoring-address"); prometheusAddress != "" {
		http.Handle("/metrics", promhttp.Handler())
		go func() {
			if e := http.ListenAndServe(prometheusAddress, nil); e != nil {
				fatalIf(probe.NewError(e), "Unable to setup monitoring endpoint.")
			}
		}()
	}

	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	restarting := false
	for {
		select {
		case <-ctx.Done():
			return exitStatus(globalErrorExitStatus)
		default:
			errorDetected := runMirror(ctx, srcURL, tgtURL, cliCtx, encKeyDB, restarting)
			if cliCtx.Bool("watch") || cliCtx.Bool("multi-master") || cliCtx.Bool("active-active") {
				restarting = true
				mirrorRestarts.Inc()
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(r.Float64() * float64(2*time.Second))):
				}
				continue
			}
			if errorDetected {
				return exitStatus(globalErrorExitStatus)
			}
			return nil
		}
	}
}
