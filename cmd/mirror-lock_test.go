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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorLockEvent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retention  bool
		wantWrites int32
		fail       bool
	}{
		{"hold", false, 1, false},
		{"same hold", false, 0, false},
		{"hidden hold", false, 0, false},
		{"denied target hold", false, 0, true},
		{"same retention", true, 0, false},
		{"hidden retention", true, 0, false},
		{"clear", true, 1, false},
		{"both clear", true, 0, false},
		{"denied target retention", true, 0, true},
		{"invalid target retention", true, 0, true},
		{"retention", true, 1, false},
		{"stale", false, 0, false},
		{"unversioned event", false, 0, true},
		{"different content", false, 0, true},
		{"no target version", true, 0, true},
		{"denied", true, 0, true},
		{"dry run", false, 0, false},
		{"local", false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			field, kind := "legal-hold", notification.ObjectCreatedPutLegalHold
			if tc.retention {
				field, kind = "retention", notification.ObjectCreatedPutRetention
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				src := r.URL.Path == "/source/item"
				if tc.name == "local" || !src && r.URL.Path != "/target/item" {
					t.Errorf("unexpected lock request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch {
				case r.Method == http.MethodHead:
					w.Header().Set("Content-Length", "5")
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("ETag", `"01234567890123456789012345678901"`)
					if src {
						w.Header().Set("X-Amz-Version-Id", "current")
					} else if tc.name != "no target version" {
						w.Header().Set("X-Amz-Version-Id", "destination")
						switch tc.name {
						case "same hold":
							w.Header().Set(AmzObjectLockLegalHold, "ON")
						case "same retention":
							w.Header().Set(AmzObjectLockMode, "GOVERNANCE")
							w.Header().Set(AmzObjectLockRetainUntilDate, "2039-01-01T00:00:00.000Z")
						case "different content":
							w.Header().Set("ETag", `"11234567890123456789012345678901"`)
						}
					}
				case r.Method == http.MethodGet && q.Has(field):
					if src && q.Get("versionId") != "current" || !src && q.Get("versionId") != "destination" {
						t.Errorf("unpinned lock read %s", r.URL)
					}
					if !src && strings.HasPrefix(tc.name, "same ") {
						t.Errorf("unnecessary policy request %s", r.URL)
					}
					switch {
					case tc.name == "denied" || !src && strings.HasPrefix(tc.name, "denied target"):
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
					case tc.name == "both clear" || src && tc.name == "clear" || !src && (tc.name == "hold" || tc.name == "retention" || tc.name == "dry run" || tc.name == "different content"):
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, "<Error><Code>NoSuchObjectLockConfiguration</Code></Error>")
					case !src && tc.name == "invalid target retention":
						_, _ = io.WriteString(w, "<Retention/>")
					case tc.retention:
						_, _ = io.WriteString(w, "<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2039-01-01T00:00:00Z</RetainUntilDate></Retention>")
					default:
						_, _ = io.WriteString(w, "<LegalHold><Status>ON</Status></LegalHold>")
					}
				case r.Method == http.MethodPut && !src && q.Has(field) && q.Get("versionId") == "destination":
					writes.Add(1)
					body, err := io.ReadAll(r.Body)
					want := "<Status>ON</Status>"
					if tc.name == "clear" {
						want = "</Retention>"
						if strings.Contains(string(body), "<Mode>") || strings.Contains(string(body), "<RetainUntilDate>") {
							t.Errorf("non-empty clear %q", body)
						}
					} else if tc.retention {
						want = "<Mode>GOVERNANCE</Mode>"
					}
					if err != nil || !strings.Contains(string(body), want) || r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
						t.Errorf("unexpected %s update %q, err %v", field, body, err)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			withRegionTestAliases(t, server.URL, map[string]string{"b4": "us-east-1"}, "us-east-1", "")
			job := &mirrorJob{opts: mirrorOptions{isSummary: true, isFake: tc.name == "dry run"}}
			urls := URLs{
				SourceAlias: "b4", SourceContent: &ClientContent{URL: *newClientURL(server.URL + "/source/item")},
				TargetAlias: "b4", TargetContent: &ClientContent{URL: *newClientURL(server.URL + "/target/item")},
			}
			if tc.name == "local" {
				urls.TargetAlias = ""
				urls.TargetContent.URL = *newClientURL(t.TempDir())
			}
			ev := EventInfo{VersionID: "current", Type: kind}
			switch tc.name {
			case "stale":
				ev.VersionID = "previous"
			case "unversioned event":
				ev.VersionID = ""
			}
			got := job.doMirrorWatch(t.Context(), nil, urls, ev)
			if (got.Error != nil) != tc.fail || writes.Load() != tc.wantWrites {
				t.Fatalf("error=%v writes=%d", got.Error, writes.Load())
			}
		})
	}
}

func TestMirrorLockObjectIdentity(t *testing.T) {
	a := mirrorObject{ClientContent: &ClientContent{ETag: "2f5d8070fbeb37fcc3432b8c04914dfc", Size: 12}}
	b := mirrorObject{ClientContent: &ClientContent{ETag: "64030200fe0abe05aef905d395579577-1", Size: 12}}
	if verifyMirrorObjects(t.Context(), a, b) != nil || verifyMirrorObjects(t.Context(), b, a) != nil {
		t.Fatal("single PUT and one-part upload of the same content did not match")
	}
	b.ETag = fmt.Sprintf("%032x-1", 1)
	if verifyMirrorObjects(t.Context(), a, b) == nil {
		t.Fatal("different multipart ETags matched")
	}
	a.Checksum, b.Checksum = map[string]string{"SHA256": "digest"}, map[string]string{"SHA256": "digest"}
	if verifyMirrorObjects(t.Context(), a, b) != nil {
		t.Fatal("same SHA-256 did not match")
	}
	b.Size++
	if verifyMirrorObjects(t.Context(), a, b) == nil {
		t.Fatal("different sizes matched")
	}
}

func TestMirrorLockMultipartEvent(t *testing.T) {
	const (
		plain = "ab56b4d92b40713acc5af89985d4b786" // MD5 of abcde
		one   = "d4600bfd5be6d65a1d7158b29d2908db-1"
		two   = "01234567890123456789012345678901-2"
		four  = "23456789012345678901234567890123-4"
	)
	for _, tc := range []struct {
		name, sourceTag, destTag string
		reads, writes            int32
	}{
		{"server copy", two, plain, 1, 1},
		{"hex case", strings.ToUpper(plain), plain, 0, 1},
		{"stream", plain, two, 1, 1},
		{"one part", four, one, 1, 1},
		{"different layouts", four, two, 2, 1},
		{"different payload", two, plain, 1, 0},
		{"different multipart", four, two, 2, 0},
		{"wrong version", two, plain, 1, 0},
		{"truncated", four, two, 2, 0},
		{"denied", two, plain, 1, 0},
		{"encrypted", plain, "fbc249e49c68a71c13165cfaa92bd04d", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				source := r.URL.Path == "/source/object"
				tag, version := tc.destTag, "dest-id"
				if source {
					tag, version = tc.sourceTag, "source-id"
				} else if r.URL.Path != "/dest/object" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				if r.Method != http.MethodHead && q.Get("versionId") != version {
					t.Errorf("unpinned %s %s", r.Method, r.URL)
				}
				switch {
				case r.Method == http.MethodGet && !source && q.Has("legal-hold"):
					_, _ = io.WriteString(w, "<LegalHold><Status>OFF</Status></LegalHold>")
				case r.Method == http.MethodGet && source && q.Has("legal-hold"):
					_, _ = io.WriteString(w, "<LegalHold><Status>ON</Status></LegalHold>")
				case r.Method == http.MethodHead || r.Method == http.MethodGet:
					w.Header().Set("ETag", fmt.Sprintf("%q", tag))
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "5")
					w.Header().Set("X-Amz-Version-Id", version)
					if tc.name == "encrypted" {
						w.Header().Set("X-Amz-Server-Side-Encryption", "aws:kms")
					}
					if r.Method == http.MethodHead {
						return
					}
					reads.Add(1)
					if source {
						switch tc.name {
						case "different payload", "different multipart":
							_, _ = io.WriteString(w, "abcdF")
							return
						case "wrong version":
							w.Header().Set("X-Amz-Version-Id", "unexpected")
						case "truncated":
							_, _ = io.WriteString(w, "abcd")
							return
						case "denied":
							w.Header().Del("Content-Length")
							w.WriteHeader(http.StatusForbidden)
							_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
							return
						}
					}
					_, _ = io.WriteString(w, "abcde")
				case r.Method == http.MethodPut && !source && q.Has("legal-hold"):
					writes.Add(1)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			withRegionTestAliases(t, server.URL, map[string]string{"b4": "us-east-1"}, "us-east-1", "")
			job := &mirrorJob{opts: mirrorOptions{isSummary: true}}
			urls := URLs{
				SourceAlias: "b4", SourceContent: &ClientContent{URL: *newClientURL(server.URL + "/source/object")},
				TargetAlias: "b4", TargetContent: &ClientContent{URL: *newClientURL(server.URL + "/dest/object")},
			}
			ev := EventInfo{Type: notification.ObjectCreatedPutLegalHold, VersionID: "source-id"}
			got := job.doMirrorWatch(t.Context(), nil, urls, ev)
			if (got.Error == nil) != (tc.writes > 0) || reads.Load() != tc.reads || writes.Load() != tc.writes {
				t.Fatalf("error=%v reads=%d writes=%d", got.Error, reads.Load(), writes.Load())
			}
		})
	}
}

// A replica marker only describes the data. Subsequent lock changes must
// reach the version checks, and no such event can affect a local path.
func TestMirrorLockWatchRouting(t *testing.T) {
	const endpoint = "http://127.0.0.1:1"
	withRegionTestAliases(t, endpoint, map[string]string{"b4": "us-east-1"}, "us-east-1", "")
	for _, local := range []bool{false, true} {
		target := "b4/target/"
		if local {
			target = t.TempDir()
		}
		_, expanded, _ := mustExpandAlias(target)
		results := make(chan URLs, 3)
		job := &mirrorJob{
			sourceURL: "b4/source/", targetURL: target,
			sourceRoot: *newClientURL(endpoint + "/source/"), targetRoot: *newClientURL(expanded),
			opts:       mirrorOptions{activeActive: !local, isSummary: true},
			parallel:   newParallelManager(results, 1),
			watchNames: &mirrorNames{blocked: map[string]error{"item": fmt.Errorf("protected local name")}},
		}
		// Missing version IDs are rejected before any request.
		var batch []EventInfo
		for _, kind := range []notification.EventType{notification.ObjectCreatedPut, notification.ObjectCreatedPutLegalHold, notification.ObjectCreatedPutRetention} {
			batch = append(batch, EventInfo{Type: kind, Path: endpoint + "/source/item", UserMetadata: map[string]string{activeActiveSourceModTimeKey: "2026-01-01T00:00:00Z"}})
		}
		job.parallel.startWorkers()
		job.watchMirrorEvents(t.Context(), batch)
		job.parallel.stopAndWait()
		want, reason := 2, "missing source version ID"
		if local {
			want, reason = 1, "protected local name"
		}
		if len(results) != want {
			t.Fatalf("local=%t: queued %d events, want %d", local, len(results), want)
		}
		for range want {
			got := <-results
			if got.Error == nil || !strings.Contains(got.Error.ToGoError().Error(), reason) {
				t.Errorf("local=%t: unexpected task: %v", local, got.Error)
			}
		}
	}
}

func TestMirrorLockPreviewMessage(t *testing.T) {
	for _, action := range []string{"retention", "legal-hold"} {
		msg := mirrorMessage{Action: action, DryRun: true, Target: "dst/archive/item"}
		if got := msg.String(); !strings.Contains(got, "DRYRUN: Updating "+action+" on ") || !strings.Contains(got, msg.Target) {
			t.Errorf("unexpected preview %q", got)
		}
	}
}
