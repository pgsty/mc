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

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorSitePreflight(t *testing.T) {
	// The supported endpoint has an immediately actionable bucket.
	// Neither creation nor removal may escape before the other probe.
	for i, tc := range []struct {
		missingSource bool
		marker        string
		status        int
	}{
		{true, "", 200}, {false, "", 200}, {true, "future", 200}, {false, mirrorReplayActive, 403},
	} {
		site := func(name string, missing bool) *mirrorSite {
			tr := perfRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != "/" || r.URL.RawQuery != "" || r.Header.Get(mirrorBucketHeader) != "probe" || r.Header.Get(mirrorReplayHeader) != "" {
					t.Errorf("unexpected inventory request: %s %s", r.Method, r.URL.Path)
				}
				h := http.Header{}
				h.Set(mirrorBucketHeader, mirrorReplayActive)
				status := 200
				body := "<ListAllMyBucketsResult><Buckets><Bucket><Name>archive</Name></Bucket></Buckets></ListAllMyBucketsResult>"
				if missing {
					status = tc.status
					h.Set(mirrorBucketHeader, tc.marker)
					body = "<ListAllMyBucketsResult/>"
					if status != 200 {
						body = "<Error><Code>AccessDenied</Code></Error>"
					}
				}
				return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			return &mirrorSite{Client: testMirrorWriteClient(t, fmt.Sprintf("https://%s-%d.test", name, i), tr)}
		}
		src, dst := site("src", tc.missingSource), site("dst", !tc.missingSource)
		seen := false
		for d := range bucketDifference(t.Context(), src, dst, mirrorOptions{isRemove: true}) {
			if d.Error == nil || errors.Is(d.Error.ToGoError(), errMirrorBucketOrigin) != (tc.status == 200) {
				t.Errorf("case %d: unexpected difference or error: %v", i, d.Error)
			}
			seen = true
		}
		if !seen {
			t.Errorf("case %d: missing failure", i)
		}
	}
}

func TestMirrorSiteSignedBuckets(t *testing.T) {
	var requests []string
	tr := perfRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		h := http.Header{}
		status := 200
		var body io.ReadCloser = http.NoBody
		switch r.Method {
		case "GET":
			if r.Header.Get(mirrorReplayHeader) != "" {
				t.Error("list marked as a replay")
			}
			if r.Header.Get(mirrorBucketHeader) == "probe" {
				h.Set(mirrorBucketHeader, mirrorReplayActive)
				h.Set("X-Amz-Bucket-Region", "region")
			}
			body = io.NopCloser(strings.NewReader("<ListAllMyBucketsResult/>"))
		case "PUT", "DELETE":
			auth := r.Header.Get("Authorization")
			if r.Header.Get(mirrorReplayHeader) != mirrorReplayActive || !strings.Contains(auth, mirrorReplayHeader) ||
				!strings.Contains(auth, "/region/s3/") || r.Header.Get("X-Amz-Security-Token") != "temporary" ||
				r.Header.Get(mirrorBucketHeader) != "" || r.URL.RawQuery != "" {
				t.Error("missing signed bucket replay or leaked probe")
			}
			if r.Method == "PUT" {
				b, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(b), "<LocationConstraint>region</LocationConstraint>") ||
					r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled") != "true" {
					t.Error("lost region or object lock")
				}
			} else {
				status = 204
			}
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
		return &http.Response{StatusCode: status, Header: h, Body: body}, nil
	})
	c := testMirrorWriteClient(t, "https://bucket-replay.test", tr)
	s := &mirrorSite{Client: c}
	if _, err := s.ListBuckets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.create(t.Context(), "archive", "region", true); err != nil {
		t.Fatal(err)
	}
	if err := s.remove(t.Context(), "archive", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListBuckets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(requests, ",") != "GET /,PUT /archive/,DELETE /archive/,GET /" {
		t.Fatal(requests)
	}
}

type testMirrorLockBucket struct {
	Client
	current     mirrorBucketLock
	err         *probe.Error
	reads, sets int
}

func (b *testMirrorLockBucket) GetObjectLockConfig(context.Context) (string, minio.RetentionMode, uint64, minio.ValidityUnit, *probe.Error) {
	b.reads++
	if b.err != nil {
		return "", "", 0, "", b.err
	}
	if !b.current.enabled {
		return "", "", 0, "", probe.NewError(minio.ErrorResponse{Code: "ObjectLockConfigurationNotFoundError"})
	}
	return "Enabled", b.current.mode, b.current.validity, b.current.unit, nil
}

func (b *testMirrorLockBucket) SetObjectLockConfig(_ context.Context, m minio.RetentionMode, n uint64, unit minio.ValidityUnit) *probe.Error {
	b.sets++
	if b.err == nil {
		b.current = mirrorBucketLock{true, m, n, unit}
	}
	return b.err
}

func TestMirrorBucketLockConfig(t *testing.T) {
	locked := mirrorBucketLock{enabled: true}
	rule := mirrorBucketLock{true, minio.Compliance, 1, minio.Days}
	denied := probe.NewError(minio.ErrorResponse{Code: "AccessDenied"})
	unlocked := mirrorBucketLock{}
	for _, tc := range []struct {
		name        string
		from, to    mirrorBucketLock
		existing    bool
		err         *probe.Error
		wantErr     bool
		reads, sets int
	}{
		{"ordinary", unlocked, unlocked, false, nil, false, 0, 0},
		{"ordinary to existing", unlocked, unlocked, true, nil, false, 1, 0},
		{"target retention", unlocked, rule, true, nil, false, 1, 0},
		{"target unreadable", unlocked, rule, true, denied, true, 1, 0},
		{"new locked", locked, locked, false, nil, false, 0, 0},
		{"new rule", rule, locked, false, nil, false, 0, 1},
		{"cannot apply", rule, locked, false, denied, true, 0, 1},
		{"no downgrade", locked, rule, true, nil, false, 1, 0},
		{"existing match", rule, rule, true, nil, false, 1, 0},
		{"unprotected", locked, unlocked, true, nil, true, 1, 0},
		{"incomplete setup", rule, locked, true, nil, true, 1, 0},
		{"different retention", rule, mirrorBucketLock{true, minio.Governance, 1, minio.Days}, true, nil, true, 1, 0},
		{"cannot read", rule, rule, true, denied, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := &testMirrorLockBucket{current: tc.to, err: tc.err}
			actual, err := tc.from.ensure(t.Context(), dst, tc.existing)
			if (err != nil) != tc.wantErr || dst.reads != tc.reads || dst.sets != tc.sets {
				t.Fatalf("error %v, reads %d, sets %d", err, dst.reads, dst.sets)
			}
			want := tc.to
			if !tc.wantErr && tc.sets > 0 {
				want = tc.from
			}
			if !tc.wantErr && actual != want {
				t.Fatalf("effective protection %+v, want %+v", actual, want)
			}
			if dst.current != want {
				t.Fatalf("got protection %+v, want %+v", dst.current, want)
			}
		})
	}
	for _, invalid := range []mirrorBucketLock{{true, minio.Compliance, 0, minio.Days}, {true, "", 1, minio.Days}, {true, "unknown", 1, minio.Days}, {true, minio.Governance, 1, ""}} {
		if _, err := readMirrorBucketLock(t.Context(), &testMirrorLockBucket{current: invalid}); err == nil {
			t.Errorf("accepted incomplete rule %+v", invalid)
		}
	}
	for _, code := range []string{"AccessDenied", "NoSuchBucket", "InternalError", "ObjectLockConfigurationNotFoundError", "NoSuchObjectLockConfiguration"} {
		_, err := readMirrorBucketLock(t.Context(), &testMirrorLockBucket{err: probe.NewError(minio.ErrorResponse{Code: code})})
		if (err == nil) != (code == "ObjectLockConfigurationNotFoundError" || code == "NoSuchObjectLockConfiguration") {
			t.Errorf("%s: unexpected error handling %v", code, err)
		}
	}
}

func TestMirrorBucketLockBarrier(t *testing.T) {
	j := &mirrorJob{bucketStates: map[string]mirrorBucketState{"archive": {blocked: true}, "locked": {md5: true}}}
	if j.bucketState("/archive-suffix/file").blocked || j.bucketState("/locked/file").blocked || !j.bucketState("/locked/file").md5 {
		t.Fatal("leaked bucket settings")
	}
	u := URLs{SourceContent: &ClientContent{}, TargetContent: &ClientContent{URL: ClientURL{Type: objectStorage, Path: "/archive/file"}}}
	for _, result := range []URLs{j.doMirror(t.Context(), u, EventInfo{}, "", nil), j.doRemove(t.Context(), u, EventInfo{}, "archive/file"), j.doMirrorWatch(t.Context(), nil, u, EventInfo{})} {
		if result.Error == nil || !errors.Is(result.Error.ToGoError(), errMirrorBucketLock) {
			t.Fatalf("bucket setup failure did not block work: %v", result.Error)
		}
	}
}

func TestMirrorBucketRecreated(t *testing.T) {
	for _, invalid := range []string{"", ".", "..", "/", "/b", "a/b", "b/"} {
		if validMirrorBucketKey(invalid) {
			t.Errorf("accepted bucket %q", invalid)
		}
	}
	if !validMirrorBucketKey("test.example") {
		t.Fatal("rejected valid bucket")
	}
	j := &mirrorJob{bucketStates: map[string]mirrorBucketState{"archive": {blocked: true}, "other": {blocked: true}}}
	rule := mirrorBucketLock{true, minio.Compliance, 1, minio.Days}
	j.bucketReady("archive", rule)
	if got := j.bucketState("/archive/key"); got.blocked || !got.md5 {
		t.Fatalf("new protected bucket inherited old state %+v", got)
	}
	j.bucketReady("archive", mirrorBucketLock{})
	if _, ok := j.bucketStates["archive"]; ok {
		t.Fatal("an ordinary bucket inherited default retention")
	}
	j.opts.checksum = minio.ChecksumSHA256
	j.bucketReady("archive", rule)
	if j.bucketState("/archive/key").md5 || !j.bucketState("/other/key").blocked {
		t.Fatal("overrode explicit checksum or unblocked the wrong bucket")
	}
}

func TestMirrorLiveDefaultRetention(t *testing.T) {
	// Both sites were locked without a default during the bucket pass.
	// The source gained a rule before the first live object arrived.
	old := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Cleanup(func() { loadMcConfig = old })
	t.Setenv("MC_REGION", "us-east-1")

	var unexpected atomic.Int32
	endpoint := func(alias, rule string) *ClientContent {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || strings.TrimSuffix(r.URL.Path, "/") != "/archive" || !r.URL.Query().Has("object-lock") {
				unexpected.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled>%s</ObjectLockConfiguration>", rule)
		}))
		t.Cleanup(server.Close)
		t.Setenv("MC_HOST_"+alias, "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
		return &ClientContent{URL: *newClientURL(server.URL + "/archive/key")}
	}
	u := URLs{
		SourceAlias: "fromsite", TargetAlias: "tosite",
		SourceContent: endpoint("fromsite", "<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>2</Days></DefaultRetention></Rule>"),
		TargetContent: endpoint("tosite", ""),
	}
	parallel := newParallelManager(make(chan URLs, 1), 1)
	status := NewQuietStatus(parallel)
	defer status.(*QuietStatus).Stat()
	job := &mirrorJob{
		sourceURL: u.SourceAlias, targetURL: u.TargetAlias, status: status,
		opts:         mirrorOptions{isWatch: true, isSummary: true, preserveBuckets: true},
		bucketStates: make(map[string]mirrorBucketState),
	}
	job.bucketReady("archive", mirrorBucketLock{enabled: true})
	out := job.doMirror(t.Context(), u, EventInfo{Type: notification.ObjectCreatedPut}, "/archive/key", nil)
	if out.Error == nil || !strings.Contains(out.Error.ToGoError().Error(), "different default retention") || unexpected.Load() != 0 {
		t.Fatalf("live copy after retention change: error=%v unexpected requests=%d", out.Error, unexpected.Load())
	}
}
