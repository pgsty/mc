// Copyright (c) 2023 MinIO, Inc.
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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/minio-go/v7/pkg/signer"
)

const perfPhaseGrace = 10 * time.Second

// The HTTP transport may still be reading when Do returns an early response.
type perfUploadBody struct {
	mu      sync.Mutex
	end     time.Time
	block   []byte
	sent    uint64
	stopped bool
}

func (b *perfUploadBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || !time.Now().Before(b.end) {
		return 0, io.EOF
	}
	n := copy(p, b.block)
	b.sent += uint64(n)
	return n, nil
}

func (b *perfUploadBody) stop() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	return b.sent
}

func (b *perfUploadBody) Close() error { b.stop(); return nil }

func (s *perfSession) upload(parent context.Context, window time.Duration) (uint64, time.Duration, error) {
	ctx, cancel := context.WithTimeout(parent, window+perfPhaseGrace)
	defer cancel()
	s.identity.ctx = ctx
	cc := s.admin.CredContext()
	creds, err := s.creds.GetWithContext(cc)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, 0, ctxErr
	}
	if err != nil {
		return 0, 0, err
	}

	body := &perfUploadBody{block: make([]byte, 128<<10)}
	_, _ = rand.Read(body.block)
	endpoint := s.admin.GetEndpointURL().JoinPath("/minio/admin/v3/speedtest/client/devnull")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), body)
	if err != nil {
		return 0, 0, err
	}
	req.ContentLength = -1
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	req = signer.SignV4(*req, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, "")
	// Preserve the session's transport and cookie jar. The streaming POST has
	// no GetBody and must never be replayed at a redirect target.
	client := *cc.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	body.end = start.Add(window)
	resp, err := client.Do(req)
	elapsed := time.Since(start)
	sent := body.stop()
	resp, err = checkAdminResponse(resp, err, "client upload")
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if _, err = io.Copy(io.Discard, resp.Body); err != nil {
		return 0, 0, err
	}
	if ctx.Err() != nil {
		return 0, 0, ctx.Err()
	}
	if sent == 0 {
		return 0, 0, errors.New("upload acknowledged without sending data")
	}
	return sent, elapsed, nil
}

func perfExtraTime(body []byte) (time.Duration, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return 0, err
	}
	if fields == nil {
		return 0, errors.New("expected a timing object")
	}
	if len(fields) == 0 {
		return 0, nil
	}
	for key := range fields {
		switch strings.ToLower(key) {
		case "error", "code", "message":
			return 0, fmt.Errorf("server returned an error: %s", body)
		}
	}
	var dur int64
	raw := fields["dur"]
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &dur) != nil || dur < 0 {
		return 0, errors.New("invalid server wait duration")
	}
	return time.Duration(dur), nil
}

func (s *perfSession) client(ctx context.Context, duration time.Duration, m *perfMeasurement) error {
	window := min(max(duration, madmin.MinClientPerfTimeout), madmin.MaxClientPerfTimeout)
	sent, elapsed, err := s.upload(ctx, window)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	extra, cancel := context.WithTimeout(ctx, perfPhaseGrace)
	defer cancel()
	resp, err := s.post(extra, "/client/devnull/extratime", nil)
	if err != nil {
		return fmt.Errorf("extratime: %w", err)
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, 1<<20, "extratime")
	if err != nil {
		return fmt.Errorf("extratime: %w", err)
	}
	wait, err := perfExtraTime(body)
	if err != nil {
		return fmt.Errorf("extratime: %w", err)
	}
	if extra.Err() != nil {
		return extra.Err()
	}
	if elapsed <= wait {
		return errors.New("server wait leaves no positive upload duration")
	}
	m.result.ClientResult = &madmin.ClientPerfResult{
		Endpoint:  scrubSecretsFromOutput(s.admin.GetEndpointURL().String()),
		BytesSend: sent, TimeSpent: (elapsed - wait).Nanoseconds(),
	}
	return nil
}
