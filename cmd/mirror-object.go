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

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

// A data comparison reads the same objects that were inspected. Lock
// updates additionally require both objects to have explicit version IDs.
type mirrorObject struct {
	cl Client
	*ClientContent
	sse encrypt.ServerSide
}

func (opts *mirrorOptions) currentMirrorObject(ctx context.Context, alias string, u ClientURL) (mirrorObject, *probe.Error) {
	cl, err := newClientFromAlias(alias, u.String())
	if err != nil {
		return mirrorObject{}, err
	}
	sse := getSSE(alias+u.Path, opts.encKeyDB[alias])
	obj, err := cl.Stat(ctx, StatOptions{headOnly: true, sse: sse})
	if err != nil {
		return mirrorObject{}, err
	}
	return mirrorObject{cl, obj, sse}, nil
}

var (
	errMirrorContentsDiffer = errors.New("mirror object contents differ")
	errMirrorObjectChanged  = errors.New("object changed during mirror comparison")
)

func (o mirrorObject) open(ctx context.Context) (io.ReadCloser, error) {
	body, info, err := o.cl.Get(ctx, GetOptions{VersionID: o.VersionID, SSE: o.sse})
	if err != nil {
		return nil, err.ToGoError()
	}
	if info.VersionID != o.VersionID || info.Size != o.Size || o.ETag != "" && info.ETag != "" && o.ETag != info.ETag {
		body.Close()
		return nil, errMirrorObjectChanged
	}
	return body, nil
}

// Only plaintext single-part ETags have a known representation. An upload
// completed with one part uses MD5(binary MD5) followed by "-1".
func (o mirrorObject) singlePartTag() (digest []byte, multipart bool) {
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
func verifyMirrorObjects(ctx context.Context, a, b mirrorObject) error {
	if a.Size < 0 || b.Size < 0 {
		return errMirrorObjectChanged
	}
	if a.Size != b.Size {
		return errMirrorContentsDiffer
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
		return compareMirrorBodies(ctx, a, b)
	}
	if want == nil || otherPart && !part {
		want, got, part, b = got, want, otherPart, a
	} else if got != nil && part == otherPart {
		// Hexadecimal case does not change a known plaintext digest.
		if bytes.Equal(want, got) {
			return nil
		}
		return errMirrorContentsDiffer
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
		return errMirrorContentsDiffer
	}
	return nil
}

// Both tags are opaque, e.g. multipart uploads with different layouts.
// Compare the pinned streams in bounded chunks and stop at the first mismatch.
func compareMirrorBodies(ctx context.Context, a, b mirrorObject) error {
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
			return errMirrorContentsDiffer
		}
		remaining -= n
	}
	return nil
}

// Older watchers stamped replicas with the slightly later notification
// time. Compare content before publishing a new version. A destination
// that vanished after LIST is a conflict, not a missing object.
func (opts *mirrorOptions) sameReplica(ctx context.Context, pair URLs) (bool, *probe.Error) {
	src, dst := pair.SourceContent, pair.TargetContent
	if src.ETag != "" && src.ETag == dst.ETag {
		return true, nil
	}
	current := func(alias string, listed *ClientContent) (mirrorObject, *probe.Error) {
		o, err := opts.currentMirrorObject(ctx, alias, listed.URL)
		if err == nil && (o.Size != listed.Size || listed.ETag != "" && o.ETag != listed.ETag || listed.VersionID != "" && o.VersionID != listed.VersionID) {
			err = probe.NewError(errMirrorObjectChanged).Trace(listed.URL.String())
		}
		return o, err
	}
	b, err := current(pair.TargetAlias, dst)
	if err != nil {
		return false, err
	}
	a, err := current(pair.SourceAlias, src)
	if err != nil {
		return false, err
	}
	if e := verifyMirrorObjects(ctx, a, b); e != nil {
		if errors.Is(e, errMirrorContentsDiffer) {
			return false, nil
		}
		return false, probe.NewError(e).Trace(src.URL.String(), dst.URL.String())
	}
	return true, nil
}
