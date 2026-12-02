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

// Package limiter implements throughput upload and download limits via http.RoundTripper
package limiter

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"

	"golang.org/x/time/rate"
)

type limiter struct {
	upload, download *rate.Limiter
	transport        http.RoundTripper
}

type limitedBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelFunc
	bucket *rate.Limiter
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p[:min(len(p), b.bucket.Burst())])
	if n > 0 && b.bucket.WaitN(b.ctx, n) != nil {
		// Reads fit the burst, so WaitN either saw cancellation or refused
		// a wait that would miss the deadline. Returning before cancellation
		// would let the HTTP client retry the same request.
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	return n, err
}

func (b *limitedBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

func limitBody(ctx context.Context, body io.ReadCloser, bucket *rate.Limiter) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	return &limitedBody{ReadCloser: body, ctx: ctx, cancel: cancel, bucket: bucket}
}

func (l limiter) RoundTrip(req *http.Request) (*http.Response, error) {
	if l.transport == nil {
		return nil, errors.New("missing transport")
	}
	if l.upload != nil && req.Body != nil && req.Body != http.NoBody {
		// Copy only the request struct. Its body may fill in the original
		// Trailer map while streaming the last bytes.
		out := *req
		out.Body = limitBody(req.Context(), req.Body, l.upload)
		req = &out
	}
	res, err := l.transport.RoundTrip(req)
	if l.download != nil && res != nil && res.Body != nil && res.Body != http.NoBody {
		res.Body = limitBody(req.Context(), res.Body, l.download)
	}
	return res, err
}

// New shares a one-second burst for each direction across requests.
func New(uploadLimit, downloadLimit int64, transport http.RoundTripper) http.RoundTripper {
	if uploadLimit <= 0 && downloadLimit <= 0 {
		return transport
	}
	newBucket := func(n int64) *rate.Limiter {
		if n <= 0 {
			return nil
		}
		return rate.NewLimiter(rate.Limit(n), int(min(n, int64(math.MaxInt))))
	}
	return &limiter{upload: newBucket(uploadLimit), download: newBucket(downloadLimit), transport: transport}
}
