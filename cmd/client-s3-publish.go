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
	"net/http"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

// minio-go drops custom PUT headers on multipart completion, and its
// CopyDestOptions has no destination precondition. The destination header
// marshaler is the one public hook retained through both operations before
// signing. Keep this adapter local to object writes. Never use it on a
// source, or encode a request condition as stored metadata.
type publishHeaders struct {
	sse        encrypt.ServerSide
	singleCopy bool
}

func (h publishHeaders) Type() encrypt.Type {
	if h.sse == nil {
		return ""
	}
	return h.sse.Type()
}

func (h publishHeaders) Marshal(header http.Header) {
	if h.sse != nil {
		h.sse.Marshal(header)
	}
	// SSE-C also marshals headers for individual parts. Only the SDK's
	// PutObjectOptions.Header (PUT, initiate, complete) sets Content-Type
	// before invoking us. A single CopyObject never sends any parts.
	if h.singleCopy || header.Get("Content-Type") != "" {
		header.Set("If-None-Match", "*")
	}
}

// A successful HEAD miss proves absence only at the instant of the check.
// Keep the destination's COPY capability with that one transfer. A different
// endpoint (or even a later job on the same alias) may be an older server.
type copyConditionKey struct{}

func probeCopyCondition(ctx context.Context) context.Context {
	return context.WithValue(ctx, copyConditionKey{}, new(atomic.Bool))
}

func supportsConditionalCopy(ctx context.Context) bool {
	supported, ok := ctx.Value(copyConditionKey{}).(*atomic.Bool)
	return ok && supported.Load()
}

// ComposeObject does not return its upload ID on error or abort failed
// copies. Remember only the ID used by this call's own part or completion
// requests. Listing by key could abort another writer's concurrent upload.
type copyUploadKey struct{}

type copyUpload struct {
	id     atomic.Pointer[string]
	cancel context.CancelCauseFunc
}

type copyUploadTransport struct{ http.RoundTripper }

func (tr copyUploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodHead {
		if supported, ok := req.Context().Value(copyConditionKey{}).(*atomic.Bool); ok {
			resp, err := tr.RoundTripper.RoundTrip(req)
			known := false
			if err == nil && resp.StatusCode == http.StatusNotFound {
				values := resp.Header.Values("X-Silo-Copy-If-None-Match")
				known = len(values) == 1 && values[0] == "*"
			}
			supported.Store(known)
			return resp, err
		}
	}
	if req.Method == http.MethodPut || req.Method == http.MethodPost {
		if upload, ok := req.Context().Value(copyUploadKey{}).(*copyUpload); ok && upload.id.Load() == nil {
			if id := req.URL.Query().Get("uploadId"); id != "" {
				upload.id.CompareAndSwap(nil, &id)
			} else if req.Method == http.MethodPut && req.Header.Get("X-Amz-Copy-Source") != "" {
				// ComposeObject re-stats the source and switches to a single
				// COPY if it has become empty. That request no longer has
				// the planned completion conditions or mirror provenance.
				// Cancel just this SDK operation to prevent transport retries.
				upload.cancel(errors.New("source changed during multipart copy, refusing unexpected single COPY"))
				return nil, context.Canceled
			}
		}
	}
	return tr.RoundTripper.RoundTrip(req)
}

func composeObject(ctx context.Context, api *minio.Client, dst minio.CopyDestOptions, src minio.CopySrcOptions) error {
	composeCtx, cancelCopy := context.WithCancelCause(ctx)
	defer cancelCopy(nil)
	upload := &copyUpload{cancel: cancelCopy}
	_, err := api.ComposeObject(context.WithValue(composeCtx, copyUploadKey{}, upload), dst, src)
	if cause := context.Cause(composeCtx); err != nil && cause != nil {
		err = cause
	}
	id := upload.id.Load()
	if err == nil || id == nil {
		return err
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	core := minio.Core{Client: api}
	if abortErr := core.AbortMultipartUpload(cleanup, dst.Bucket, dst.Object, *id); abortErr != nil && minio.ToErrorResponse(abortErr).Code != "NoSuchUpload" {
		return errors.Join(err, fmt.Errorf("abort multipart copy: %w", abortErr))
	}
	return err
}
