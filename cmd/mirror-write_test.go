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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorWriteOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, origin        string
		kind                notification.EventType
		stamped, skip, fail bool
	}{
		{"mirror copy", "aa-v1", notification.ObjectCreatedCopy, false, true, false},
		{"mirror upload", "aa-v1", notification.ObjectCreatedPut, true, true, false},
		{"user copy", "local", notification.ObjectCreatedCopy, true, false, false},
		{"user upload", "local", notification.ObjectCreatedPut, true, false, false},
		{"user compose", "local", notification.ObjectCreatedCompleteMultipartUpload, true, false, false},
		{"legacy copy", "", notification.ObjectCreatedCopy, true, false, false},
		{"legacy mirror", "", notification.ObjectCreatedPut, true, true, false},
		{"legacy user", "", notification.ObjectCreatedPut, false, false, false},
		{"unknown", "aa-v2", notification.ObjectCreatedPut, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := EventInfo{Type: tc.kind, mirrorReplay: tc.origin}
			src := &ClientContent{}
			if tc.stamped {
				src.Metadata = map[string]string{activeActiveSourceModTimeKey: "inherited"}
			}
			skip, err := e.skipMirrorWrite(src)
			if skip != tc.skip || (err != nil) != tc.fail {
				t.Fatalf("skip %v, error %v", skip, err)
			}
		})
	}
}

func TestMirrorWriteVersions(t *testing.T) {
	c := S3Client{targetURL: newClientURL("https://silo.test")}
	for _, tc := range []struct {
		kind            notification.EventType
		v, source, want string
	}{
		{notification.ObjectCreatedCopy, "copy", "minio:s3", "copy"},
		{notification.ObjectCreatedPut, "put", "minio:s3", "put"},
		{notification.ObjectCreatedCompleteMultipartUpload, "parts", "minio:s3", "parts"},
		{notification.ObjectCreatedPost, "post", "minio:s3", "post"},
		{notification.ObjectCreatedPutLegalHold, "hold", "minio:s3", ""},
		{notification.ObjectCreatedPutRetention, "ret", "minio:s3", ""},
		{notification.ObjectRemovedDelete, "delete", "minio:s3", ""},
		{notification.ObjectCreatedCopy, "copy", "aws:s3", ""},
		{notification.ObjectCreatedPut, "null", "minio:s3", ""},
	} {
		var rec notification.Event
		rec.EventName, rec.EventSource = string(tc.kind), tc.source
		rec.S3.Object.Key, rec.S3.Object.VersionID = "a%2Fb+%25", tc.v
		rec.S3.Bucket.Name = "bucket"
		rec.ResponseElements = map[string]string{mirrorReplayHeader: mirrorReplayActive}
		e := c.notificationToEventsInfo(notification.Info{Records: []notification.Event{rec}})[0]
		if e.dataVersion != tc.want || (e.mirrorReplay == mirrorReplayActive) != (tc.source == "minio:s3") {
			t.Errorf("%s version %q, origin %q", tc.kind, e.dataVersion, e.mirrorReplay)
		}
		if isLockNotification(tc.kind) && e.VersionID != tc.v {
			t.Error("lost the lock's own version")
		}
	}
}

func TestMirrorWritePendingVersions(t *testing.T) {
	var inv mirrorInventory
	then := time.Unix(100, 0)
	data := func(id string, tick int) EventInfo {
		return EventInfo{Path: "bucket/key", mirrorReplay: "local", dataVersion: id, objectTime: then.Add(time.Duration(tick) * time.Millisecond)}
	}
	older, done, later := data("first", 1), data("second", 2), data("third", 3)
	hold := EventInfo{Path: older.Path, Type: notification.ObjectCreatedPutLegalHold, VersionID: "first"}
	removed := EventInfo{Path: older.Path, Type: notification.ObjectRemovedDelete}
	other := older
	other.Path = "bucket/other"
	unknown := data("unknown", 1)
	unknown.mirrorReplay = "aa-v2"
	// Keep an out-of-order, newer notification, an unresolved version,
	// unrelated keys and every later change including an older timestamp.
	events := []EventInfo{older, hold, other, removed, data("null", 1), unknown, data("future", 4), done, done, later, data("late", 1)}
	for _, e := range events {
		inv.track(e)
	}
	if inv.lookup(older.Path, "null") != nil || inv.lookup(older.Path, "unknown") != nil {
		t.Fatal("a mutable or unknown version was eligible for coalescing")
	}
	inv.lookup(done.Path, done.dataVersion).copied.Store(true)
	want := []EventInfo{hold, other, removed, data("null", 1), unknown, data("future", 4), later, data("late", 1)}
	got := inv.remaining(events)
	if !slices.EqualFunc(want, got, func(a, b EventInfo) bool {
		return a.Path == b.Path && a.Type == b.Type && a.dataVersion == b.dataVersion
	}) {
		t.Fatalf("unexpected handoff %v", got)
	}
	inv.track(older)
	if len(inv.remaining([]EventInfo{older})) != 1 {
		t.Error("an unsuccessful transfer consumed its notification")
	}
}

func TestMirrorWriteInventorySnapshot(t *testing.T) {
	const payload = "not the old length"
	const vid = "8fca998d-de90-481d-93f1-cb480aa95543"
	now := time.Unix(1700000000, 123000000).UTC()
	for _, tc := range []struct {
		name, dst string
		oldSize   int64
	}{
		{"zero to nonempty", "receiver", 0},
		{"longer stream", "receiver", 3},
		{"shorter stream", "receiver", 64},
		{"pinned copy", "sender", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/source/object" && (r.Method == "GET" || r.Method == "HEAD"):
					w.Header().Set("Last-Modified", now.Format(http.TimeFormat))
					w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
					w.Header().Set("X-Amz-Meta-Color", "blue")
					w.Header().Set("X-Amz-Version-Id", vid)
					w.Header().Set("ETag", "\"abcd\"")
					if r.Method == "GET" {
						io.WriteString(w, payload)
					}
				case r.URL.Path == "/target/object" && r.Method == "PUT":
					writes.Add(1)
					if r.Header.Get(activeActiveSourceModTimeKey) != now.Format(time.RFC3339Nano) || r.Header.Get("X-Amz-Meta-Color") != "blue" {
						t.Error("payload, mtime and metadata came from different versions")
					}
					if tc.dst == "sender" {
						if !strings.HasSuffix(r.Header.Get("X-Amz-Copy-Source"), "source/object?versionId="+vid) {
							t.Error("server-side copy was not pinned to the inspected version")
						}
						io.WriteString(w, "<CopyObjectResult><LastModified>2026-12-13T00:00:00Z</LastModified><ETag>ab</ETag></CopyObjectResult>")
					} else {
						data, err := io.ReadAll(r.Body)
						if err != nil || !bytes.Contains(data, []byte(payload)) {
							t.Errorf("stream truncated to previous size %d, error %v", tc.oldSize, err)
						}
						w.Header().Set("ETag", "\"abcd\"")
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			for _, alias := range []string{"sender", "receiver"} {
				t.Setenv("MC_HOST_"+alias, "http://access:secret@"+strings.TrimPrefix(srv.URL, "http://"))
			}
			t.Setenv("MC_REGION", "us-east-1")
			var inv mirrorInventory
			path := srv.URL + "/source/object"
			inv.track(EventInfo{Path: path, Type: notification.ObjectCreatedPut, mirrorReplay: "local", dataVersion: vid, objectTime: now})
			w := &mirrorWrite{inventory: &inv}
			u := URLs{
				SourceAlias: "sender", TargetAlias: tc.dst,
				SourceContent: &ClientContent{URL: *newClientURL(path), Time: now.Add(-time.Hour), Size: tc.oldSize, Metadata: map[string]string{"X-Amz-Meta-Color": "red"}, UserMetadata: map[string]string{}},
				TargetContent: &ClientContent{URL: *newClientURL(srv.URL + "/target/object"), Metadata: map[string]string{activeActiveSourceModTimeKey: "stale"}},
			}
			got := uploadSourceToTargetURL(t.Context(), uploadSourceToTargetURLOpts{urls: u, mirrorReplay: w, preserve: true})
			if got.Error != nil || writes.Load() != 1 || w.receipt == nil || w.receipt != inv.lookup(path, vid) || w.receipt.copied.Load() {
				t.Fatalf("unexpected inventory result %v, writes %d", got.Error, writes.Load())
			}
		})
	}
}

func TestMirrorWriteHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mj := &mirrorJob{
			opts:       mirrorOptions{activeActive: true},
			sourceRoot: *newClientURL("https://silo.test/source"),
			targetRoot: *newClientURL("https://silo.test/target"),
			watchReady: make(chan struct{}),
			watcher:    NewWatcher(time.Now()),
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); mj.watchMirror(ctx) }()
		e := EventInfo{Path: "https://silo.test/source/key", dataVersion: "v1", mirrorReplay: "local", objectTime: time.Now()}
		mj.watcher.Events() <- []EventInfo{e, e}
		synctest.Wait()
		r := mj.startup.lookup(e.Path, e.dataVersion)
		if r == nil || r.copied.Load() {
			t.Fatal("unexpected initial receipt")
		}
		r.copied.Store(true)
		close(mj.watchReady)
		synctest.Wait()
		if mj.startup.lookup(e.Path, e.dataVersion) != nil {
			t.Fatal("retained startup state")
		}
		cancel()
		<-done
	})
}

func testMirrorWriteClient(t *testing.T, url string, tr http.RoundTripper) *S3Client {
	t.Helper()
	t.Setenv("MC_REGION", "region")
	c, err := newFactory()(&Config{HostURL: url + "/archive/a", Region: "region", AccessKey: "access", SecretKey: "secret", SessionToken: "temporary", Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	return c.(*S3Client)
}

func TestMirrorWriteCapability(t *testing.T) {
	for _, tc := range []struct {
		status int
		marker string
		ok     bool
	}{
		{200, mirrorReplayActive, true}, {200, "", false}, {200, "aa-v2", false}, {403, mirrorReplayActive, false},
	} {
		var n int
		tr := perfRoundTrip(func(r *http.Request) (*http.Response, error) {
			n++
			if r.Method != "HEAD" || r.URL.Path != "/archive/" || r.Header.Get("X-Silo-Mirror-Write") != "probe" || !strings.Contains(r.Header.Get("Authorization"), "x-silo-mirror-write") || r.Header.Get(mirrorReplayHeader) != "" {
				t.Error("expected a signed non-mutating bucket probe")
			}
			h := http.Header{}
			h.Set("X-Silo-Mirror-Write", tc.marker)
			return &http.Response{StatusCode: tc.status, Header: h, Body: http.NoBody}, nil
		})
		c := testMirrorWriteClient(t, "https://silo.test", tr)
		api, err := c.writeAPI(t.Context(), "archive", nil)
		if err != nil || api != c.api || n != 0 {
			t.Fatal("affected an ordinary request")
		}
		if err := c.checkMirrorWriteOrigin(t.Context()); (err == nil) != tc.ok || n != 1 {
			t.Errorf("status %d marker %q: requests %d, error %v", tc.status, tc.marker, n, err)
		}
	}
}

func TestMirrorWriteSignedRequests(t *testing.T) {
	for _, tc := range []struct {
		method, query, data string
		origin, commit      bool
	}{
		{"HEAD", "", "", false, false},
		{"GET", "?versionId=old", "", false, false},
		{"PUT", "", "bytes", true, true},
		{"POST", "?uploads", "", true, false},
		{"PUT", "?partNumber=1&uploadId=id", "part", false, false},
		{"POST", "?uploadId=id", "<CompleteMultipartUpload/>", true, true},
		{"DELETE", "?uploadId=id", "", false, false},
	} {
		t.Run(tc.method+tc.query, func(t *testing.T) {
			w := &mirrorWrite{}
			n := 0
			tr := perfRoundTrip(func(r *http.Request) (*http.Response, error) {
				n++
				sig := r.Header.Get("Authorization")
				if (r.Header.Get(mirrorReplayHeader) == mirrorReplayActive) != tc.origin ||
					strings.Contains(sig, mirrorReplayHeader) != tc.origin || !strings.Contains(sig, "/region/s3/aws4_request") ||
					r.Header.Get("X-Amz-Security-Token") != "temporary" || w.commitSent.Load() != tc.commit {
					t.Error("incorrect signing, temporary credentials or replay scope")
				}
				if r.Body != nil {
					defer r.Body.Close()
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != tc.data {
						t.Errorf("body %q, error %v", body, err)
					}
				}
				if tc.data != "" && tc.method == "POST" && r.Header.Get("X-Amz-Content-Sha256") != fmt.Sprintf("%x", sha256.Sum256([]byte(tc.data))) {
					t.Error("incorrect signed completion digest")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			})
			c := testMirrorWriteClient(t, "https://silo.test", tr)
			req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://silo.test/archive/a"+tc.query, strings.NewReader(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := (mirrorWriteTransport{client: c, region: "region", write: w}).RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if n != 1 || req.Header.Get(mirrorReplayHeader) != "" || req.Header.Get("Authorization") != "" {
				t.Fatal("unexpected retry or mutation")
			}
		})
	}
}

func TestMirrorWriteCopyCommit(t *testing.T) {
	const ok = "<CopyObjectResult><LastModified>2026-12-13T00:00:00Z</LastModified><ETag>ab</ETag></CopyObjectResult>"
	for _, tc := range []struct {
		name    string
		status  int
		xml     string
		success bool
	}{
		{"copy", 200, ok, true},
		{"embedded error", 200, "<Error><Code>InternalError</Code><Message>late failure</Message></Error>", false},
		{"redirect", 307, "<Error><Code>TemporaryRedirect</Code></Error>", false},
		{"temporary failure", 503, "<Error><Code>SlowDown</Code></Error>", false},
		{"lost response", 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				sig := r.Header.Get("Authorization")
				if r.Method != "PUT" || r.URL.Path != "/archive/key" || r.Header.Get(mirrorReplayHeader) != mirrorReplayActive || r.Header.Get("X-Amz-Copy-Source") == "" ||
					!strings.Contains(sig, mirrorReplayHeader) || !strings.Contains(sig, "x-amz-copy-source") || r.Header.Get("X-Amz-Security-Token") != "temporary" {
					t.Error("expected an authenticated copy and signed origin")
				}
				if tc.status == 0 {
					conn, _, err := http.NewResponseController(rw).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				if tc.status == 307 {
					rw.Header().Set("Location", "/archive/redirect")
				}
				rw.WriteHeader(tc.status)
				io.WriteString(rw, tc.xml)
			}))
			defer srv.Close()
			c := testMirrorWriteClient(t, srv.URL, nil)
			var w mirrorWrite
			api, err := c.writeAPI(t.Context(), "archive", &w)
			if err != nil {
				t.Fatal(err)
			}
			_, err = api.CopyObject(t.Context(), minio.CopyDestOptions{Bucket: "archive", Object: "key"}, minio.CopySrcOptions{Bucket: "source", Object: "key"})
			if (err == nil) != tc.success || hits.Load() != 1 || !w.commitSent.Load() {
				t.Fatalf("copies %d, committed %v, error %v", hits.Load(), w.commitSent.Load(), err)
			}
		})
	}
}

func TestMirrorWriteRejectBeforeSending(t *testing.T) {
	tr := perfRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected network request")
		return nil, errors.New("unreachable")
	})
	c := testMirrorWriteClient(t, "https://silo.test", tr)
	for _, tc := range []struct{ method, query, auth string }{
		{"DELETE", "", ""}, {"PUT", "?tagging", ""}, {"PUT", "", "existing"}, {"POST", "?uploadId=id", ""},
	} {
		body := &perfTrackedBody{ReadCloser: io.NopCloser(bytes.NewReader([]byte("x")))}
		req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://silo.test/archive/a"+tc.query, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", tc.auth)
		req.ContentLength = 2
		w := &mirrorWrite{}
		resp, err := (mirrorWriteTransport{client: c, region: "region", write: w}).RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !body.closed || w.commitSent.Load() {
			t.Errorf("%s%s, error %v, closed %v, dispatched %v", tc.method, tc.query, err, body.closed, w.commitSent.Load())
		}
	}
}
