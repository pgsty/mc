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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorDeleteOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, origin, agent, target string
		active, skip, fail          bool
	}{
		{"different aliases", "aa-v1", "proxy", "remote", true, true, false},
		{"local wins", "local", "mc-mirror:remote/aa-v1.x", "remote", true, false, false},
		{"unknown protocol", "aa-v2", "proxy", "remote", true, false, true},
		{"local target", "aa-v1", "proxy", "", true, false, false},
		{"one way cascade", "aa-v1", "mc-mirror:local/aa-v1.x", "third", false, false, false},
		{"one way cascade shared alias", "aa-v1", "mc-mirror:remote/aa-v1.x", "remote", false, false, false},
		{"one way reverse", "local", "mc-mirror:remote/x", "remote", false, true, false},
		{"old server", "", "SDK/v1 mc-mirror:local/aa-v1.x", "remote", true, true, false},
		{"old reverse", "", "SDK/v1 mc-mirror:remote/x", "remote", true, true, false},
		{"old cascade", "", "SDK/v1 mc-mirror:local/x", "remote", true, false, false},
		{"alias prefix", "", "mc-mirror:remote2/x", "remote", true, false, false},
		{"agent substring", "", "not-mc-mirror:remote/x", "remote", true, false, false},
		{"similar version", "", "mc-mirror:local/aa-v10.x", "remote", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := EventInfo{UserAgent: tc.agent, mirrorReplay: tc.origin}
			skip, err := e.skipMirrorDelete(tc.target, tc.active)
			if skip != tc.skip || (err != nil) != tc.fail {
				t.Fatalf("skip %t, err %v", skip, err)
			}
		})
	}
}

func TestMirrorReplayNotification(t *testing.T) {
	client := S3Client{targetURL: newClientURL("https://silo.test")}
	var record notification.Event
	record.EventName = string(notification.ObjectRemovedDeleteMarkerCreated)
	record.S3.Bucket.Name = "bucket"
	record.S3.Object.Key = "a%2Fb+%25"
	record.ResponseElements = map[string]string{"x-silo-mirror-replay": "aa-v1"}
	for _, tc := range []struct{ source, key, origin string }{
		{"minio:s3", "a%2Fb+%25", "aa-v1"},
		{"aws:s3", "a/b %", ""},
	} {
		record.EventSource = tc.source
		event := client.notificationToEventsInfo(notification.Info{Records: []notification.Event{record}})[0]
		if event.mirrorReplay != tc.origin || event.Path != "https://silo.test/bucket/"+tc.key {
			t.Fatalf("%s: path %q origin %q", tc.source, event.Path, event.mirrorReplay)
		}
	}
}

func TestMirrorReplayRequest(t *testing.T) {
	const object = "dir//中文 +%2F?#.txt"
	t.Setenv("MC_REGION", "my-region")
	for _, tc := range []struct {
		name          string
		status        int
		code          string
		removed, fail bool
	}{
		{"applied", 204, "", true, false},
		{"missing key", 404, "NoSuchKey", false, false},
		{"current marker", 412, "PreconditionFailed", false, false},
		{"non S3 error", 404, "", false, true},
		{"missing bucket", 404, "NoSuchBucket", false, true},
		{"old directory", 404, "NoSuchVersion", false, false},
		{"ordinary key", 404, "NoSuchVersion", false, true},
		{"oversize", 404, "NoSuchKey", false, true},
		{"wrong code", 412, "InvalidRequest", false, true},
		{"wrong status", 400, "PreconditionFailed", false, true},
		{"denied", 403, "AccessDenied", false, true},
		{"temporary error", 503, "SlowDown", false, true},
		{"redirect", 307, "TemporaryRedirect", false, true},
		{"unexpected success", 200, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := object
			if tc.name == "old directory" {
				key += "/"
			}
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Method != http.MethodDelete || r.URL.Path != "/archive/"+key || r.URL.RawQuery != "" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
				}
				auth := r.Header.Get("Authorization")
				if r.Header.Get("If-Match") != "*" || r.Header.Get("X-Silo-Mirror-Replay") != "aa-v1" ||
					r.Header.Get("X-Amz-Security-Token") != "temporary" ||
					!strings.Contains(auth, "/my-region/s3/aws4_request") ||
					!strings.Contains(auth, ";if-match;") || !strings.Contains(auth, ";x-silo-mirror-replay,") ||
					r.UserAgent() != "mc-mirror:here/aa-v1."+ReleaseTag {
					t.Error("missing conditional replay signature, session token or legacy agent")
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(tc.status)
				if tc.code != "" {
					fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tc.code)
					if tc.name == "oversize" {
						io.WriteString(w, strings.Repeat(" ", 64<<10))
					}
				}
			}))
			defer server.Close()
			cfg := &Config{HostURL: server.URL + "/archive/" + key, AccessKey: "access", SecretKey: "secret", SessionToken: "temporary"}
			c, perr := newFactory()(cfg)
			if perr != nil {
				t.Fatal(perr)
			}
			removed, err := c.(*S3Client).removeMirrorReplay(t.Context(), "mc-mirror:here")
			if hits.Load() != 1 || removed != tc.removed || (err != nil) != tc.fail {
				t.Fatalf("hits %d, removed %t, error %v", hits.Load(), removed, err)
			}
			if tc.status == 403 && !strings.Contains(err.Error(), "s3:ReplicateDelete") {
				t.Error("missing permission guidance")
			}
		})
	}
}

func TestMirrorReplayScope(t *testing.T) {
	t.Setenv("MC_REGION", "test")
	var hits int
	tr := perfRoundTrip(func(req *http.Request) (*http.Response, error) {
		hits++
		if req.Host != "archive.silo.test" || req.URL.Path != "/key" || req.URL.Host != "archive.silo.test" {
			t.Error("wrong virtual host or key")
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	cfg := Config{HostURL: "https://silo.test/archive/key", AccessKey: "access", SecretKey: "secret", Lookup: minio.BucketLookupDNS, Transport: tr}
	remove := func(ctx context.Context, config Config) error {
		c, err := newFactory()(&config)
		if err != nil {
			t.Fatal(err)
		}
		_, e := c.(*S3Client).removeMirrorReplay(ctx, "mc-mirror:here")
		return e
	}
	if err := remove(t.Context(), cfg); err != nil || hits != 1 {
		t.Fatalf("hits %d, error %v", hits, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := remove(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	before := hits
	noKey, legacy := cfg, cfg
	noKey.HostURL = "https://silo.test/archive/"
	legacy.Signature = "s3v2"
	if remove(t.Context(), noKey) == nil || remove(t.Context(), legacy) == nil || hits != before {
		t.Fatal("sent an empty-key or unsigned replay")
	}
}

func TestMirrorReplayCredentialCancellation(t *testing.T) {
	isolateCacheTestEnv(t)
	// The context must reach refresh too. This transport deliberately has
	// no independent timeout and must not issue a DELETE after cancellation.
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, true))
	defer cancel()
	var queries int
	tr := perfRoundTrip(func(req *http.Request) (*http.Response, error) {
		queries++
		if req.Method != http.MethodGet || req.URL.Host != "credentials.test" || req.Context().Value(key{}) != true {
			t.Error("lost mirror context or sent an unexpected request")
		}
		cancel()
		return nil, context.Canceled
	})
	t.Setenv("MC_STS_ENDPOINT_cacheA", "https://credentials.test")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "/test")
	c, err := newFactory()(&Config{Alias: "cacheA", Region: "region", HostURL: "https://silo.test/bucket/key", Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	_, e := c.(*S3Client).removeMirrorReplay(ctx, "mc-mirror:here")
	if queries != 1 || !errors.Is(e, context.Canceled) {
		t.Fatalf("requests %d, error %v", queries, e)
	}
}
