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
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/notification"
)

// A lock event changes the policy of an existing version. Pin HEAD and
// any subsequent body reads or updates to the same pair of versions.
type lockObject struct {
	cl Client
	*ClientContent
	sse encrypt.ServerSide
}

func (mj *mirrorJob) currentLockObject(ctx context.Context, alias string, u ClientURL) (lockObject, *probe.Error) {
	cl, err := newClientFromAlias(alias, u.String())
	if err != nil {
		return lockObject{}, err
	}
	sse := getSSE(alias+u.Path, mj.opts.encKeyDB[alias])
	obj, err := cl.Stat(ctx, StatOptions{headOnly: true, sse: sse})
	if err != nil {
		return lockObject{}, err
	}
	if obj.VersionID == "" {
		return lockObject{}, probe.NewError(errors.New("missing version ID for object lock update")).Trace(u.String())
	}
	return lockObject{cl, obj, sse}, nil
}

var errLockObjectMismatch = errors.New("cannot verify matching objects for lock update")

func (o lockObject) open(ctx context.Context) (io.ReadCloser, error) {
	body, info, err := o.cl.Get(ctx, GetOptions{VersionID: o.VersionID, SSE: o.sse})
	if err != nil {
		return nil, err.ToGoError()
	}
	if info.VersionID != o.VersionID || info.Size != o.Size {
		body.Close()
		return nil, errLockObjectMismatch
	}
	return body, nil
}

// Only plaintext single-part ETags have a known representation. An upload
// completed with one part uses MD5(binary MD5) followed by "-1".
func (o lockObject) singlePartTag() (digest []byte, multipart bool) {
	if o.sse != nil || o.Metadata[amzObjectSSE] != "" || o.Metadata["X-Amz-Server-Side-Encryption-Customer-Algorithm"] != "" {
		return nil, false
	}
	tag, part := strings.CutSuffix(o.ETag, "-1")
	if len(tag) != 2*md5.Size {
		return nil, false
	}
	digest, err := hex.DecodeString(tag)
	if err != nil {
		return nil, false
	}
	return digest, part
}

// Different part boundaries change the ETag without changing the data.
// Use matching headers when possible. If either side has a known digest
// only the other side needs to be read. Never download into memory in full.
func verifyLockObjects(ctx context.Context, a, b lockObject) error {
	if a.Size != b.Size || a.Size < 0 {
		return errLockObjectMismatch
	}
	if a.ETag != "" && a.ETag == b.ETag {
		return nil
	}
	if sum := a.Checksum["SHA256"]; sum != "" && sum == b.Checksum["SHA256"] {
		return nil
	}
	want, part := a.singlePartTag()
	got, otherPart := b.singlePartTag()
	if want == nil && got == nil {
		return compareLockBodies(ctx, a, b)
	}
	if want == nil || otherPart && !part {
		want, got, part, b = got, want, otherPart, a
	} else if got != nil && part == otherPart {
		// Hexadecimal case does not change a known plaintext digest.
		if bytes.Equal(want, got) {
			return nil
		}
		return errLockObjectMismatch
	}
	h := md5.New()
	if got == nil {
		body, err := b.open(ctx)
		if err != nil {
			return err
		}
		defer body.Close()
		n, err := io.Copy(h, body)
		if err != nil {
			return err
		}
		if n != b.Size {
			return io.ErrUnexpectedEOF
		}
		got = h.Sum(nil)
	}
	if part {
		h.Reset()
		if _, err := h.Write(got); err != nil {
			return err
		}
		got = h.Sum(nil)
	}
	if !bytes.Equal(want, got) {
		return errLockObjectMismatch
	}
	return nil
}

// Both tags are opaque, e.g. multipart uploads with different layouts.
// Compare the pinned streams in bounded chunks and stop at the first mismatch.
func compareLockBodies(ctx context.Context, a, b lockObject) error {
	left, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer left.Close()
	right, err := b.open(ctx)
	if err != nil {
		return err
	}
	defer right.Close()
	var x, y [32 << 10]byte
	for remaining := a.Size; remaining > 0; {
		n := min(remaining, int64(len(x)))
		if _, err := io.ReadFull(left, x[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(right, y[:n]); err != nil {
			return err
		}
		if !bytes.Equal(x[:n], y[:n]) {
			return errLockObjectMismatch
		}
		remaining -= n
	}
	return nil
}

func isLockNotification(kind notification.EventType) bool {
	return kind == notification.ObjectCreatedPutRetention || kind == notification.ObjectCreatedPutLegalHold
}

// An absent lock header can also mean that HEAD was not authorized to
// return it. Only an explicit no-configuration result means no retention.
func (o lockObject) retention(ctx context.Context) (minio.RetentionMode, time.Time, *probe.Error) {
	mode, until, err := o.cl.GetObjectRetention(ctx, o.VersionID)
	if err != nil {
		if minio.ToErrorResponse(err.ToGoError()).Code == "NoSuchObjectLockConfiguration" {
			return "", time.Time{}, nil
		}
		return "", time.Time{}, err
	}
	if !mode.IsValid() || until.IsZero() {
		return "", time.Time{}, probe.NewError(errors.New("invalid object retention state"))
	}
	return mode, until, nil
}

// A notification changes one lock field on the existing mirror. Never infer a
// clear from omitted HEAD metadata (e.g. the caller lacks permission to read it).
func (mj *mirrorJob) mirrorLockEvent(ctx context.Context, urls URLs, event EventInfo) URLs {
	if urls.TargetContent.URL.Type != objectStorage {
		return urls
	}
	src, dst := urls.SourceContent.URL, urls.TargetContent.URL
	msg := mirrorMessage{
		Source: urls.SourceAlias + src.Path, Target: urls.TargetAlias + dst.Path,
		EventType: event.Type, EventTime: event.Time, Action: "retention",
	}
	if event.Type == notification.ObjectCreatedPutLegalHold {
		msg.Action = "legal-hold"
	}

	if event.VersionID == "" {
		return urls.WithError(probe.NewError(errors.New("missing source version ID in lock notification")))
	}
	// Ignore delayed notifications for historical versions. A replacement
	// at the destination must never inherit the old version's lock update.
	from, err := mj.currentLockObject(ctx, urls.SourceAlias, src)
	if err != nil {
		return urls.WithError(err)
	}
	if event.VersionID != from.VersionID {
		return urls
	}
	to, err := mj.currentLockObject(ctx, urls.TargetAlias, dst)
	if err != nil {
		return urls.WithError(err)
	}
	// Compare the pinned policies first. A reflected notification must not
	// produce another write or force a second download of a large object.
	var apply func() *probe.Error
	if event.Type == notification.ObjectCreatedPutLegalHold {
		hold, err := from.cl.GetObjectLegalHold(ctx, from.VersionID)
		if err != nil {
			return urls.WithError(err)
		}
		if !hold.IsValid() {
			return urls.WithError(probe.NewError(errors.New("missing legal hold state")))
		}
		current := minio.LegalHoldStatus(to.Metadata[AmzObjectLockLegalHold])
		if !current.IsValid() {
			current, err = to.cl.GetObjectLegalHold(ctx, to.VersionID)
			if err != nil {
				return urls.WithError(err)
			}
			if current != "" && !current.IsValid() {
				return urls.WithError(probe.NewError(errors.New("invalid destination legal hold state")))
			}
		}
		if hold == current {
			return urls
		}
		apply = func() *probe.Error { return to.cl.PutObjectLegalHold(ctx, to.VersionID, hold) }
	} else {
		mode, until, err := from.retention(ctx)
		if err != nil {
			return urls.WithError(err)
		}
		current := minio.RetentionMode(to.Metadata[AmzObjectLockMode])
		expiry, _ := time.Parse(time.RFC3339, to.Metadata[AmzObjectLockRetainUntilDate])
		if !current.IsValid() || expiry.IsZero() {
			current, expiry, err = to.retention(ctx)
			if err != nil {
				return urls.WithError(err)
			}
		}
		if mode == current && until.Equal(expiry) {
			return urls
		}
		// A watch must never bypass a destination governance policy.
		apply = func() *probe.Error { return to.cl.PutObjectRetention(ctx, to.VersionID, mode, until, false) }
	}
	if err := verifyLockObjects(ctx, from, to); err != nil {
		return urls.WithError(probe.NewError(err).Trace(dst.String()))
	}
	if mj.opts.isFake {
		mj.preview(msg.Action, msg)
		return urls
	}
	if err := apply(); err != nil {
		return urls.WithError(err)
	}
	if !mj.opts.isSummary {
		mj.status.PrintMsg(msg)
	}
	return urls
}
