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
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
)

const mirrorBucketHeader = "X-Silo-Mirror-Bucket"

var errMirrorBucketOrigin = errors.New("whole-site active-active mirrors require bucket origin support on both SILO sites. Upgrade all nodes and both mcli jobs")

// The two ListBuckets calls already required by the inventory precede every
// bucket action, including on an empty site. Probe each endpoint in that
// request, without probing or caching capabilities on ordinary SDK calls.
type (
	mirrorBucketProbeKey struct{}
	mirrorBucketProbe    struct{ region string }
)

func (p *mirrorBucketProbe) list(next http.RoundTripper, req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(mirrorBucketHeader, "probe")
	resp, err := next.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK {
		if values := resp.Header.Values(mirrorBucketHeader); len(values) != 1 || values[0] != mirrorReplayActive {
			p.region = ""
			return resp, nil
		}
		p.region = resp.Header.Get("X-Amz-Bucket-Region")
		if p.region == "" {
			p.region = "us-east-1"
		}
	}
	return resp, err
}

// Each inventory gets its own wrapper. The bucket diff reads from both
// inventories before dispatching work. Its target client is then read-only.
type mirrorSite struct {
	Client
	buckets *minio.Client
}

func (s *mirrorSite) ListBuckets(ctx context.Context) ([]*ClientContent, *probe.Error) {
	var p mirrorBucketProbe
	list, err := s.Client.ListBuckets(context.WithValue(ctx, mirrorBucketProbeKey{}, &p))
	if err != nil {
		return nil, err
	}
	c, ok := s.Client.(*S3Client)
	if !ok || p.region == "" {
		return nil, probe.NewError(errMirrorBucketOrigin)
	}
	api, e := (mirrorWriteTransport{client: c, region: p.region, bucket: true}).api()
	if e != nil {
		return nil, probe.NewError(e)
	}
	s.buckets = api
	return list, nil
}

func (s *mirrorSite) create(ctx context.Context, bucket, region string, lock bool) *probe.Error {
	return probe.NewError(s.buckets.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: region, ObjectLocking: lock}))
}

func (s *mirrorSite) remove(ctx context.Context, bucket string, live bool) *probe.Error {
	err := s.buckets.RemoveBucket(ctx, bucket)
	if err != nil && live && minio.ToErrorResponse(err).Code == "NoSuchBucket" {
		return nil
	}
	return probe.NewError(err)
}

// Bucket creation is a barrier for the keys that follow it. Keep a failed
// setup closed even when --skip-errors lets the watch continue. A default
// retention rule needs a checksum only on its own bucket.
type mirrorBucketState struct {
	lockedBucket string
	blocked      bool
	md5          bool
}

var errMirrorBucketLock = errors.New("cannot mirror objects before bucket lock configuration is verified")

func (mj *mirrorJob) bucketState(key string) mirrorBucketState {
	if len(mj.bucketStates) == 0 {
		return mirrorBucketState{}
	}
	bucket, _, _ := strings.Cut(strings.TrimPrefix(key, "/"), "/")
	return mj.bucketStates[bucket]
}

func validMirrorBucketKey(bucket string) bool {
	return bucket != "" && bucket != "." && bucket != ".." && !strings.Contains(bucket, "/")
}

type mirrorBucketLock struct {
	enabled  bool
	mode     minio.RetentionMode
	validity uint64
	unit     minio.ValidityUnit
}

func readMirrorBucketLock(ctx context.Context, c Client) (mirrorBucketLock, *probe.Error) {
	status, mode, validity, unit, err := c.GetObjectLockConfig(ctx)
	if err != nil {
		switch minio.ToErrorResponse(err.ToGoError()).Code {
		case "ObjectLockConfigurationNotFoundError", "NoSuchObjectLockConfiguration":
			return mirrorBucketLock{}, nil
		}
		return mirrorBucketLock{}, err
	}
	noRule := mode == "" && validity == 0 && unit == ""
	validRule := mode.IsValid() && validity > 0 && (unit == minio.Days || unit == minio.Years)
	if status != "Enabled" || !noRule && !validRule {
		return mirrorBucketLock{}, probe.NewError(errors.New("unexpected bucket object lock configuration"))
	}
	return mirrorBucketLock{true, mode, validity, unit}, nil
}

// Never overwrite the protection of an existing bucket. A prior attempt
// may have created a locked bucket but failed to apply its default rule.
func (lock mirrorBucketLock) ensure(ctx context.Context, dst Client, existing bool) (mirrorBucketLock, *probe.Error) {
	if !existing {
		if lock.mode != "" {
			return lock, dst.SetObjectLockConfig(ctx, lock.mode, lock.validity, lock.unit)
		}
		return lock, nil
	}
	actual, err := readMirrorBucketLock(ctx, dst)
	if err != nil {
		return mirrorBucketLock{}, err
	}
	if lock.enabled && !actual.enabled || lock.mode != "" && actual != lock {
		return mirrorBucketLock{}, probe.NewError(errors.New("target bucket lacks the source object lock or has different default retention"))
	}
	return actual, nil
}

// The destination may require a checksum even if the source does not.
// Replace (never merge) the state of an earlier incarnation of this name.
func (mj *mirrorJob) bucketReady(bucket string, actual mirrorBucketLock) {
	delete(mj.bucketStates, bucket)
	if actual.enabled {
		mj.bucketStates[bucket] = mirrorBucketState{
			lockedBucket: bucket,
			md5:          actual.mode != "" && !mj.opts.checksum.IsSet(),
		}
	}
}

// Default retention can change without another bucket creation event.
// Check both sites on each live copy into a locked bucket. An object
// notification must never change an existing destination rule.
func (mj *mirrorJob) liveBucketMD5(ctx context.Context, bucket string) (bool, *probe.Error) {
	src, err := newClient(path.Join(mj.sourceURL, bucket))
	if err != nil {
		return false, err
	}
	lock, err := readMirrorBucketLock(ctx, src)
	if err != nil {
		return false, err
	}
	dst, err := newClient(path.Join(mj.targetURL, bucket))
	if err != nil {
		return false, err
	}
	actual, err := lock.ensure(ctx, dst, true)
	return actual.mode != "" && !mj.opts.checksum.IsSet(), err
}

// An echoed creation is a barrier too, but never authorizes a mutation.
// The peer created our source and can still be setting its default rule.
// Read the destination (the original bucket), not the unfinished replica.
func (mj *mirrorJob) refreshBucket(ctx context.Context, bucket string) *probe.Error {
	mj.bucketStates[bucket] = mirrorBucketState{blocked: true}
	dst, err := newClient(path.Join(mj.targetURL, bucket))
	if err != nil {
		return err
	}
	actual, err := readMirrorBucketLock(ctx, dst)
	if err != nil {
		// A late receipt can outlive the bucket. Do not resurrect it or
		// ask the outer watch loop to retry this stale creation.
		if minio.ToErrorResponse(err.ToGoError()).Code == "NoSuchBucket" {
			return nil
		}
		return err
	}
	mj.bucketReady(bucket, actual)
	return nil
}

// Both the inventory and a live creation prepare the destination before
// releasing object work. The lock must be enabled in the creation request.
func (mj *mirrorJob) prepareBucket(ctx context.Context, bucket string, existing, live bool) *probe.Error {
	var src, dst Client
	var lock mirrorBucketLock
	var err *probe.Error
	if mj.opts.preserveBuckets {
		mj.bucketStates[bucket] = mirrorBucketState{blocked: true}
		src, err = newClient(path.Join(mj.sourceURL, bucket))
		if err != nil {
			return err
		}
		lock, err = readMirrorBucketLock(ctx, src)
		if err != nil {
			return err
		}
	}

	if mj.site == nil || mj.opts.preserveBuckets {
		dst, err = newClient(path.Join(mj.targetURL, bucket))
		if err != nil {
			return err
		}
	}
	if !existing {
		if mj.site != nil {
			err = mj.site.create(ctx, bucket, mj.bucketRegion, lock.enabled)
		} else {
			err = dst.MakeBucket(ctx, mj.bucketRegion, false, lock.enabled)
		}
		if err != nil {
			// A queued creation may have been handled by the inventory.
			// Verify our own existing bucket, never accept a global name collision.
			if !live || minio.ToErrorResponse(err.ToGoError()).Code != "BucketAlreadyOwnedByYou" {
				return err
			}
			existing = true
		}
	}
	if !mj.opts.preserveBuckets {
		return nil
	}
	actual, err := lock.ensure(ctx, dst, existing)
	if err != nil {
		return err
	}
	mj.bucketReady(bucket, actual)
	// Access policy copying remains restricted to fresh inventory
	// creations. A notification does not authorize changing public access.
	if !existing && !live {
		errorIf(copyBucketPolicies(ctx, src, dst, mj.opts.isOverwrite), "Unable to copy bucket policies to `%s`.", dst.GetURL())
	}
	return nil
}
