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
	"fmt"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/notification"
)

func (mj *mirrorJob) currentLockObject(ctx context.Context, alias string, u ClientURL) (mirrorObject, *probe.Error) {
	o, err := mj.opts.currentMirrorObject(ctx, alias, u)
	if err == nil && o.VersionID == "" {
		return mirrorObject{}, probe.NewError(errors.New("missing version ID for object lock update")).Trace(u.String())
	}
	return o, err
}

func isLockNotification(kind notification.EventType) bool {
	return kind == notification.ObjectCreatedPutRetention || kind == notification.ObjectCreatedPutLegalHold
}

// An absent lock header can also mean that HEAD was not authorized to
// return it. Only an explicit no-configuration result means no retention.
func (o mirrorObject) retention(ctx context.Context) (minio.RetentionMode, time.Time, *probe.Error) {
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
	if err := verifyMirrorObjects(ctx, from, to); err != nil {
		return urls.WithError(probe.NewError(fmt.Errorf("cannot verify matching objects for lock update: %w", err)).Trace(dst.String()))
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
