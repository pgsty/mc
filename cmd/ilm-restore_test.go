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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/cli"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
)

func TestILMRestoreMissingObject(t *testing.T) {
	var posts, heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/bucket/absent" && r.URL.Query().Has("restore"):
			posts.Add(1)
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>")
		case r.Method == http.MethodHead:
			heads.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			fmt.Fprint(w, "<ListBucketResult/>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "ilm", "restore", "b4/bucket/absent")
	if r.exitCode != 1 || posts.Load() != 1 || heads.Load() != 0 ||
		!bytes.Contains(r.stdout, []byte("NoSuchKey")) || bytes.Count(r.stdout, []byte(`"status"`)) != 1 ||
		!bytes.Contains(r.stdout, []byte(`"status":"error"`)) {
		t.Fatalf("exit=%d posts=%d heads=%d stdout=%s stderr=%s", r.exitCode, posts.Load(), heads.Load(), r.stdout, r.stderr)
	}
}

func TestILMRestoreResults(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		args                     []string
		keys                     []string
		listError                bool
		wantPosts, wantHeads     []string
		wantErrors, wantRestored int
	}{
		{
			name: "chosen version", args: []string{"--vid", "old", "b4/bucket/key"},
			wantPosts: []string{"key@old"}, wantHeads: []string{"key@old"}, wantRestored: 1,
		},
		{
			name: "status denied", args: []string{"b4/bucket/denied"},
			wantPosts: []string{"denied"}, wantHeads: []string{"denied"}, wantErrors: 1,
		},
		{
			name: "missing restore header", args: []string{"b4/bucket/unrestored"},
			wantPosts: []string{"unrestored"}, wantHeads: []string{"unrestored"}, wantErrors: 1,
		},
		{name: "empty prefix", args: []string{"-r", "b4/bucket/"}},
		{name: "listing denied", args: []string{"-r", "b4/bucket/"}, listError: true, wantErrors: 1},
		{
			name: "late listing error", args: []string{"-r", "b4/bucket/"}, keys: []string{"ok"}, listError: true,
			wantPosts: []string{"ok"}, wantHeads: []string{"ok"}, wantErrors: 1, wantRestored: 1,
		},
		{
			name: "mixed", args: []string{"-r", "b4/bucket/"}, keys: []string{"a", "denied", "rejected", "z"},
			wantPosts: []string{"a", "denied", "rejected", "z"}, wantHeads: []string{"a", "denied", "z"},
			wantErrors: 2, wantRestored: 2,
		},
		{
			name: "all versions", args: []string{"-r", "--versions", "b4/bucket/"}, keys: []string{"key@v2", "key@v1", "other@v1"},
			wantPosts: []string{"key@v2", "key@v1", "other@v1"}, wantHeads: []string{"key@v2", "key@v1", "other@v1"}, wantRestored: 2,
		},
		{
			name: "partial versions", args: []string{"-r", "--versions", "b4/bucket/"},
			keys:       []string{"a@v2", "a@v1", "b@v2", "b@v1", "c@v1"},
			wantPosts:  []string{"a@v2", "a@v1", "b@v2", "b@v1", "c@v1"},
			wantHeads:  []string{"a@v2", "b@v2", "b@v1", "c@v1"},
			wantErrors: 2, wantRestored: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts, heads []string
			lastSent := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				key := strings.TrimPrefix(r.URL.Path, "/bucket/")
				if id := q.Get("versionId"); id != "" {
					key += "@" + id
				}
				switch {
				case r.Method == http.MethodGet && (q.Has("list-type") || q.Has("versions")):
					if tc.listError && (len(tc.keys) == 0 || q.Has("continuation-token")) {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>listing stopped</Message></Error>")
						return
					}
					if q.Has("versions") {
						fmt.Fprint(w, "<ListVersionsResult>")
						for _, obj := range tc.keys {
							key, version, _ := strings.Cut(obj, "@")
							fmt.Fprintf(w, "<Version><Key>%s</Key><VersionId>%s</VersionId></Version>", key, version)
						}
						fmt.Fprint(w, "</ListVersionsResult>")
						return
					}
					fmt.Fprint(w, "<ListBucketResult>")
					if tc.listError {
						fmt.Fprint(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>tail</NextContinuationToken>")
					}
					for _, key := range tc.keys {
						fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", key)
					}
					fmt.Fprint(w, "</ListBucketResult>")
				case r.Method == http.MethodPost && q.Has("restore"):
					mu.Lock()
					posts = append(posts, key)
					if len(posts) == len(tc.wantPosts) {
						close(lastSent)
					}
					mu.Unlock()
					if key == "rejected" || key == "a@v1" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>restore rejected</Message></Error>")
						return
					}
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodHead:
					mu.Lock()
					heads = append(heads, key)
					mu.Unlock()
					// A slow first restore must not hold up the other requests.
					if key == "a" {
						select {
						case <-lastSent:
						case <-time.After(3 * time.Second):
							t.Error("waiting for the first restore blocked later requests")
						}
					}
					if key == "denied" || key == "b@v2" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "1")
					if key != "unrestored" {
						w.Header().Set("X-Amz-Restore", `ongoing-request="false"`)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			args := append([]string{"--json", "ilm", "restore"}, tc.args...)
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			server.Close()
			if !slices.Equal(posts, tc.wantPosts) || !slices.Equal(heads, tc.wantHeads) {
				t.Errorf("posted %q, polled %q, want %q and %q", posts, heads, tc.wantPosts, tc.wantHeads)
			}
			wantExit, wantStatus := 0, "success"
			if tc.wantErrors > 0 {
				wantExit, wantStatus = 1, "failure"
			}
			errors, summaries := 0, 0
			for line := range bytes.Lines(r.stdout) {
				var record struct {
					Status   string `json:"status"`
					Restored *int   `json:"restored"`
				}
				if err := json.Unmarshal(line, &record); err != nil {
					t.Fatalf("invalid JSON %q: %v", line, err)
				}
				if record.Status == "error" {
					errors++
					continue
				}
				summaries++
				if record.Status != wantStatus || record.Restored == nil || *record.Restored != tc.wantRestored {
					t.Errorf("unexpected summary: %s", line)
				}
			}
			if r.exitCode != wantExit || errors != tc.wantErrors || summaries > 1 || (summaries == 0 && (wantExit == 0 || tc.wantRestored > 0)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

type pendingRestoreClient struct{ *S3Client }

func (pendingRestoreClient) Stat(ctx context.Context, _ StatOptions) (*ClientContent, *probe.Error) {
	return &ClientContent{Restore: &minio.RestoreInfo{OngoingRestore: true}}, probe.NewError(ctx.Err())
}

func TestILMRestoreCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := pendingRestoreClient{&S3Client{targetURL: newClientURL("http://localhost/bucket/key")}}
		done := make(chan *probe.Error, 1)
		go func() {
			done <- waitRestoreObject(ctx, "b4", restoreTarget{client: client}, nil)
		}()
		synctest.Wait() // The first HEAD completed and the polling timer is pending.
		start := time.Now()
		cancel()
		if err := <-done; err == nil || !errors.Is(err.ToGoError(), context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("poll returned %v after %s", err, time.Since(start))
		}

		// A canceled listing can close silently without sending an error.
		out := captureCommandJSON(t, func() {
			err := showRestoreStatus(ctx, nil, nil)
			var exit cli.ExitCoder
			if !errors.As(err, &exit) || exit.ExitCode() != globalCancelExitStatus {
				t.Errorf("canceled restore returned %v", err)
			}
		})
		if !strings.Contains(out, `"status":"error"`) {
			t.Errorf("missing cancellation diagnostic: %s", out)
		}
	})
}
