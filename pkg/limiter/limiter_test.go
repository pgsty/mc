// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package limiter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLimitedUploadPreservesTrailers(t *testing.T) {
	const key = "X-Upload-Checksum"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, r.Trailer.Get(key))
	}))
	defer server.Close()
	reader, writer := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Trailer = http.Header{key: nil}
	go func() {
		if _, err := io.WriteString(writer, "payload"); err != nil {
			writer.CloseWithError(err)
			return
		}
		req.Trailer.Set(key, "final-value")
		writer.Close()
	}()
	client := &http.Client{Transport: New(1024, 0, server.Client().Transport)}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != "final-value" {
		t.Fatalf("server received trailer %q, read error %v", got, err)
	}
}

func TestTransferLimits(t *testing.T) {
	for _, direction := range []string{"upload", "download"} {
		for _, tc := range []struct {
			name                       string
			timeout, cancelAt, elapsed time.Duration
			wantErr                    error
		}{
			{"normal", 0, 0, 2 * time.Second, nil},
			{"cancel", 0, 200 * time.Millisecond, 200 * time.Millisecond, context.Canceled},
			{"deadline", 200 * time.Millisecond, 0, 200 * time.Millisecond, context.DeadlineExceeded},
			{"cancel before deadline", 500 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond, context.Canceled},
		} {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					var cancel context.CancelFunc
					if tc.timeout > 0 {
						ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					} else {
						ctx, cancel = context.WithCancel(ctx)
					}
					defer cancel()
					data := make([]byte, 3*1024)
					tr := roundTrip(func(req *http.Request) (*http.Response, error) {
						_, err := io.Copy(io.Discard, req.Body)
						req.Body.Close()
						if err != nil {
							return nil, err
						}
						return &http.Response{Body: io.NopCloser(bytes.NewReader(data))}, nil
					})
					var up, down int64
					if direction == "upload" {
						up = 1024
					} else {
						down = 1024
					}
					limited := New(up, down, tr)
					req, err := http.NewRequestWithContext(ctx, "POST", "http://example.test", bytes.NewReader(data))
					if err != nil {
						t.Fatal(err)
					}
					if tc.cancelAt > 0 {
						time.AfterFunc(tc.cancelAt, cancel)
					}
					start := time.Now()
					resp, err := limited.RoundTrip(req)
					if err == nil {
						_, err = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
					elapsed := time.Since(start)
					if !errors.Is(err, tc.wantErr) || elapsed != tc.elapsed {
						t.Fatalf("got %v after %s, want %v after %s", err, elapsed, tc.wantErr, tc.elapsed)
					}
				})
			})
		}
	}
}
