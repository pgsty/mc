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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

func TestMirrorListenTransport(t *testing.T) {
	for _, tc := range []struct {
		name, method, query, media string
		status                     int
		hint, ready                bool
	}{
		{"stream", "GET", "events=put", "text/event-stream; charset=utf-8", 200, true, true},
		{"region", "GET", "location=", "text/event-stream", 200, false, false},
		{"wrong method", "POST", "events=put", "text/event-stream", 200, false, false},
		{"denied", "GET", "events=put", "text/event-stream", 403, true, false},
		{"wrong content", "GET", "events=put", "application/xml", 200, true, false},
		{"ordinary watch", "GET", "events=put", "text/event-stream", 200, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := false
			ctx := t.Context()
			if tc.name != "ordinary watch" {
				ctx = context.WithValue(ctx, listenReadyKey{}, func() { ready = true })
			}
			req := httptest.NewRequestWithContext(ctx, tc.method, "http://localhost/bucket?"+tc.query, nil)
			tr := listenTransport{cacheFuncTransport(func(r *http.Request) (*http.Response, error) {
				if got := r.Header.Get("X-Silo-Mirror-Listen") == "ready-v1"; got != tc.hint {
					t.Errorf("hint = %t", got)
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.media}}, Body: http.NoBody}, nil
			})}
			res, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if req.Header.Get("X-Silo-Mirror-Listen") != "" || ready != tc.ready {
				t.Fatalf("original request modified or ready = %t", ready)
			}
		})
	}
}

func TestMirrorListenFirstEvent(t *testing.T) {
	for _, tc := range []string{"new", "legacy", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			requested, allow := make(chan struct{}, 1), make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !r.URL.Query().Has("events") || r.Header.Get("X-Silo-Mirror-Listen") != "ready-v1" {
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(400)
					return
				}
				select {
				case requested <- struct{}{}:
				case <-r.Context().Done():
					return
				}
				select {
				case <-allow:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc == "new" {
					w.Header().Set("X-Silo-Mirror-Listen", "ready-v1")
					_, _ = io.WriteString(w, "{\"Records\":null}\n")
				}
				_, _ = io.WriteString(w, `{"Records":[{"eventName":"s3:ObjectCreated:Put","s3":{"bucket":{"name":"archive"},"object":{"key":"first"}}}]}`+"\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer s.Close()
			defer cancel()
			c, err := newFactory()(&Config{HostURL: s.URL + "/archive/", Region: "region", AccessKey: "access", SecretKey: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			watcher := NewWatcher(UTCNow())
			result := make(chan bool, 1)
			go func() { result <- (watcher.Join(ctx, c, true) == nil) }()
			select {
			case <-requested:
			case <-result:
				t.Fatal("subscription returned without sending a request")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case <-result:
				t.Fatal("subscription returned before the response")
			default:
			}
			if tc == "cancel" {
				cancel()
			} else {
				close(allow)
			}
			select {
			case ok := <-result:
				if ok {
					defer watcher.Stop()
				}
				if ok != (tc != "cancel") {
					t.Fatalf("subscription success = %t", ok)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("subscription did not finish")
			}
			if tc == "cancel" {
				return
			}
			select {
			case events := <-watcher.Events():
				if len(events) != 1 || !strings.HasSuffix(events[0].Path, "/archive/first") {
					t.Fatal("first real event lost or replaced")
				}
			case err := <-watcher.Errors():
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestMirrorListenBeforeBucketInventory(t *testing.T) {
	var listens, other atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("events") {
			listens.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>cannot subscribe</Message></Error>")
			return
		}
		other.Add(1)
		_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>backup</Name></Bucket></Buckets></ListAllMyBucketsResult>")
	}))
	defer s.Close()
	dst := t.TempDir()
	r := runCLI(t, s.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--watch", "--remove", "b4/", dst)
	if r.exitCode == 0 || listens.Load() == 0 || other.Load() != 0 {
		t.Fatalf("exit %d listens %d other %d: %s %s", r.exitCode, listens.Load(), other.Load(), r.stdout, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(dst, "backup")); !os.IsNotExist(err) {
		t.Fatal("modified target before subscribing")
	}
}

func TestMirrorProbeDenial(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.Header.Get("X-Silo-Mirror-Write") != "probe" {
			t.Errorf("unexpected %s %s after failed capability check", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer s.Close()
	r := runCLI(t, s.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--active-active", "b4/archive/", "b4/backup/")
	if r.exitCode != globalErrorExitStatus || !strings.Contains(string(r.stdout)+string(r.stderr), "capability check returned HTTP 403") {
		t.Fatalf("exit %d without the expected denial: %s %s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestMirrorListenRetry(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{io.EOF, true},
		{io.ErrUnexpectedEOF, true},
		{errors.New("Connection closed by foreign host"), true},
		{minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}, true},
		{minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}, false},
		{minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}, false},
		{minio.ErrorResponse{Code: "NotImplemented", StatusCode: 501}, false},
		{context.Canceled, false},
		{errors.New("invalid source"), false},
		{nil, false},
	} {
		if retryMirrorListen(false, tc.err) {
			t.Errorf("first preflight retried %v", tc.err)
		}
		if got := retryMirrorListen(true, tc.err); got != tc.retry {
			t.Errorf("restart retry for %v = %v, want %v", tc.err, got, tc.retry)
		}
	}
}

func TestMirrorListenRescan(t *testing.T) {
	for _, tc := range []struct {
		request, ack bool
	}{
		{false, false}, {false, true}, {true, false}, {true, true},
	} {
		ready := false
		ctx := context.WithValue(t.Context(), listenReadyKey{}, func() { ready = true })
		if tc.request {
			ctx = context.WithValue(ctx, mirrorRescanKey{}, true)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/bucket?events=put", nil)
		const data = "{}\n"
		tr := listenTransport{cacheFuncTransport(func(r *http.Request) (*http.Response, error) {
			if got := r.Header.Get(mirrorRescanHeader); (got == mirrorRescanPeer) != tc.request {
				t.Errorf("unexpected hint %q", got)
			}
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			if tc.ack {
				h.Set(mirrorRescanHeader, mirrorRescanPeer)
			}
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(data))}, nil
		})}
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		res.Body.Close()
		rescan := tc.request && tc.ack
		if !ready || string(got) != data || (rescan && !errors.Is(err, errMirrorStreamEnded)) || (!rescan && err != nil) {
			t.Fatalf("options=%+v ready=%t body=%q error=%v", tc, ready, got, err)
		}
		if req.Header.Get(mirrorRescanHeader) != "" {
			t.Error("input request mutated")
		}
	}
}

func TestMirrorListenRescanScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*mirrorJob)
	}{
		{"no overwrite", func(j *mirrorJob) { j.opts.isOverwrite = false }},
		{"no remove", func(j *mirrorJob) { j.opts.isRemove = false }},
		{"active-active", func(j *mirrorJob) { j.opts.activeActive = true }},
		{"one-shot", func(j *mirrorJob) { j.opts.isWatch = false }},
		{"preview", func(j *mirrorJob) { j.opts.isFake = true }},
		{"local source", func(j *mirrorJob) { j.sourceRoot.Type = fileSystem }},
		{"local target", func(j *mirrorJob) { j.targetRoot.Type = fileSystem }},
	} {
		var j mirrorJob
		j.opts.isWatch, j.opts.isRemove, j.opts.isOverwrite = true, true, true
		j.sourceRoot.Type, j.targetRoot.Type = objectStorage, objectStorage
		if !j.rescanOnPeerLoss() {
			t.Fatal("one-way overwrite and removal should opt in")
		}
		tc.change(&j)
		if j.rescanOnPeerLoss() {
			t.Errorf("unexpected opt-in for %s", tc.name)
		}
	}
}
