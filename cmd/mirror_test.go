// Copyright (c) 2026 PGSTY
// Copyright (c) 2026 Chen Shi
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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/notification"
	checkv1 "gopkg.in/check.v1"
)

func TestMirrorEmptyPath(t *testing.T) {
	// Without cgo, the macOS memory probe uses vm_stat. It is optional
	// for scheduling, including in a minimal job environment.
	src, dst := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "item"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "", []string{"PATH="}, "mirror", src, dst)
	if r.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "item")); err != nil || string(data) != "payload" {
		t.Fatalf("copied %q, err=%v", data, err)
	}
}

func TestMirrorDefersWorkersAndStatusUntilExecution(t *testing.T) {
	job := newMirrorJob("source", "target", mirrorOptions{maxWorkers: 1, isSummary: true})
	defer job.parallel.stopAndWait()
	if job.status != nil {
		t.Fatal("status accounting started before inventory")
	}
	if got := atomic.LoadUint32(&job.parallel.workersNum); got != 0 {
		t.Fatalf("workers before inventory: %d, want 0", got)
	}
	job.parallel.startWorkers()
	if got := atomic.LoadUint32(&job.parallel.workersNum); got != 1 {
		t.Fatalf("workers at execution: %d, want 1", got)
	}
}

func TestWatchDeliveryStopsWithoutReader(t *testing.T) {
	for _, stop := range []string{"subscription", "context"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				result := make(chan bool, 1)
				go func() { result <- sendWatchUpdate(ctx, done, make(chan []EventInfo), []EventInfo{{Path: "report"}}) }()
				synctest.Wait()
				if stop == "subscription" {
					close(done)
				} else {
					cancel()
				}
				if <-result {
					t.Fatal("delivered an event without a reader")
				}
			})
		})
	}
}

func TestMirrorInvalidDestinationStopsWatcher(t *testing.T) {
	target := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	job := newMirrorJob("source", target, mirrorOptions{isWatch: true})
	job.targetRoot = *newClientURL(target)
	subscription := &WatchObject{DoneChan: make(chan struct{})}
	job.watcher.o = append(job.watcher.o, subscription)
	if !job.mirror(t.Context()) {
		t.Fatal("expected a destination error")
	}
	select {
	case <-subscription.DoneChan:
	default:
		t.Fatal("subscription still active after destination error")
	}
}

func TestMirrorRemoveUserAgent(t *testing.T) {
	// All requests use the same endpoint and credentials. The target bucket
	// identifies the expected source tag independently of the received header.
	sources := map[string]string{"first": "east", "second": "west", "local": ""}
	var removes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app := filepath.Base(os.Args[0])
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/source/key":
			w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			alias, ok := sources[strings.Trim(r.URL.Path, "/")]
			if !ok {
				t.Errorf("unexpected delete bucket %s", r.URL.Path)
			}
			app = uaMirrorAppName
			if alias != "" {
				app += ":" + alias
			}
			removes.Add(1)
			io.WriteString(w, "<DeleteResult><Deleted><Key>key</Key></Deleted></DeleteResult>")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if ua := r.UserAgent(); !strings.HasSuffix(ua, " "+app+"/"+ReleaseTag) {
			t.Errorf("%s %s User-Agent = %q, want app %q", r.Method, r.URL.Path, ua, app)
		}
	}))
	defer server.Close()
	t.Setenv("MC_REGION", "us-east-1")
	t.Setenv("MC_HOST_b4", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
	ordinary, err := newClient("b4/source/key")
	if err != nil {
		t.Fatal(err)
	}
	head := func() {
		if _, err := ordinary.Stat(t.Context(), StatOptions{headOnly: true}); err != nil {
			t.Error(err)
		}
	}
	var workers sync.WaitGroup
	workers.Go(head)
	job := &mirrorJob{status: &QuietStatus{}}
	for bucket, alias := range sources {
		workers.Go(func() {
			target := newClientURL(server.URL + "/" + bucket + "/key")
			urls := URLs{SourceAlias: alias, TargetAlias: "b4", TargetContent: &ClientContent{URL: *target}}
			if result := job.doRemove(t.Context(), urls, EventInfo{}, "key"); result.Error != nil {
				t.Error(result.Error)
			}
		})
	}
	workers.Wait()
	head() // A removal must not retag an already cached ordinary client.
	if got := removes.Load(); int(got) != len(sources) {
		t.Errorf("received %d delete requests, want %d", got, len(sources))
	}
}

func TestMirrorDeleteChecksCurrentSource(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		code        string
		marker      bool
		cancel      bool
		clientError bool
		dryRun      bool
		watchOnly   bool
		wantDeleted bool
		wantError   bool
	}{
		{name: "current version exists", status: http.StatusOK},
		{name: "object deleted", status: http.StatusNotFound, code: "NoSuchKey", wantDeleted: true},
		{name: "watch without remove", status: http.StatusNotFound, code: "NoSuchKey", watchOnly: true, wantDeleted: true},
		{name: "current delete marker", status: http.StatusNotFound, code: "NoSuchKey", marker: true, wantDeleted: true},
		{name: "access denied", status: http.StatusForbidden, code: "AccessDenied", wantError: true},
		{name: "bucket missing", status: http.StatusNotFound, code: "NoSuchBucket", wantError: true},
		{name: "server failure", status: http.StatusInternalServerError, code: "InternalError", wantError: true},
		{name: "canceled", cancel: true, wantError: true},
		{name: "client creation failed", clientError: true, wantError: true},
		{name: "dry run", status: http.StatusNotFound, code: "NoSuchKey", dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/bucket/object" {
					t.Errorf("unexpected source request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				heads.Add(1)
				w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
				w.Header().Set("X-Minio-Error-Code", tc.code)
				if tc.marker {
					w.Header().Set("X-Amz-Delete-Marker", "true")
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			t.Setenv("MC_HOST_mirrortest", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
			t.Setenv("MC_REGION", "us-east-1")
			if tc.clientError {
				oldNew := S3New
				S3New = func(*Config) (Client, *probe.Error) {
					return nil, probe.NewError(errors.New("cannot create source client"))
				}
				defer func() { S3New = oldNew }()
			}
			target := t.TempDir()
			file := filepath.Join(target, "object")
			if err := os.WriteFile(file, []byte("current version"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			event := EventInfo{
				Type: notification.ObjectRemovedDelete, Path: server.URL + "/bucket/object",
			}
			result := runMirrorDeleteEvent(ctx, t, "mirrortest/bucket", target, event, mirrorOptions{isWatch: true, isRemove: !tc.watchOnly, isFake: tc.dryRun})
			if tc.status == http.StatusOK {
				// Redelivery of an old-version deletion must also preserve the target.
				result = runMirrorDeleteEvent(ctx, t, "mirrortest/bucket", target, event, mirrorOptions{isRemove: true})
			}
			if (result.Error != nil) != tc.wantError {
				t.Errorf("error = %v, want error %v", result.Error, tc.wantError)
			}
			if result.SourceContent != nil {
				t.Fatal("delete result changed into a source-copy result")
			}
			data, err := os.ReadFile(file)
			if tc.wantDeleted {
				if !os.IsNotExist(err) {
					t.Fatalf("target still present: data=%q err=%v", data, err)
				}
			} else if err != nil || string(data) != "current version" {
				t.Fatalf("target was changed: data=%q err=%v", data, err)
			}
			if !tc.cancel && !tc.clientError && !tc.dryRun && heads.Load() == 0 {
				t.Error("source was never checked")
			}
		})
	}
}

// The target can be saved after the event is dequeued but before S3 confirms
// absence. A missing target at dequeue time also grants no right to remove
// a file that first appears during the HEAD.
func TestMirrorWatchDeleteRacingLocalSave(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "report")
			saved := filepath.Join(root, "editor-save")
			if err := os.WriteFile(saved, []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			if existing {
				if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				before, err := os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(saved, before.ModTime(), before.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/bucket/report" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(400)
					return
				}
				if err := os.Rename(saved, target); err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			t.Setenv("MC_HOST_mirrortest", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
			t.Setenv("MC_REGION", "us-east-1")
			result := runMirrorDeleteEvent(t.Context(), t, "mirrortest/bucket", root, EventInfo{Type: notification.ObjectRemovedDelete, Path: server.URL + "/bucket/report"}, mirrorOptions{isWatch: true})
			if (result.Error != nil) != existing {
				t.Errorf("changed target error = %v", result.Error)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "new" {
				t.Fatalf("editor save = %q, %v", got, err)
			}
		})
	}
}

func runMirrorDeleteEvent(ctx context.Context, t *testing.T, source, target string, event EventInfo, opts mirrorOptions) URLs {
	t.Helper()
	oldLoad := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	defer func() { loadMcConfig = oldLoad }()
	results := make(chan URLs, 1)
	parallel := newParallelManager(results, 1)
	parallel.startWorkers()
	defer parallel.stopAndWait()
	status := NewQuietStatus(parallel)
	defer status.(*QuietStatus).Stat()
	_, expandedSource, _ := mustExpandAlias(source)
	_, expandedTarget, _ := mustExpandAlias(target)
	job := &mirrorJob{sourceURL: source, targetURL: target, sourceRoot: *newClientURL(expandedSource), targetRoot: *newClientURL(expandedTarget), opts: opts, parallel: parallel, status: status}
	if job.sourceRoot.Type == fileSystem {
		root, err := os.OpenRoot(job.sourceRoot.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		job.localSource = root
	}
	job.watchMirrorEvents(ctx, []EventInfo{event})
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("delete task did not finish")
		return URLs{}
	}
}

func TestMirrorDeletePreservesExactKeyAndSSE(t *testing.T) {
	for _, key := range []string{"prefix/", "object", "dir/space + 中文", "literal%2Fpart+end"} {
		for _, eventType := range []notification.EventType{notification.ObjectRemovedDelete, notification.ObjectRemovedDeleteMarkerCreated, notification.ILMDelMarkerExpirationDelete} {
			t.Run(key+"/"+string(eventType), func(t *testing.T) {
				var heads atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodHead || r.URL.Path != "/bucket/"+key {
						t.Errorf("unexpected source request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if r.URL.Query().Has("versionId") {
						t.Error("checked a historical version")
					}
					if r.Header.Get("X-Amz-Server-Side-Encryption-Customer-Key") == "" {
						t.Error("source HEAD omitted SSE-C")
					}
					heads.Add(1)
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					w.WriteHeader(http.StatusOK)
				}))
				defer server.Close()
				t.Setenv("MC_HOST_mirrortest", "https://access:secret@"+strings.TrimPrefix(server.URL, "https://"))
				t.Setenv("MC_REGION", "us-east-1")
				oldInsecure := globalInsecure
				globalInsecure = true
				defer func() { globalInsecure = oldInsecure }()
				sse, err := encrypt.NewSSEC([]byte(strings.Repeat("k", 32)))
				if err != nil {
					t.Fatal(err)
				}
				// The S3 listen API supplies raw keys. Use the real notification conversion.
				var info notification.Info
				raw, err := json.Marshal(map[string]any{"Records": []any{map[string]any{
					"eventSource": "minio:s3", "eventName": eventType, "s3": map[string]any{
						"bucket": map[string]string{"name": "bucket"}, "object": map[string]string{"key": key},
					},
				}}})
				if err != nil {
					t.Fatal(err)
				}
				if err = json.Unmarshal(raw, &info); err != nil {
					t.Fatal(err)
				}
				client := &S3Client{targetURL: newClientURL(server.URL)}
				events := client.notificationToEventsInfo(info)
				if events[0].Path != server.URL+"/bucket/"+key {
					t.Fatalf("notification changed key: %q", events[0].Path)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				result := runMirrorDeleteEvent(ctx, t, "mirrortest/bucket", t.TempDir(), events[0], mirrorOptions{
					isRemove: true, encKeyDB: map[string][]prefixSSEPair{"mirrortest": {{Prefix: "mirrortest/bucket/", SSE: sse}}},
				})
				if result.Error != nil || heads.Load() != 1 {
					t.Fatalf("HEAD count=%d error=%v", heads.Load(), result.Error)
				}
			})
		}
	}
}

func TestMirrorWatchLiteralKey(t *testing.T) {
	const key = "literal%2Fpart+end"
	const body = "new data"
	dir := t.TempDir()
	decoy := filepath.Join(dir, "literal", "part end")
	if err := os.Mkdir(filepath.Dir(decoy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decoy, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bucket/"+key {
			t.Errorf("wrong source key %q", r.URL.Path)
		}
		if deleted.Load() {
			w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == http.MethodGet {
			io.WriteString(w, body)
		}
	}))
	defer server.Close()
	t.Setenv("MC_HOST_mirrortest", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("MC_REGION", "us-east-1")
	client := S3Client{targetURL: newClientURL(server.URL)}
	var record notification.Event
	record.EventSource = "minio:s3"
	record.EventTime = time.Unix(1, 0).UTC().Format(time.RFC3339)
	record.S3.Bucket.Name = "bucket"
	record.S3.Object.Key = key
	record.S3.Object.Size = int64(len(body))
	for _, action := range []notification.EventType{notification.ObjectCreatedPut, notification.ObjectRemovedDelete} {
		deleted.Store(action == notification.ObjectRemovedDelete)
		record.EventName = string(action)
		e := client.notificationToEventsInfo(notification.Info{Records: []notification.Event{record}})[0]
		res := runMirrorDeleteEvent(t.Context(), t, "mirrortest/bucket", dir, e, mirrorOptions{isWatch: true, isOverwrite: true})
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		if data, err := os.ReadFile(decoy); err != nil || string(data) != "keep" {
			t.Fatalf("%s changed the unrelated file: %q %v", action, data, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, key))
		if deleted.Load() && !os.IsNotExist(err) || !deleted.Load() && (err != nil || string(data) != body) {
			t.Fatalf("%s on literal key: %q %v", action, data, err)
		}
	}
}

func TestMirrorDeleteFilesystemSource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     string
		removed bool
		denied  bool
	}{
		{"missing file", "missing", true, false},
		{"missing parent", "missing/child", true, false},
		{"recreated file", "recreated", false, false},
		{"now a directory", "dir", false, false},
		{"unsearchable parent", "dir/child", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, target := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "recreated"), []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(source, "dir")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.denied {
				requireUnreadableMirrorDir(t, dir, filepath.Join(dir, "child"), 0)
			}
			file := filepath.Join(target, tc.key)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			result := runMirrorDeleteEvent(t.Context(), t, source, target, EventInfo{
				Type: notification.ObjectRemovedDelete, Path: filepath.Join(source, tc.key),
			}, mirrorOptions{isWatch: true})
			if tc.denied {
				if result.Error == nil || !errors.As(result.Error.ToGoError(), &PathInsufficientPermission{}) {
					t.Fatalf("expected permission error, got %v", result.Error)
				}
			} else if result.Error != nil {
				t.Fatal(result.Error)
			}
			got, err := os.ReadFile(file)
			if tc.removed {
				if !os.IsNotExist(err) {
					t.Fatalf("target still exists: %q, %v", got, err)
				}
			} else if err != nil || string(got) != "backup" {
				t.Fatalf("backup changed: %q, %v", got, err)
			}
		})
	}
}

func TestMirrorWatchSourceRootChanged(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "original")); err != nil {
		t.Skipf("cannot move an open directory on this filesystem: %v", err)
	}
	if gone, err := mirrorLocalSourceGone(root, "report"); gone || !os.IsNotExist(err) {
		t.Fatalf("missing source root: gone=%v error=%v", gone, err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if gone, err := mirrorLocalSourceGone(root, "report"); gone || err == nil {
		t.Fatalf("replaced source root: gone=%v error=%v", gone, err)
	}
}

func TestNotificationBucketPathUnchanged(t *testing.T) {
	var info notification.Info
	if err := json.NewDecoder(strings.NewReader(`{"Records":[{"eventName":"s3:BucketCreated:*","s3":{"bucket":{"name":"bucket"},"object":{"key":""}}}]}`)).Decode(&info); err != nil {
		t.Fatal(err)
	}
	client := &S3Client{targetURL: newClientURL("http://localhost")}
	if got := client.notificationToEventsInfo(info)[0].Path; got != "http://localhost/bucket" {
		t.Fatalf("bucket event path = %q", got)
	}
}

func TestMirrorFailureStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		remove     bool
		listing    bool
		skipErrors bool
		wantCancel bool
		wantError  bool
	}{
		{name: "copy denied", err: PathInsufficientPermission{}, wantError: true},
		{name: "remove denied", err: PathInsufficientPermission{}, remove: true, wantError: true},
		{name: "replay denied", err: fmt.Errorf("%w: denied", errMirrorReplayAccess), remove: true, wantError: true},
		{name: "listing denied cancels", err: PathInsufficientPermission{}, listing: true, wantCancel: true, wantError: true},
		{name: "skip listing denial", err: PathInsufficientPermission{}, listing: true, skipErrors: true, wantError: true},
		{name: "other failure cancels", err: errors.New("transfer failed"), wantCancel: true, wantError: true},
		{name: "skip other failure", err: errors.New("transfer failed"), skipErrors: true, wantError: true},
		{name: "missing source remains ignored", err: PathNotFound{}},
		{name: "success"},
	} {
		for _, summary := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/default", true: "/summary"}[summary], func(t *testing.T) {
				status := NewQuietStatus(strings.NewReader("")).(*QuietStatus)
				status.SetTotal(23)
				status.Add(7)
				job := &mirrorJob{status: status, statusCh: make(chan URLs), opts: mirrorOptions{isSummary: summary, skipErrors: tc.skipErrors}}
				content := &ClientContent{URL: *newClientURL("/object")}
				result := URLs{SourceContent: content, Error: probe.NewError(tc.err)}
				if tc.remove {
					result.SourceContent, result.TargetContent = nil, content
				}
				if tc.listing {
					result.SourceContent = nil
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				out := captureCommandJSON(t, func() {
					done := make(chan bool, 1)
					go func() { done <- job.monitorMirrorStatus(cancel) }()
					job.statusCh <- result
					// This handoff proves the previous result has been processed.
					job.statusCh <- URLs{SourceContent: content}
					if (ctx.Err() != nil) != tc.wantCancel {
						t.Errorf("early cancellation=%v, want %v", ctx.Err(), tc.wantCancel)
					}
					close(job.statusCh)
					if failed := <-done; failed != tc.wantError {
						t.Errorf("failed=%v want=%v", failed, tc.wantError)
					}
				})
				select {
				case <-status.isFinished:
				default:
					t.Error("accounter was not stopped")
				}
				if tc.wantError && !strings.Contains(out, `"status":"error"`) {
					t.Errorf("missing error diagnostic: %s", out)
				}
				if tc.wantError && !summary {
					if strings.Contains(out, `"total":`) {
						t.Errorf("unexpected failed summary: %s", out)
					}
					return
				}
				lines := strings.Split(strings.TrimSpace(out), "\n")
				var stat accountStat
				if err := json.Unmarshal([]byte(lines[len(lines)-1]), &stat); err != nil {
					t.Fatal(err)
				}
				wantStatus := "success"
				if tc.wantError {
					wantStatus = "failure"
				}
				if stat.Status != wantStatus || stat.Total != 23 || stat.Transferred != 7 {
					t.Errorf("incorrect or twice-read statistics: %+v", stat)
				}
			})
		}
	}
}

func TestAccountStatJSONStatus(t *testing.T) {
	for _, status := range []string{"", "failure"} {
		stat := accountStat{Status: status, Total: 23, Transferred: 7, Duration: time.Second, Speed: 7}
		want := stat
		if want.Status == "" {
			want.Status = "success"
		}
		var got accountStat
		if err := json.Unmarshal([]byte(stat.JSON()), &got); err != nil || got != want {
			t.Fatalf("got=%+v want=%+v error=%v", got, want, err)
		}
	}
}

func TestMirrorPermissionFailureCLI(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX permissions and an unprivileged user")
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"json", []string{"--json", "mirror"}},
		{"json summary", []string{"--json", "mirror", "--summary"}},
		{"text summary", []string{"mirror", "--summary"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, target := t.TempDir(), t.TempDir()
			denied := filepath.Join(source, "a-denied")
			if err := os.WriteFile(denied, []byte("denied"), 0o000); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(denied, 0o600)
			if err := os.WriteFile(filepath.Join(source, "z-allowed"), []byte("allowed"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append(append([]string{}, tc.args...), "--max-workers", "1", source, target)
			result := runCLI(t, "http://localhost", nil, args...)
			data, err := os.ReadFile(filepath.Join(target, "z-allowed"))
			if result.exitCode != 1 || err != nil || string(data) != "allowed" {
				t.Fatalf("exit=%d data=%q error=%v stdout=%s stderr=%s", result.exitCode, data, err, result.stdout, result.stderr)
			}
			if _, err = os.Stat(filepath.Join(target, "a-denied")); !os.IsNotExist(err) {
				t.Fatalf("unreadable file was copied: %v", err)
			}
			if tc.name == "json" {
				var copied []string
				for _, line := range bytes.Split(bytes.TrimSpace(result.stdout), []byte("\n")) {
					var msg mirrorMessage
					if err := json.Unmarshal(line, &msg); err != nil {
						t.Fatal(err)
					}
					if msg.Status == "success" && msg.Source != "" {
						copied = append(copied, filepath.Base(msg.Source))
					}
				}
				if !slices.Equal(copied, []string{"z-allowed"}) {
					t.Fatalf("successful transfers %v", copied)
				}
			}
			if tc.name == "text summary" {
				if !bytes.Contains(result.stderr, []byte("Failed to copy")) || !bytes.Contains(result.stdout, []byte("Transferred")) {
					t.Fatalf("missing diagnostic or summary: stdout=%s stderr=%s", result.stdout, result.stderr)
				}
			} else if !bytes.Contains(result.stdout, []byte(`"status":"error"`)) {
				t.Fatalf("missing error: %s", result.stdout)
			}
		})
	}
	t.Run("unreadable source directory", func(t *testing.T) {
		source, target := t.TempDir(), t.TempDir()
		denied := filepath.Join(source, "denied")
		if err := os.Mkdir(denied, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(denied, 0o700)
		if err := os.Mkdir(filepath.Join(target, "denied"), 0o700); err != nil {
			t.Fatal(err)
		}
		backup := filepath.Join(target, "denied", "backup")
		if err := os.WriteFile(backup, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--summary", "--remove", source, target)
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("incomplete listing: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
		}
		if data, err := os.ReadFile(backup); err != nil || string(data) != "keep" {
			t.Fatalf("target data under unreadable source directory: %q, %v", data, err)
		}
	})
	t.Run("remove denied", func(t *testing.T) {
		source, target := t.TempDir(), t.TempDir()
		orphan := filepath.Join(target, "orphan")
		if err := os.WriteFile(orphan, []byte("retained"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(target, 0o700)
		result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", source, target)
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte("Failed to remove")) {
			t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
		}
		if _, err := os.Stat(orphan); err != nil {
			t.Fatalf("denied deletion changed the target: %v", err)
		}
	})
}

func (s *TestSuite) TestMirrorListsEmptyDirectoriesAndFiles(c *checkv1.C) {
	sourceRoot, err := os.MkdirTemp(os.TempDir(), "mirror-source-")
	c.Assert(err, checkv1.IsNil)
	defer os.RemoveAll(sourceRoot)

	targetRoot, err := os.MkdirTemp(os.TempDir(), "mirror-target-")
	c.Assert(err, checkv1.IsNil)
	defer os.RemoveAll(targetRoot)

	emptyDir := filepath.Join(sourceRoot, "empty")
	nestedEmptyDir := filepath.Join(sourceRoot, "parent", "nested-empty")
	nonEmptyDir := filepath.Join(sourceRoot, "non-empty")
	for _, dir := range []string{emptyDir, nestedEmptyDir, nonEmptyDir} {
		c.Assert(os.MkdirAll(dir, 0o755), checkv1.IsNil)
	}
	for _, file := range []string{
		filepath.Join(sourceRoot, "empty-file"),
		filepath.Join(nonEmptyDir, "nested-empty-file"),
	} {
		c.Assert(os.WriteFile(file, nil, 0o644), checkv1.IsNil)
	}
	targetOnlyDir := filepath.Join(targetRoot, "target-only-empty")
	c.Assert(os.MkdirAll(targetOnlyDir, 0o755), checkv1.IsNil)

	source, fsErr := fsNew(sourceRoot + string(filepath.Separator))
	c.Assert(fsErr, checkv1.IsNil)
	target, fsErr := fsNew(targetRoot + string(filepath.Separator))
	c.Assert(fsErr, checkv1.IsNil)

	directories := make(map[string]bool)
	files := make(map[string]int64)
	for content := range source.List(globalContext, ListOptions{
		Recursive:        true,
		ShowDir:          DirNone,
		IncludeEmptyDirs: true,
	}) {
		c.Assert(content.Err, checkv1.IsNil)
		if content.Type.IsDir() {
			directories[content.URL.Path] = true
			continue
		}
		if content.Type.IsRegular() {
			files[filepath.Clean(content.URL.Path)] = content.Size
		}
	}
	c.Assert(directories, checkv1.DeepEquals, map[string]bool{
		emptyDir + string(filepath.Separator):       true,
		nestedEmptyDir + string(filepath.Separator): true,
	})
	c.Assert(files, checkv1.DeepEquals, map[string]int64{
		filepath.Join(sourceRoot, "empty-file"):         0,
		filepath.Join(nonEmptyDir, "nested-empty-file"): 0,
	})

	first := make(map[string]bool)
	second := make(map[string]bool)
	for diff := range objectDifference(context.Background(), source, target, mirrorOptions{includeEmptyDirs: true}) {
		c.Assert(diff.Error, checkv1.IsNil)
		switch diff.Diff {
		case differInFirst:
			first[diff.FirstURL] = true
		case differInSecond:
			second[diff.SecondURL] = true
		default:
			c.Fatalf("unexpected mirror difference: %v", diff.Diff)
		}
	}
	c.Assert(first, checkv1.DeepEquals, map[string]bool{
		emptyDir + string(filepath.Separator):           true,
		nestedEmptyDir + string(filepath.Separator):     true,
		filepath.Join(sourceRoot, "empty-file"):         true,
		filepath.Join(nonEmptyDir, "nested-empty-file"): true,
	})
	c.Assert(second, checkv1.DeepEquals, map[string]bool{
		targetOnlyDir + string(filepath.Separator): true,
	})
}

func TestMirrorRemoveWithDirectorySymlink(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(source, "a")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	for _, dir := range []string{source, target} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("same"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(target, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--max-workers", "1", source, target)
	if result.exitCode != 0 || bytes.Contains(result.stdout, []byte("a.txt")) {
		t.Fatalf("mirror must leave the matching file alone: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	data, err := os.ReadFile(filepath.Join(target, "a.txt"))
	if err != nil || string(data) != "same" {
		t.Fatalf("a.txt after mirror: %q, %v", data, err)
	}
}

func TestDiffIgnoresLocalEmptyDirectories(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	result := runCLI(t, "http://localhost", nil, "--json", "diff", source, target)
	if result.exitCode != 0 || len(bytes.TrimSpace(result.stdout)) != 0 {
		t.Fatalf("diff exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
}

func TestMirrorDirectoryKeyOrder(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "a.b", "a0"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := fsNew(filepath.ToSlash(root) + "/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for entry := range client.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true}) {
		if entry.Err != nil {
			t.Fatal(entry.Err)
		}
		keys = append(keys, filepath.ToSlash(strings.TrimPrefix(entry.URL.Path, client.GetURL().Path)))
	}
	if want := []string{"a.b/", "a.txt", "a/", "a0/"}; !slices.Equal(keys, want) {
		t.Fatalf("keys in merge order: got %v, want %v", keys, want)
	}
}

func TestMirrorRemoveKeepsParentOfIncomingFile(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	for _, root := range []string{source, target} {
		if err := os.Mkdir(filepath.Join(root, "parent"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "parent", "child"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", "--max-workers", "1", source, target)
	if result.exitCode != 0 || bytes.Contains(result.stdout, []byte(`"source":""`)) {
		t.Fatalf("unexpected removal: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	if data, err := os.ReadFile(filepath.Join(target, "parent", "child")); err != nil || string(data) != "data" {
		t.Fatalf("child after mirror: %q, %v", data, err)
	}
}

func TestMirrorAliasRootEmptyBucket(t *testing.T) {
	const bucket = "app"
	const sibling = bucket + "-1"
	var exists, reversed atomic.Bool
	var denied atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && (r.URL.Path == "/app/x" || r.URL.Path == "/app/"):
			denied.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodHead && r.URL.Path == "/orphan/":
			w.Header().Set("X-Minio-Error-Code", "NoSuchBucket")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/":
			buckets := "<Bucket><Name>" + sibling + "</Name></Bucket>"
			if exists.Load() {
				first := "<Bucket><Name>" + bucket + "</Name></Bucket>"
				if reversed.Load() {
					buckets += first
				} else {
					buckets = first + buckets
				}
			}
			_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets>"+buckets+"</Buckets></ListAllMyBucketsResult>")
		case r.Method == http.MethodPut && strings.Trim(r.URL.Path, "/") == bucket:
			if exists.Swap(true) {
				t.Error("attempted to create the existing bucket")
			}
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type") &&
			(strings.Trim(r.URL.Path, "/") == sibling || (strings.Trim(r.URL.Path, "/") == bucket && exists.Load())):
			_, _ = io.WriteString(w, "<ListBucketResult/>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mirror := func(t *testing.T, args ...string) {
		t.Helper()
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "mirror"}, args...)...)
		if result.exitCode != 0 {
			t.Fatalf("mirror %v: exit=%d stdout=%s stderr=%s", args, result.exitCode, result.stdout, result.stderr)
		}
	}
	t.Run("upload", func(t *testing.T) {
		source := t.TempDir()
		for _, name := range []string{bucket, sibling} {
			if err := os.Mkdir(filepath.Join(source, name), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		for _, dst := range []string{"b4", "b4//"} {
			exists.Store(false)
			mirror(t, source, dst)
			if !exists.Load() {
				t.Fatalf("empty bucket was not created at %s", dst)
			}
		}
		mirror(t, "--remove", source, "b4/")
		reversed.Store(true)
		mirror(t, "--remove", source, "b4/")
		reversed.Store(false)
	})
	t.Run("download", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		for _, name := range []string{bucket, "orphan"} {
			if err := os.Mkdir(filepath.Join(target, name), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(target, bucket)
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		mirror(t, "--remove", "b4", target)
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("existing bucket directory changed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(target, "orphan")); !os.IsNotExist(err) {
			t.Fatalf("target-only directory survived --remove: %v", err)
		}
		newTarget := filepath.Join(target, "new")
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "b4", newTarget)
		if result.exitCode == 0 {
			t.Fatalf("accepted a missing --remove destination: %s", result.stdout)
		}
		mirror(t, "--dry-run", "b4/", newTarget)
		if _, err := os.Stat(newTarget); !os.IsNotExist(err) {
			t.Fatalf("dry run changed the target: %v", err)
		}
		mirror(t, "--exclude-bucket", "*-1", "b4/", newTarget)
		if info, err := os.Stat(filepath.Join(newTarget, bucket)); err != nil || !info.IsDir() {
			t.Fatalf("missing directory for empty bucket: %v", err)
		}
		if _, err := os.Stat(filepath.Join(newTarget, sibling)); !os.IsNotExist(err) {
			t.Fatalf("excluded bucket directory: %v", err)
		}
	})
	t.Run("conflicting local file", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		path := filepath.Join(target, bucket)
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--summary", "b4", target)
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("mkdir failure: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Fatalf("file in place of local bucket directory: %q, %v", data, err)
		}
	})
	t.Run("target-only entries outside the bucket namespace", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		dir := filepath.Join(target, "local_only")
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		paths := []string{filepath.Join(target, "x"), filepath.Join(dir, "child")}
		for _, path := range paths {
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		mirror(t, "--remove", "--dry-run", "b4", target)
		for _, path := range paths {
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
		}
		mirror(t, "--remove", "b4", target)
		for _, path := range []string{paths[0], dir} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("unexpected target entry %s after --remove: %v", path, err)
			}
		}
	})
	t.Run("object under a valid bucket still needs an exact check", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		if err := os.Mkdir(filepath.Join(target, bucket), 0o750); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(target, bucket, "x")
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, extra := range [][]string{{"--dry-run"}, nil} {
			args := append([]string{"--json", "mirror", "--remove"}, extra...)
			before := denied.Load()
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4", target)...)
			if result.exitCode != 1 || denied.Load() == before {
				t.Fatalf("expected failed source check: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
				t.Fatalf("changed local file on failed source check: %q, %v", data, err)
			}
		}
	})
	t.Run("unlisted bucket shares a directory spelling", func(t *testing.T) {
		exists.Store(false)
		target := t.TempDir()
		dir := filepath.Join(target, "APP")
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(target, bucket)); os.IsNotExist(err) {
			t.Skip("requires a case-insensitive volume")
		}
		child := filepath.Join(dir, "x")
		if err := os.WriteFile(child, []byte("hidden"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := denied.Load()
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "b4", target)
		if data, err := os.ReadFile(child); err != nil || string(data) != "hidden" || result.exitCode != 1 || denied.Load() == before {
			t.Fatalf("unlisted source access should fail closed: %v exit=%d probes=%d", err, result.exitCode, denied.Load()-before)
		}
	})
	t.Run("bucket spelling on the target volume", func(t *testing.T) {
		exists.Store(true)
		target := t.TempDir()
		upper := filepath.Join(target, strings.ToUpper(bucket))
		if err := os.Mkdir(upper, 0o750); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(upper)
		if err != nil {
			t.Fatal(err)
		}
		lower := filepath.Join(target, bucket)
		_, err = os.Stat(lower)
		shared := err == nil
		mirror(t, "--remove", "b4", target)
		after, err := os.Stat(lower)
		if err != nil || !after.IsDir() {
			t.Fatalf("bucket directory missing: %v", err)
		}
		if shared {
			if !os.SameFile(before, after) {
				t.Fatal("replaced the existing bucket directory")
			}
		} else if _, err := os.Stat(upper); !os.IsNotExist(err) {
			t.Fatalf("distinct target-only directory survived: %v", err)
		}
	})
	t.Run("source file at a remote bucket path", func(t *testing.T) {
		exists.Store(true)
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, bucket), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", "--summary", "--exclude-bucket", sibling, source, "b4")
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("unreported bucket conflict: exit=%d stdout=%s", result.exitCode, result.stdout)
		}
	})
	t.Run("object and bucket exclusions", func(t *testing.T) {
		exists.Store(false)
		source, target := t.TempDir(), t.TempDir()
		if err := os.Mkdir(filepath.Join(source, bucket), 0o700); err != nil {
			t.Fatal(err)
		}
		mirror(t, "--exclude", "*", source, "b4")
		if !exists.Load() {
			t.Fatal("object filter suppressed bucket creation on upload")
		}
		orphan := filepath.Join(target, "orphan")
		if err := os.Mkdir(orphan, 0o700); err != nil {
			t.Fatal(err)
		}
		mirror(t, "--remove", "--exclude", "*", "--exclude-bucket", sibling, "b4", target)
		if st, err := os.Stat(filepath.Join(target, bucket)); err != nil || !st.IsDir() {
			t.Fatalf("object filter suppressed bucket creation on download: %v", err)
		}
		for _, missing := range []string{orphan, filepath.Join(target, sibling)} {
			if _, err := os.Stat(missing); !os.IsNotExist(err) {
				t.Fatalf("unexpected bucket directory %s: %v", missing, err)
			}
		}
	})
}

func TestMirrorLostFoundPermissions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   os.FileMode
		hidden bool
	}{
		{"readable", 0o700, false},
		{"neither read nor search", 0, true},
		{"search only", 0o111, true},
		{"read only", 0o400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, target := t.TempDir(), t.TempDir()
			dir := filepath.Join("parent", "nested", lostFoundDir)
			sourceDir, targetDir := filepath.Join(source, dir), filepath.Join(target, dir)
			for _, d := range []string{sourceDir, targetDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(sourceDir, "recovered")
			backup := filepath.Join(targetDir, "backup")
			for path, data := range map[string]string{file: "recovered bytes", backup: "existing backup", filepath.Join(source, "z-keep"): "sibling"} {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hidden {
				requireUnreadableMirrorDir(t, sourceDir, file, tc.mode)
			}
			result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", source, target)
			if result.exitCode != 0 {
				t.Fatalf("mirror failed: %s %s", result.stdout, result.stderr)
			}
			if data, err := os.ReadFile(filepath.Join(target, "z-keep")); err != nil || string(data) != "sibling" {
				t.Fatalf("sibling after recovery directory: %q, %v", data, err)
			}
			copied, copyErr := os.ReadFile(filepath.Join(targetDir, "recovered"))
			saved, backupErr := os.ReadFile(backup)
			if tc.hidden {
				if !os.IsNotExist(copyErr) || backupErr != nil || string(saved) != "existing backup" {
					t.Fatalf("unreadable subtree: copied=%q (%v), backup=%q (%v)", copied, copyErr, saved, backupErr)
				}
			} else if copyErr != nil || string(copied) != "recovered bytes" || !os.IsNotExist(backupErr) {
				t.Fatalf("readable subtree: copied=%q (%v), backup=%q (%v)", copied, copyErr, saved, backupErr)
			}
		})
	}
}

func requireUnreadableMirrorDir(t *testing.T, dir, child string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX directory permissions")
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, readErr := os.ReadDir(dir)
	_, searchErr := os.Stat(child)
	if readErr == nil && searchErr == nil {
		t.Skip("test user can still enumerate and search this directory")
	}
	if !os.IsPermission(readErr) && !os.IsPermission(searchErr) {
		t.Fatalf("failed to establish denied directory access: %v, %v", readErr, searchErr)
	}
}

func TestMirrorRemoveIntoMissingLocalDirectory(t *testing.T) {
	source, parent := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "keep")
	if err := os.WriteFile(sibling, []byte("out of scope"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "new", "nested")
	result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--remove", source, target)
	if result.exitCode != 0 {
		t.Fatalf("missing local destination: %s %s", result.stdout, result.stderr)
	}
	for path, want := range map[string]string{filepath.Join(target, "file"): "data", sibling: "out of scope"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", path, got, err)
		}
	}
}

func TestMirrorReadableRecoveryRespectsOverwrite(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	incoming := filepath.Join(source, "LOST+FOUND", "item")
	existing := filepath.Join(target, lostFoundDir, "item")
	for file, contents := range map[string]string{incoming: "incoming bytes", existing: "original"} {
		if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upper := filepath.Join(target, "LOST+FOUND", "item")
	_, statErr := os.Stat(upper)
	if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatal(statErr)
	}
	for _, overwrite := range []bool{false, true} {
		args := []string{"--json", "mirror"}
		if overwrite {
			args = append(args, "--overwrite")
		}
		result := runCLI(t, "http://localhost", nil, append(args, source, target)...)
		if result.exitCode != 0 {
			t.Fatalf("overwrite=%t: %s %s", overwrite, result.stdout, result.stderr)
		}
		wantLower, wantUpper := "original", "incoming bytes"
		if statErr == nil {
			if overwrite {
				wantLower = wantUpper
			} else {
				wantUpper = wantLower
			}
		}
		for file, want := range map[string]string{upper: wantUpper, existing: wantLower} {
			if got, err := os.ReadFile(file); err != nil || string(got) != want {
				t.Fatalf("overwrite=%t %s: got %q, want %q (%v)", overwrite, file, got, want, err)
			}
		}
	}
}

func TestMirrorFinderDirectoryAndFile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin Finder metadata")
	}
	source, target := t.TempDir(), t.TempDir()
	name := filepath.Join("mine.DS_Store", "rescued")
	if err := os.Mkdir(filepath.Join(source, "mine.DS_Store"), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{filepath.Join(source, name): "recovered", filepath.Join(source, ".DS_Store"): "metadata"} {
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	result := runCLI(t, "http://localhost", nil, "--json", "mirror", source, target)
	if result.exitCode != 0 {
		t.Fatalf("mirror: %s %s", result.stdout, result.stderr)
	}
	if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != "recovered" {
		t.Fatalf("Finder-named directory content: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(target, ".DS_Store")); !os.IsNotExist(err) {
		t.Fatalf("Finder metadata file was copied: %v", err)
	}
}

func TestMirrorRemoveProtectsIgnoredSubtree(t *testing.T) {
	local := t.TempDir()
	ignored := filepath.Join(local, "dir", "lost+found")
	if err := os.MkdirAll(ignored, 0o700); err != nil {
		t.Fatal(err)
	}
	localCopy := filepath.Join(ignored, "recovered")
	if err := os.WriteFile(localCopy, []byte("local copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireUnreadableMirrorDir(t, ignored, localCopy, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.Trim(r.URL.Path, "/") == "backup" {
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
			_, _ = io.WriteString(w, `<ListBucketResult>
				<Contents><Key>dir/lost+found/recovered</Key><Size>4</Size></Contents>
			</ListBucketResult>`)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	defer server.Close()
	for _, paths := range [][2]string{{local, "b4/backup"}, {"b4/backup", local}} {
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", paths[0], paths[1])
		if result.exitCode != 0 {
			t.Fatalf("mirror %v: stdout=%s stderr=%s", paths, result.stdout, result.stderr)
		}
	}
	if err := os.Chmod(ignored, 0o700); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(localCopy); err != nil || string(data) != "local copy" {
		t.Fatalf("ignored local file changed: %q, %v", data, err)
	}
}

func TestMirrorMissingSourceDoesNotRemove(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "saved"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := fsNew(filepath.Join(t.TempDir(), "gone") + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	dest, err := fsNew(target + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	var failed bool
	for diff := range objectDifference(t.Context(), source, dest, mirrorOptions{includeEmptyDirs: true, isRemove: true}) {
		if diff.Error == nil {
			t.Fatalf("incomplete source listing produced a difference: %+v", diff)
		}
		failed = true
	}
	if !failed {
		t.Fatal("missing source was reported as empty")
	}
}

func TestMirrorSkippedEntriesOnVolume(t *testing.T) {
	dir := t.TempDir()
	local := *newClientURL(dir)
	recovery := filepath.Join(dir, lostFoundDir)
	if err := os.Mkdir(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(recovery, "item")
	if err := os.WriteFile(sentinel, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ordinary-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(dir, "LOST+FOUND"))
	shared := statErr == nil
	var scan mirrorScan
	for _, key := range []string{"lost+found/item", "LOST+FOUND/item", "ordinary-file/LOST+FOUND/item", "absent/lost+found/item"} {
		if got, err := scan.hides(local, key); got || err != nil {
			t.Fatalf("visible or absent %q: hidden=%t err=%v", key, got, err)
		}
	}
	requireUnreadableMirrorDir(t, recovery, sentinel, 0)
	client, err := fsNew(dir + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	for entry := range client.List(t.Context(), ListOptions{Recursive: true, IncludeEmptyDirs: true, mirrorScan: &scan}) {
		if entry.Err != nil {
			t.Fatal(entry.Err)
		}
	}
	// The scan that missed the subtree must protect it until its diff ends.
	if hidden, err := new(mirrorScan).hides(local, "LOST+FOUND/item"); err != nil || hidden != shared {
		t.Fatalf("case variant on this volume: hidden=%t err=%v", hidden, err)
	}
	if err := os.Chmod(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	if hidden, err := scan.hides(local, "lost+found/item"); err != nil || !hidden {
		t.Fatalf("forgot an incomplete listing: hidden=%t err=%v", hidden, err)
	}
	if hidden, err := scan.hides(local, "LOST+FOUND/item"); err != nil || hidden != shared {
		t.Fatalf("forgot volume identity after chmod: hidden=%t err=%v", hidden, err)
	}
	if hidden, err := new(mirrorScan).hides(local, "lost+found/item"); err != nil || hidden {
		t.Fatalf("readable again in next scan: hidden=%t err=%v", hidden, err)
	}
}

func TestMirrorOrphanBucketVersionListing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		configXML   string
		folder      bool
		shared      bool
		denyListing bool
		unsupported bool
		noVersionID bool
		markerOnly  bool
		denyConfig  bool
		wantRemove  bool
	}{
		{name: "enabled", configXML: "<Status>Enabled</Status>", wantRemove: true},
		{name: "suspended", configXML: "<Status>Suspended</Status>"},
		{name: "never versioned", wantRemove: true},
		{name: "suspended prefix", configXML: "<Status>Enabled</Status><ExcludedPrefixes><Prefix>*/lost+found/</Prefix></ExcludedPrefixes>"},
		{name: "enabled sibling", configXML: "<Status>Enabled</Status><ExcludedPrefixes><Prefix>*/lost/</Prefix></ExcludedPrefixes>", wantRemove: true},
		{name: "enabled folder", configXML: "<Status>Enabled</Status>", folder: true},
		{name: "excluded folder", configXML: "<Status>Enabled</Status><ExcludeFolders>true</ExcludeFolders>", folder: true},
		{name: "unknown status", configXML: "<Status>Unknown</Status>"},
		{name: "unreadable config", denyConfig: true},
		{name: "listing error", denyListing: true},
		{name: "version listing unsupported", unsupported: true},
		{name: "missing version ID", noVersionID: true},
		{name: "excluded marker after versions", markerOnly: true, configXML: "<Status>Enabled</Status>", wantRemove: true},
		{name: "ordinary removal without versioning permission", shared: true, denyConfig: true, wantRemove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "archive/lost+found/ordinary"
			if tc.folder {
				key += "/"
			}
			var versionLists atomic.Int32
			var removed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/":
					_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>backup</Name></Bucket></Buckets></ListAllMyBucketsResult>")
				case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
					versionLists.Add(1)
					if tc.unsupported {
						w.WriteHeader(http.StatusNotImplemented)
						io.WriteString(w, "<Error><Code>NotImplemented</Code></Error>")
						return
					}
					if tc.noVersionID {
						io.WriteString(w, "<ListVersionsResult><Version><Key>missing-id</Key></Version></ListVersionsResult>")
						return
					}
					if tc.denyListing && r.URL.Query().Get("key-marker") == "" {
						_, _ = io.WriteString(w, "<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>mid</NextKeyMarker><NextVersionIdMarker>v1</NextVersionIdMarker><Version><Key>early</Key><VersionId>v1</VersionId></Version></ListVersionsResult>")
						return
					}
					if tc.denyListing {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>version listing denied</Message></Error>")
						return
					}
					if tc.configXML == "" && tc.wantRemove {
						_, _ = io.WriteString(w, "<ListVersionsResult><Version><Key>keep.txt</Key><VersionId>null</VersionId></Version>"+
							"<Version><Key>"+key+"</Key><VersionId>null</VersionId></Version></ListVersionsResult>")
						return
					}
					_, _ = io.WriteString(w, `<ListVersionsResult>
						<Version><Key>archive/lost+found/keep.txt</Key><VersionId>previous</VersionId></Version>
						<Version><Key>dir.bak/</Key><Size>27</Size><VersionId>old-marker-bytes</VersionId></Version>
						<DeleteMarker><Key>dir.bak/</Key><VersionId>remove-marker</VersionId></DeleteMarker>
						<Version><Key>`+key+`</Key><VersionId>current</VersionId><IsLatest>true</IsLatest></Version>
						<Version><Key>`+key+`</Key><VersionId>null</VersionId></Version>
						<DeleteMarker><Key>keep.txt</Key><VersionId>marker</VersionId><IsLatest>true</IsLatest></DeleteMarker>
					</ListVersionsResult>`)
				case r.Method == http.MethodGet && r.URL.Path == "/backup/" && r.URL.Query().Has("versioning"):
					if tc.denyConfig {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>versioning denied</Message></Error>")
						return
					}
					_, _ = io.WriteString(w, "<VersioningConfiguration>"+tc.configXML+"</VersioningConfiguration>")
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					var request struct {
						Objects []struct {
							Key       string
							VersionID string `xml:"VersionId"`
						} `xml:"Object"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Objects) != 1 ||
						request.Objects[0].Key != key || request.Objects[0].VersionID != "" {
						t.Errorf("unexpected version deletion: %+v, %v", request.Objects, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					removed.Store(true)
					_, _ = io.WriteString(w, `<DeleteResult><Deleted><Key>`+key+`</Key></Deleted></DeleteResult>`)
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key><Size>3</Size></Contents></ListBucketResult>")
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			source := t.TempDir()
			if tc.shared {
				if err := os.Mkdir(filepath.Join(source, "backup"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--json", "mirror", "--remove"}
			if tc.markerOnly {
				args = append(args, "--exclude", "backup/keep.txt")
			} else {
				args = append(args, "--exclude", "*/keep.txt", "--exclude", "*.bak")
			}
			wantLists := int32(1)
			switch {
			case tc.denyListing:
				wantLists = 2 // error on the second page
			case tc.shared:
				wantLists = 0 // only orphan buckets need a version inventory
			}
			for _, dry := range []bool{true, false} {
				versionLists.Store(0)
				flags := slices.Clone(args)
				if dry {
					flags = append(flags, "--dry-run")
				}
				result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(flags, source, "b4")...)
				if (result.exitCode == 0) != tc.wantRemove || versionLists.Load() != wantLists || removed.Load() != (!dry && tc.wantRemove) {
					t.Fatalf("dry=%t exit=%d requests=%d removed=%t stdout=%s", dry, result.exitCode, versionLists.Load(), removed.Load(), result.stdout)
				}
				if dry && bytes.Contains(result.stdout, []byte(`"action":"remove"`)) != tc.wantRemove {
					t.Fatalf("unexpected preview: %s", result.stdout)
				}
				if bytes.Contains(result.stdout, []byte(`"versionId"`)) || bytes.Contains(result.stdout, []byte(`"s3:BucketRemoved:`)) {
					t.Fatalf("reported a purge in a protected bucket: %s", result.stdout)
				}
			}
		})
	}
}

// Use the production watch loop and initial scan, injecting notifications at
// the same channel used by the S3 subscription.
func startMirrorWatchTestJob(t *testing.T, endpoint, source, target string, opts mirrorOptions) (*mirrorJob, <-chan struct{}) {
	t.Helper()
	old := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Cleanup(func() { loadMcConfig = old })
	t.Setenv("MC_REGION", "us-east-1")
	t.Setenv("MC_HOST_b4", "http://access:secret@"+strings.TrimPrefix(endpoint, "http://"))
	opts.isWatch, opts.includeEmptyDirs = true, true
	opts.isSummary, opts.maxWorkers = true, 2
	job := newMirrorJob(source, target, opts)
	src, err := newClient(source)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := newClient(target)
	if err != nil {
		t.Fatal(err)
	}
	job.sourceRoot, job.targetRoot = src.GetURL(), dst.GetURL()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); job.mirror(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return job, done
}

func TestMirrorWatchRelativeLocalTarget(t *testing.T) {
	t.Chdir(t.TempDir())
	const key = "sub/item"
	server := mirrorObjectServer(t, []string{key})
	job, done := startMirrorWatchTestJob(t, server.URL, "b4/bucket/", "./backup/", mirrorOptions{
		isOverwrite: true, skipErrors: true,
	})
	select {
	case <-job.watchReady:
	case <-done:
		t.Fatal("initial scan failed")
	case <-time.After(10 * time.Second):
		t.Fatal("waiting for initial scan")
	}

	// Leave only the watch event to restore the file, without a rescan.
	file := filepath.Join("backup", "sub", "item")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	job.watchMirrorEvents(t.Context(), []EventInfo{{
		Type: notification.ObjectCreatedPut, Path: server.URL + "/bucket/" + key, Size: int64(len("remote-" + key)),
	}})
	job.parallel.barrierSync.Lock()
	defer job.parallel.barrierSync.Unlock()
	if data, err := os.ReadFile(file); err != nil || string(data) != "remote-"+key {
		t.Fatalf("watch download = %q, %v", data, err)
	}
}

func TestMirrorWatchProtectsExcludedAlias(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove=%t", remove), func(t *testing.T) { testMirrorWatchProtectsExcludedAlias(t, remove) })
	}
}

func testMirrorWatchProtectsExcludedAlias(t *testing.T, remove bool) {
	dst := t.TempDir()
	for _, name := range []string{"report", "keep"} {
		if err := os.WriteFile(filepath.Join(dst, name), []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "REPORT")); os.IsNotExist(err) {
		t.Skip("volume distinguishes case")
	}
	initial := mirrorObjectServer(t, []string{"report", "keep"})
	var removed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/bucket/REPORT" {
			if removed.Load() {
				w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
				w.WriteHeader(http.StatusNotFound)
			} else {
				w.Header().Set("Last-Modified", time.Unix(3, 0).UTC().Format(http.TimeFormat))
			}
			return
		}
		initial.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	job, done := startMirrorWatchTestJob(t, server.URL, "b4/bucket/", dst, mirrorOptions{isRemove: remove, isOverwrite: true, excludeOptions: []string{"REPORT"}})
	select {
	case <-job.watchReady:
	case <-done:
		t.Fatal("initial download failed")
	case <-time.After(5 * time.Second):
		t.Fatal("initial download did not finish")
	}
	// A new excluded key arrives after the initial download. Both a write
	// and a delete of its selected alias must preserve the local backup.
	file := filepath.Join(dst, "report")
	if err := os.WriteFile(file, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	evt := func(kind notification.EventType, name string) EventInfo {
		return EventInfo{Type: kind, Path: server.URL + "/bucket/" + name, Size: int64(len("remote-" + name))}
	}
	if err := os.Remove(filepath.Join(dst, "keep")); err != nil {
		t.Fatal(err)
	}
	job.watchMirrorEvents(t.Context(), []EventInfo{
		evt(notification.ObjectCreatedPut, "REPORT"), evt(notification.ObjectRemovedDelete, "REPORT"), evt(notification.ObjectCreatedPut, "report"),
		evt(notification.ObjectRemovedDelete, "report"), evt(notification.ObjectCreatedPut, "keep"),
	})
	job.parallel.barrierSync.Lock()
	for name, want := range map[string]string{"report": "backup", "keep": "remote-keep"} {
		if b, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}
	job.parallel.barrierSync.Unlock()
	// A current deletion of the excluded spelling releases the backup.
	removed.Store(true)
	job.watchMirrorEvents(t.Context(), []EventInfo{evt(notification.ObjectRemovedDelete, "REPORT"), evt(notification.ObjectCreatedPut, "report")})
	job.parallel.barrierSync.Lock()
	defer job.parallel.barrierSync.Unlock()
	if b, err := os.ReadFile(file); err != nil || string(b) != "remote-report" {
		t.Errorf("after exclusion was retired: %q, %v", b, err)
	}
}

func TestMirrorWatchExcludedVersionState(t *testing.T) {
	old := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Cleanup(func() { loadMcConfig = old })
	t.Setenv("MC_REGION", "us-east-1")
	const key, reduced = "REPORT", "REDUCED_REDUNDANCY"
	byName := mirrorOptions{excludeOptions: []string{key}}
	byClass := mirrorOptions{excludeStorageClasses: []string{reduced}}
	for _, tc := range []struct {
		name          string
		opts          mirrorOptions
		event         notification.EventType
		tracked       bool
		eventClass    string
		currentClass  string
		headError     string
		wantProtected bool
		wantCopy      bool
	}{
		{name: "removing current marker restores excluded spelling", opts: byName, event: notification.ObjectRemovedDelete, wantProtected: true},
		{name: "late create after marker", opts: byName, event: notification.ObjectCreatedPut, headError: "DeleteMarker"},
		{name: "current marker releases spelling", opts: byName, event: notification.ObjectRemovedDeleteMarkerCreated, tracked: true, headError: "DeleteMarker"},
		{name: "historical delete leaves excluded class visible", opts: byClass, event: notification.ObjectRemovedDelete, tracked: true, currentClass: reduced, wantProtected: true},
		{name: "historical delete leaves age exclusion in place", opts: mirrorOptions{newerThan: "1d"}, event: notification.ObjectRemovedDelete, tracked: true, wantProtected: true},
		{name: "marker expiry reveals default STANDARD", opts: mirrorOptions{excludeStorageClasses: []string{"STANDARD"}}, event: notification.ILMDelMarkerExpirationDelete, wantProtected: true},
		{name: "create without event class", opts: byClass, event: notification.ObjectCreatedPut, currentClass: reduced, wantProtected: true},
		{name: "create now selected", opts: byClass, event: notification.ObjectCreatedPut, tracked: true, eventClass: reduced, wantCopy: true},
		{name: "version delete reveals selected class", opts: byClass, event: notification.ObjectRemovedDelete, tracked: true},
		{name: "last version removed", opts: byClass, event: notification.ObjectRemovedDelete, tracked: true, headError: "NoSuchKey"},
		{name: "create HEAD denied", opts: byClass, event: notification.ObjectCreatedPut, tracked: true, headError: "AccessDenied", wantProtected: true},
		{name: "delete HEAD denied", opts: byClass, event: notification.ObjectRemovedDelete, tracked: true, headError: "AccessDenied", wantProtected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/bucket/"+key || r.URL.Query().Has("versionId") {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				switch tc.headError {
				case "AccessDenied":
					w.Header().Set("X-Minio-Error-Code", tc.headError)
					w.WriteHeader(http.StatusForbidden)
				case "NoSuchKey", "DeleteMarker":
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					if tc.headError == "DeleteMarker" {
						w.Header().Set("X-Amz-Delete-Marker", "true")
					}
					w.WriteHeader(http.StatusNotFound)
				default:
					w.Header().Set("Last-Modified", time.Unix(3, 0).UTC().Format(http.TimeFormat))
					if tc.currentClass != "" {
						w.Header().Set("X-Amz-Storage-Class", tc.currentClass)
					}
				}
			}))
			defer server.Close()
			t.Setenv("MC_HOST_b4", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
			names := &mirrorExcludedNames{}
			names.update(key, tc.tracked)
			results := make(chan URLs, 2)
			parallel := newParallelManager(results, 1)
			status := NewQuietStatus(parallel)
			defer status.(*QuietStatus).Stat()
			opts := tc.opts
			opts.isRemove, opts.isOverwrite, opts.isFake = true, true, true
			target := t.TempDir()
			job := &mirrorJob{
				sourceURL: "b4/bucket/", targetURL: target, targetRoot: *newClientURL(target),
				watchNames: &mirrorNames{watchExcluded: names}, opts: opts,
				parallel: parallel, status: status, statusCh: results,
			}
			event := EventInfo{Type: tc.event, Path: server.URL + "/bucket/" + key}
			if tc.eventClass != "" {
				event.UserMetadata = map[string]string{"x-amz-storage-class": tc.eventClass}
			}
			parallel.startWorkers()
			job.watchMirrorEvents(t.Context(), []EventInfo{event})
			parallel.stopAndWait()
			close(results)
			if got := names.keys.Contains(key); got != tc.wantProtected {
				t.Errorf("protected = %t, want %t", got, tc.wantProtected)
			}
			result, reported := <-results
			switch {
			case tc.headError == "AccessDenied":
				if result.Error == nil || !errors.As(result.Error.ToGoError(), &PathInsufficientPermission{}) {
					t.Errorf("expected HEAD permission error, got %v", result.Error)
				}
			case tc.wantCopy:
				if result.SourceContent == nil || result.Error != nil {
					t.Errorf("expected copy, got %+v", result)
				}
			case reported:
				t.Errorf("unexpected mirror result: %+v", result)
			}
			if len(results) != 0 {
				t.Error("queued an additional mirror action")
			}
		})
	}
}

func TestMirrorWatchProtectsUnverifiedAlias(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  notification.EventType
		opts   mirrorOptions
		status int
	}{
		{"first create denied", notification.ObjectCreatedPut, mirrorOptions{excludeOptions: []string{"REPORT"}}, http.StatusForbidden},
		{"marker removal during outage", notification.ObjectRemovedDelete, mirrorOptions{excludeStorageClasses: []string{"REDUCED_REDUNDANCY"}}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			initial := mirrorObjectServer(t, []string{"report", "keep"})
			var gone atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && r.URL.Path == "/bucket/REPORT" {
					if gone.Load() {
						w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
						w.WriteHeader(http.StatusNotFound)
					} else {
						w.WriteHeader(tc.status)
					}
					return
				}
				initial.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			opts := tc.opts
			opts.skipErrors = true
			opts.isOverwrite = true
			opts.isRemove = true
			job, done := startMirrorWatchTestJob(t, server.URL, "b4/bucket/", dst, opts)
			select {
			case <-job.watchReady:
			case <-done:
				t.Fatal("initial download failed")
			case <-time.After(5 * time.Second):
				t.Fatal("initial download did not finish")
			}
			if job.watchNames.watchExcluded.keys.Contains("REPORT") {
				t.Fatal("initial listing already tracked REPORT")
			}
			if err := os.WriteFile(filepath.Join(dst, "report"), []byte("backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dst, "keep")); err != nil {
				t.Fatal(err)
			}
			wantReport := "backup"
			if _, err := os.Stat(filepath.Join(dst, "REPORT")); os.IsNotExist(err) {
				wantReport = "remote-report" // Distinct local files need no alias protection.
			} else if err != nil {
				t.Fatal(err)
			}
			event := func(kind notification.EventType, key string) EventInfo {
				return EventInfo{Type: kind, Path: server.URL + "/bucket/" + key, Size: int64(len("remote-" + key))}
			}
			check := func(protected bool, report string) {
				t.Helper()
				job.parallel.barrierSync.Lock()
				defer job.parallel.barrierSync.Unlock()
				if got := job.watchNames.watchExcluded.keys.Contains("REPORT"); got != protected {
					t.Errorf("REPORT protected = %t, want %t", got, protected)
				}
				for key, want := range map[string]string{"report": report, "keep": "remote-keep"} {
					if got, err := os.ReadFile(filepath.Join(dst, key)); err != nil || string(got) != want {
						t.Errorf("%s = %q, %v; want %q", key, got, err, want)
					}
				}
			}
			job.watchMirrorEvents(t.Context(), []EventInfo{
				event(tc.event, "REPORT"), event(notification.ObjectCreatedPut, "report"), event(notification.ObjectCreatedPut, "keep"),
			})
			check(true, wantReport)
			gone.Store(true)
			job.watchMirrorEvents(t.Context(), []EventInfo{
				event(notification.ObjectRemovedDeleteMarkerCreated, "REPORT"), event(notification.ObjectCreatedPut, "report"),
			})
			check(false, "remote-report")
		})
	}
}

func TestMirrorWatchDuringListing(t *testing.T) {
	for _, tc := range []struct {
		fail, local, overwrite bool
	}{{overwrite: true}, {fail: true}, {fail: true, local: true}, {local: true}, {local: true, overwrite: true}} {
		t.Run(fmt.Sprintf("failed-page=%t/local-target=%t/overwrite=%t", tc.fail, tc.local, tc.overwrite), func(t *testing.T) {
			fail := tc.fail
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			nextPage, resume, copied := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var pruned atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Query().Has("list-type"):
					switch {
					case strings.HasPrefix(r.URL.Path, "/target"):
						io.WriteString(w, "<ListBucketResult><Contents><Key>fresh</Key><Size>3</Size></Contents><Contents><Key>old</Key><Size>1</Size></Contents></ListBucketResult>")
					case r.URL.Query().Has("continuation-token"):
						close(nextPage)
						select {
						case <-ctx.Done():
						case <-resume:
						}
						if fail {
							w.WriteHeader(http.StatusForbidden)
							io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>page unavailable</Message></Error>")
							return
						}
						io.WriteString(w, "<ListBucketResult/>")
					default:
						io.WriteString(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken></ListBucketResult>")
					}
				case r.Method == http.MethodHead && r.URL.Path == "/source/old":
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodHead:
					w.Header().Set("Last-Modified", time.Unix(3, 0).UTC().Format(http.TimeFormat))
					w.Header().Set("Content-Length", "8")
					w.Header().Set("ETag", `"fresh"`)
				case tc.local && r.Method == http.MethodGet && r.URL.Path == "/source/fresh":
					if !tc.overwrite {
						t.Error("download without authorized overwrite")
					}
					http.ServeContent(w, r, "fresh", time.Unix(3, 0), strings.NewReader("new data"))
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					body, _ := io.ReadAll(r.Body)
					if fail || !bytes.Contains(body, []byte("<Key>old</Key>")) || bytes.Contains(body, []byte("<Key>fresh</Key>")) {
						t.Errorf("invalid initial removal: %s", body)
					}
					pruned.Store(true)
					io.WriteString(w, "<DeleteResult><Deleted><Key>old</Key></Deleted></DeleteResult>")
				case r.Method == http.MethodPut && r.URL.Path == "/target/fresh":
					if !pruned.Load() || fail {
						t.Error("watch copy preceded successful initial replay")
					}
					io.WriteString(w, "<CopyObjectResult><ETag>\"0123456789abcdef0123456789abcdef\"</ETag><LastModified>2026-12-01T00:00:00Z</LastModified></CopyObjectResult>")
					close(copied)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			target := "b4/target/"
			if tc.local {
				target = t.TempDir()
				if !tc.fail {
					if err := os.WriteFile(filepath.Join(target, "fresh"), []byte("backup"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(target, "old"), []byte("saved"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			job, done := startMirrorWatchTestJob(t, server.URL, "b4/source/", target, mirrorOptions{isRemove: true, isOverwrite: tc.overwrite, skipErrors: true})
			select {
			case <-nextPage:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case job.watcher.Events() <- []EventInfo{{Type: notification.ObjectCreatedPut, Path: server.URL + "/source/fresh", Size: 8}}:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(resume)
			if fail {
				select {
				case <-done: // return to the outer watch loop for a new comparison
				case <-ctx.Done():
					t.Fatal("failed listing did not restart watch")
				}
				select {
				case <-job.watchReady:
					t.Error("watch accepted an incomplete inventory")
				default:
				}
				if tc.local {
					entries, err := os.ReadDir(target)
					data, readErr := os.ReadFile(filepath.Join(target, "old"))
					if err != nil || readErr != nil || len(entries) != 1 || string(data) != "saved" {
						t.Fatalf("incomplete local mirror: entries=%v data=%q err=%v/%v", entries, data, err, readErr)
					}
				}
				return
			}
			if tc.local {
				// The watch loop accepts another batch after queueing fresh.
				select {
				case job.watcher.Events() <- nil:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				job.parallel.barrierSync.Lock()
				defer job.parallel.barrierSync.Unlock()
				want := "backup"
				if tc.overwrite {
					want = "new data"
				}
				if got, err := os.ReadFile(filepath.Join(target, "fresh")); err != nil || string(got) != want {
					t.Errorf("fresh = %q, want %q: %v", got, want, err)
				}
				if _, err := os.Stat(filepath.Join(target, "old")); !os.IsNotExist(err) {
					t.Errorf("orphan survived: %v", err)
				}
				return
			}
			select {
			case <-copied:
			case <-ctx.Done():
				t.Fatal("queued source data was not delivered")
			}
		})
	}
}

func TestMirrorRelativeKeyOrder(t *testing.T) {
	const src, dst = "https://src.test/bucket", "https://dst.test/bucket/"
	keys := []string{"/leading", "a\u0308", "b", "https://a.test/z/", "mid", "s3://archive//file", "z"}
	list := func(base string, keys []string) chan *ClientContent {
		ch := make(chan *ClientContent, len(keys))
		for _, key := range keys {
			full := appendURLKey(base, key)
			u := newClientURL(full)
			_, object := url2BucketAndObject(u)
			if object != key || mirrorRelative(*newClientURL(base), *u) != key {
				t.Fatalf("lost key %q in %q", key, full)
			}
			ch <- &ClientContent{URL: *u}
		}
		close(ch)
		return ch
	}
	for _, remove := range []bool{false, true} {
		out := make(chan diffMessage, 2*len(keys))
		if err := differenceInternal(src, list(src, keys), dst, list(dst, []string{"b", "mid", "z"}), mirrorOptions{isRemove: remove}, false, out); err != nil {
			t.Fatal(err)
		}
		close(out)
		var onlySource []string
		for d := range out {
			if d.Diff != differInFirst {
				t.Fatalf("unexpected difference %+v", d)
			}
			onlySource = append(onlySource, mirrorRelative(*newClientURL(src), d.firstContent.URL))
		}
		if !slices.Equal(onlySource, []string{keys[0], keys[1], keys[3], keys[5]}) {
			t.Errorf("source-only keys %q", onlySource)
		}
	}

	// Recursive cp to object storage must also preserve URL-shaped relative keys.
	srcRoot := *newClientURL("https://src.test/bucket/")
	gotCopy := makeCopyContentTypeC(copyURLsContent{
		sourceURL:     "https://src.test/bucket/",
		targetURL:     "https://dst.test/target/",
		sourceContent: &ClientContent{URL: *newClientURL("https://src.test/bucket/https://a.test/zebra.html")},
	}, srcRoot)
	if gotCopy.TargetContent.URL.String() != "https://dst.test/target/https://a.test/zebra.html" {
		t.Fatalf("recursive copy target URL = %q", gotCopy.TargetContent.URL.String())
	}
}

func TestMirrorPreservesUnavailableSourceLink(t *testing.T) {
	for _, inaccessible := range []bool{false, true} {
		t.Run(fmt.Sprintf("inaccessible=%t", inaccessible), func(t *testing.T) {
			src, dst, external := t.TempDir(), t.TempDir(), t.TempDir()
			target := filepath.Join(external, "data")
			if err := os.Symlink(target, filepath.Join(src, "link")); err != nil {
				t.Skip(err)
			}
			if inaccessible {
				if err := os.WriteFile(target, []byte("source"), 0o600); err != nil {
					t.Fatal(err)
				}
				requireUnreadableMirrorDir(t, external, target, 0)
			}
			backup := filepath.Join(dst, "link")
			if err := os.WriteFile(backup, []byte("backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, skip := range []bool{false, true} {
				args := []string{"--json", "mirror", "--remove"}
				if skip {
					args = append(args, "--skip-errors")
				}
				r := runCLI(t, "", nil, append(args, src, dst)...)
				if (r.exitCode != 0) != inaccessible {
					t.Fatalf("skip=%v exit=%d %s %s", skip, r.exitCode, r.stdout, r.stderr)
				}
				if data, err := os.ReadFile(backup); err != nil || string(data) != "backup" {
					t.Fatalf("backup %q, %v", data, err)
				}
			}
		})
	}
}

func TestMirrorWatchSourceDirectoryLink(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("FSEvents supplies the resolved source path on macOS")
	}
	src, dst := t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "source-link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	item := filepath.Join(src, "item")
	if err := os.WriteFile(item, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, done := startMirrorWatchTestJob(t, "http://localhost", link, dst, mirrorOptions{isOverwrite: true})
	select {
	case <-job.watchReady:
	case <-done:
		t.Fatal("watch failed")
	case <-time.After(10 * time.Second):
		t.Fatal("waiting for baseline")
	}
	if err := os.Remove(item); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		t.Fatal(err)
	}
	job.watchMirrorEvents(t.Context(), []EventInfo{{Type: notification.ObjectRemovedDelete, Path: filepath.Join(resolved, "item")}})
	job.parallel.barrierSync.Lock()
	defer job.parallel.barrierSync.Unlock()
	if _, err := os.Stat(filepath.Join(dst, "item")); !os.IsNotExist(err) {
		t.Fatalf("deletion of selected file not mirrored: %v", err)
	}
}

func TestMirrorWatchEqualRemoteExclusion(t *testing.T) {
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>report</Key><Size>4</Size><StorageClass>REDUCED_REDUNDANCY</StorageClass></Contents></ListBucketResult>")
		case r.Method == http.MethodHead && r.URL.Path == "/source/report":
			heads.Add(1)
			w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	job, done := startMirrorWatchTestJob(t, server.URL, "b4/source/", "b4/backup/", mirrorOptions{excludeStorageClasses: []string{"REDUCED_REDUNDANCY"}})
	select {
	case <-job.watchReady:
	case <-done:
		t.Fatal("initial inventory failed")
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for initial inventory")
	}
	names := job.watchNames.watchExcluded
	if !names.keys.Contains("report") {
		t.Fatal("same-size excluded object missing from watch baseline")
	}
	job.watchMirrorEvents(t.Context(), []EventInfo{{Type: notification.ObjectRemovedDelete, Path: server.URL + "/source/report"}})
	if names.keys.Contains("report") || heads.Load() != 1 {
		t.Fatalf("watch did not retire the exclusion after checking the source, HEAD count %d", heads.Load())
	}
}

func TestMirrorWatchBucketRemoval(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		exists, localFile, wantRemoved bool
	}{
		{"empty backup directory", false, false, true},
		{"source bucket still present", true, false, false},
		{"local file at bucket path", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/reports/" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				heads.Add(1)
				if !tc.exists {
					w.Header().Set("X-Minio-Error-Code", "NoSuchBucket")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			t.Setenv("MC_HOST_origin", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
			t.Setenv("MC_REGION", "us-east-1")
			dest := t.TempDir()
			path := filepath.Join(dest, "reports")
			var err error
			if tc.localFile {
				err = os.WriteFile(path, []byte("saved"), 0o600)
			} else {
				err = os.Mkdir(path, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dest)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			res := runMirrorDeleteEvent(t.Context(), t, "origin", dest, EventInfo{Type: notification.BucketRemovedAll, Path: server.URL + "/reports"}, mirrorOptions{isRemove: true, isWatch: true, localRoot: root})
			if (res.Error != nil) != tc.localFile || heads.Load() != 1 {
				t.Fatalf("bucket HEAD count %d, result %v", heads.Load(), res.Error)
			}
			if _, err := os.Stat(path); os.IsNotExist(err) != tc.wantRemoved || err != nil && !os.IsNotExist(err) {
				t.Fatalf("unexpected target state %v", err)
			}
		})
	}
}

func TestMirrorWatchBucketRemovalDryRun(t *testing.T) {
	var recreated atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/reports/" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if recreated.Load() {
			return
		}
		w.Header().Set("X-Minio-Error-Code", "NoSuchBucket")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer origin.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("preview sent %s %s to the destination", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	defer backup.Close()
	t.Setenv("MC_HOST_origin", "http://access:secret@"+strings.TrimPrefix(origin.URL, "http://"))
	t.Setenv("MC_HOST_backup", "http://access:secret@"+strings.TrimPrefix(backup.URL, "http://"))
	t.Setenv("MC_REGION", "us-east-1")
	event := EventInfo{Type: notification.BucketRemovedAll, Time: "2026-12-01T00:00:00Z", Path: origin.URL + "/reports"}
	preview := func(target string, summary bool, want string) {
		t.Helper()
		out := captureCommandJSON(t, func() {
			res := runMirrorDeleteEvent(t.Context(), t, "origin", target, event, mirrorOptions{
				isWatch: true, isRemove: true, isFake: true, isSummary: summary,
			})
			if res.Error != nil {
				t.Fatal(res.Error)
			}
		})
		if want == "" {
			if out != "" {
				t.Errorf("unexpected preview: %s", out)
			}
			return
		}
		var msg mirrorMessage
		if json.Unmarshal([]byte(out), &msg) != nil || !msg.DryRun || msg.Action != "remove" ||
			msg.Target != want || msg.EventTime != event.Time || msg.EventType != event.Type {
			t.Errorf("expected a bucket removal preview for %q, got %s", want, out)
		}
	}
	dest := t.TempDir()
	bucket := filepath.Join(dest, "reports")
	preview(dest, false, "") // no local directory
	if err := os.Mkdir(bucket, 0o700); err != nil {
		t.Fatal(err)
	}
	preview(dest, false, filepath.ToSlash(bucket))
	preview(dest, true, "")
	recreated.Store(true)
	preview(dest, false, "") // the notification is stale
	recreated.Store(false)
	key := filepath.Join(bucket, "keep")
	if err := os.WriteFile(key, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	preview(dest, false, "") // a nonempty directory survives the real removal
	if data, err := os.ReadFile(key); err != nil || string(data) != "saved" {
		t.Fatalf("dry run changed the target: %q, %v", data, err)
	}
	preview("backup", false, "backup/reports")
	preview("backup/archive/", false, "") // reports maps to a prefix, not a bucket
}

func TestMirrorRemoveProtectsLocalPartialFiles(t *testing.T) {
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"dir/nested.part.minio", "work.part.minio"} {
		if err := os.WriteFile(filepath.Join(src, key), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			_, _ = io.WriteString(w, "<ListBucketResult>")
			for _, key := range []string{"dir/", "dir/nested.part.minio", "dir/stale", "work.part.minio"} {
				fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>0</Size></Contents>", key)
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			var req struct {
				Keys []string `xml:"Object>Key"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil || !slices.Equal(req.Keys, []string{"dir/stale"}) {
				t.Errorf("unexpected removal %q, err=%v", req.Keys, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			deletes.Add(1)
			_, _ = io.WriteString(w, "<DeleteResult><Deleted><Key>dir/stale</Key></Deleted></DeleteResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--remove", src, "b4/bucket/")
	if r.exitCode != 0 || deletes.Load() != 1 {
		t.Fatalf("exit=%d deletes=%d %s %s", r.exitCode, deletes.Load(), r.stdout, r.stderr)
	}
}

func TestMirrorWatchIgnoresLocalPartialFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	const key = "work.part.minio"
	backup := filepath.Join(dst, key)
	if err := os.WriteFile(backup, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, done := startMirrorWatchTestJob(t, "http://localhost", src, dst, mirrorOptions{isRemove: true, isOverwrite: true})
	select {
	case <-job.watchReady:
	case <-done:
		t.Fatal("watch failed")
	case <-time.After(10 * time.Second):
		t.Fatal("waiting for baseline")
	}
	job.watchMirrorEvents(t.Context(), []EventInfo{{Type: notification.ObjectRemovedDelete, Path: filepath.Join(src, key)}})
	job.parallel.barrierSync.Lock()
	defer job.parallel.barrierSync.Unlock()
	if data, err := os.ReadFile(backup); err != nil || string(data) != "backup" {
		t.Fatalf("backup %q, %v", data, err)
	}
}

func TestMirrorRemotePartialNameUpdatesLocalTarget(t *testing.T) {
	const key = "work.part.minio"
	server := mirrorObjectServer(t, []string{key})
	for _, remove := range []bool{false, true} {
		dst := t.TempDir()
		target := filepath.Join(dst, key)
		if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"--json", "mirror", "--overwrite"}
		if remove {
			args = append(args, "--remove")
		}
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/", dst)...)
		data, err := os.ReadFile(target)
		// With --remove the local inventory cannot confirm the identity
		// of a filtered destination. An explicit conflict is safe, a
		// successful no-op leaving stale bytes is not.
		if remove && r.exitCode == 1 && err == nil && string(data) == "old" && bytes.Contains(r.stdout, []byte("Failed to copy")) {
			continue
		}
		if r.exitCode != 0 || err != nil || string(data) != "remote-"+key {
			t.Fatalf("remove=%v exit=%d data=%q err=%v stdout=%s stderr=%s", remove, r.exitCode, data, err, r.stdout, r.stderr)
		}
	}
}

// SILO notifies after committing the object. A live copy must carry the
// same timestamp used by the next listing.
func TestMirrorActiveEventTime(t *testing.T) {
	original := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	stamp := original.Truncate(time.Millisecond).Format(time.RFC3339Nano)
	sent := original.Add(time.Second).Format(time.RFC3339Nano)
	var record notification.Event
	record.EventSource = "minio:s3"
	record.EventTime = sent
	record.EventName = string(notification.ObjectCreatedPut)
	record.S3.Bucket.Name = "source"
	record.S3.Object.Key = "item"
	record.S3.Object.Size = 5
	record.S3.Object.Sequencer = fmt.Sprintf("%X", original.UnixNano())
	cl := S3Client{targetURL: newClientURL("https://silo.test")}
	events := cl.notificationToEventsInfo(notification.Info{Records: []notification.Event{record}})
	if events[0].Time != sent || events[0].objectTime.Format(time.RFC3339Nano) != stamp {
		t.Fatal("lost the difference between notification and object times")
	}
	record.EventSource = "aws:s3"
	if !cl.notificationToEventsInfo(notification.Info{Records: []notification.Event{record}})[0].objectTime.IsZero() {
		t.Fatal("parsed an opaque sequencer")
	}
}

// Legacy watch timestamps can be slightly later than the source's. A
// multipart ETag may describe the very same data as an ordinary PUT.
func TestMirrorActiveLegacyReplica(t *testing.T) {
	const plain = "ab56b4d92b40713acc5af89985d4b786" // MD5 of abcde
	const part = "d4600bfd5be6d65a1d7158b29d2908db-1"
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		heads.Add(1)
		tag := plain
		switch r.URL.Path {
		case "/bucket/replica":
			tag = part
		case "/bucket/new":
			tag = "fbc249e49c68a71c13165cfaa92bd04d"
		}
		w.Header().Set("ETag", fmt.Sprintf("%q", tag))
		w.Header().Set("Content-Length", "5")
		w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
		w.Header().Set("X-Amz-Version-Id", "pinned")
	}))
	defer server.Close()
	withRegionTestAliases(t, server.URL, map[string]string{"b4": "us-east-1"}, "us-east-1", "")
	opts := mirrorOptions{activeActive: true}
	obj := func(name, tag string) *ClientContent {
		return &ClientContent{URL: *newClientURL(server.URL + "/bucket/" + name), Size: 5, ETag: tag}
	}
	for _, tc := range []struct {
		name, tag  string
		same, fail bool
		requests   int32
	}{
		{"equal", part, true, false, 0},
		{"original", plain, true, false, 2},
		{"new", "fbc249e49c68a71c13165cfaa92bd04d", false, false, 2},
		{"changed", "stale", false, true, 1},
	} {
		same, err := opts.sameReplica(t.Context(), URLs{SourceAlias: "b4", TargetAlias: "b4", SourceContent: obj("replica", part), TargetContent: obj(tc.name, tc.tag)})
		if n := heads.Swap(0); same != tc.same || (err != nil) != tc.fail || n != tc.requests {
			t.Errorf("%s: same=%t err=%v HEAD=%d", tc.name, same, err, n)
		}
	}
}

func TestMirrorActiveDelta(t *testing.T) {
	// A legacy replica may be stamped with the slightly later notification
	// time. Include a real update and two ambiguous keys, one excluded.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !r.URL.Query().Has("list-type") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		size, stamp, mark := 1, "2026-01-01T00:00:00.000Z", ""
		if r.URL.Path == "/source/" {
			size, stamp = 2, "2026-01-01T00:00:01.000Z"
			mark = "<UserMetadata><X-Amz-Meta-Mm-Source-Mtime>2026-01-01T00:00:00.001Z</X-Amz-Meta-Mm-Source-Mtime></UserMetadata>"
		}
		_, _ = fmt.Fprintf(w, `<ListBucketResult>
<Contents><Key>bad.dat</Key><Size>%[1]d</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>
<Contents><Key>dir/</Key><Size>0</Size><ETag>same</ETag><LastModified>%[2]s</LastModified>%[3]s</Contents>
<Contents><Key>fresh</Key><Size>1</Size><LastModified>%[2]s</LastModified></Contents>
<Contents><Key>skip.tmp</Key><Size>%[1]d</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>
</ListBucketResult>`, size, stamp, mark)
	}))
	t.Cleanup(server.Close)
	withRegionTestAliases(t, server.URL, map[string]string{"pair": "us-east-1"}, "us-east-1", "")
	opts := mirrorOptions{activeActive: true, includeEmptyDirs: true, excludeOptions: []string{"*.tmp"}}
	ch := make(chan URLs)
	go deltaSourceTarget(t.Context(), "pair/source/", "pair/target/", opts, ch)
	var updates, failures []string
	for pair := range ch {
		if pair.Error != nil {
			failures = append(failures, pair.Error.ToGoError().Error())
			continue
		}
		updates = append(updates, pair.SourceContent.URL.Path)
	}
	if len(failures) != 1 || !strings.Contains(failures[0], "cannot order active-active versions") || !strings.Contains(failures[0], "bad.dat") {
		t.Errorf("expected only bad.dat to fail ordering, got %v", failures)
	}
	if !slices.Equal(updates, []string{"/source/fresh"}) {
		t.Errorf("expected only fresh to be copied, got %v", updates)
	}
}

func TestMirrorRemoveRepeatedPage(t *testing.T) {
	const keep = "<Contents><Key>keep</Key><Size>1</Size></Contents>"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			page := keep
			if strings.TrimSuffix(r.URL.Path, "/") == "/target" && !r.URL.Query().Has("continuation-token") {
				// Queue a genuine removal before the page boundary repeats a match.
				page = "<Contents><Key>extra</Key><Size>1</Size></Contents>" + keep +
					"<IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>"
			}
			_, _ = io.WriteString(w, "<ListBucketResult>"+page+"</ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, preview := range []bool{false, true} {
		args := []string{"--json", "mirror", "--remove", "--skip-errors"}
		if preview {
			args = append(args, "--dry-run")
		}
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/source/", "b4/target/")...)
		if result.exitCode == 0 || !bytes.Contains(result.stdout, []byte("target listing")) || bytes.Contains(result.stdout, []byte(`"action":"remove"`)) {
			t.Fatalf("preview=%t: exit=%d stdout=%s stderr=%s", preview, result.exitCode, result.stdout, result.stderr)
		}
	}
}

// The same child may be returned by only one of two successful inventories.
// A HEAD on the exact key can still find it on both servers.
func TestMirrorOneSidedListing(t *testing.T) {
	for _, tc := range []struct {
		name, missing string
		status        int
	}{
		{"keep-target", "source", http.StatusOK},
		{"no-clobber", "target", http.StatusOK},
		{"unknown-source", "source", http.StatusForbidden},
		{"unknown-target", "target", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead && r.URL.Path == "/source/":
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					io.WriteString(w, "<ListBucketResult><Contents><Key>reports</Key><Size>1</Size></Contents>")
					if r.URL.Path != "/"+tc.missing+"/" {
						io.WriteString(w, "<Contents><Key>reports/2025.csv</Key><Size>4</Size></Contents>")
					}
					io.WriteString(w, "</ListBucketResult>")
				case r.Method == http.MethodHead && r.URL.Path == "/"+tc.missing+"/reports/2025.csv":
					heads.Add(1)
					w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
					w.WriteHeader(tc.status)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			for _, dry := range []bool{false, true} {
				args := []string{"--json", "mirror"}
				if tc.missing == "source" {
					args = append(args, "--remove")
				}
				if dry {
					args = append(args, "--dry-run")
				}
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/source/", "b4/target/")...)
				if n := heads.Swap(0); n != 1 || r.exitCode != 1 || bytes.Contains(r.stdout, []byte(`"action":`)) {
					t.Fatalf("dry=%v heads=%d exit=%d: %s %s", dry, n, r.exitCode, r.stdout, r.stderr)
				}
			}
		})
	}
}

func TestMirrorConditionalUpload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		var puts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
				io.WriteString(w, "<ListBucketResult/>")
			case r.Method == http.MethodPut && r.URL.Path == "/target/new":
				puts.Add(1)
				if got := r.Header.Get("If-None-Match"); got != map[bool]string{true: "", false: "*"}[overwrite] {
					t.Errorf("overwrite=%v If-None-Match=%q", overwrite, got)
				}
				if !overwrite {
					w.WriteHeader(http.StatusPreconditionFailed)
					io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
				}
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		args := []string{"--json", "mirror"}
		if overwrite {
			args = append(args, "--overwrite")
		}
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, dir, "b4/target/")...)
		server.Close()
		if puts.Load() != 1 || (r.exitCode == 0) != overwrite {
			t.Fatalf("overwrite=%v puts=%d exit=%d: %s %s", overwrite, puts.Load(), r.exitCode, r.stdout, r.stderr)
		}
	}
}

func TestMirrorCreateTarget(t *testing.T) {
	for _, tc := range []struct {
		name, root, code       string
		watch, overwrite, fail bool
	}{
		{"site preview", "/", "NoSuchBucket", false, false, false},
		{"site watch preview", "/", "NoSuchBucket", true, false, false},
		{"named bucket", "/target/", "NoSuchBucket", false, false, true},
		{"watch denied", "/", "AccessDenied", true, false, true},
		{"watch delete marker", "/target/", "NoSuchKey", true, false, false},
		{"explicit overwrite", "/target/", "", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/target/key" || tc.overwrite {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				heads.Add(1)
				w.Header().Set("X-Minio-Error-Code", tc.code)
				if tc.code == "NoSuchKey" {
					w.Header().Set("X-Amz-Delete-Marker", "true")
				}
				if tc.code == "AccessDenied" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			withRegionTestAliases(t, server.URL, map[string]string{"pair": "us-east-1"}, "us-east-1", "")
			job := mirrorJob{
				opts:       mirrorOptions{isWatch: tc.watch, isOverwrite: tc.overwrite, isFake: true, isSummary: true},
				targetRoot: *newClientURL(server.URL + tc.root), status: NewQuietStatus(http.NoBody),
			}
			u := URLs{
				SourceAlias: "pair", SourceContent: &ClientContent{URL: *newClientURL(server.URL + "/source/key"), Size: 1},
				TargetAlias: "pair", TargetContent: &ClientContent{URL: *newClientURL(server.URL + "/target/key")},
			}
			var result URLs
			if tc.watch {
				result = job.doMirrorWatch(t.Context(), nil, u, EventInfo{Type: notification.ObjectCreatedPut})
			} else {
				result = job.doMirror(t.Context(), u, EventInfo{}, "/target/key", nil)
			}
			if (result.Error != nil) != tc.fail || result.Error != nil && isErrIgnored(result.Error) ||
				!tc.overwrite && heads.Load() != 1 {
				t.Fatalf("heads=%d error=%v", heads.Load(), result.Error)
			}
		})
	}
}

// One-sided active-active inventory entries are deferred. Preserve the
// create-only intent through the spill file and the signed write request.
func TestMirrorDeferredCreateOnly(t *testing.T) {
	t.Setenv("MC_UPLOAD_MULTIPART_SIZE", "")
	for _, tc := range []struct {
		name, dst, method string
		size              int
	}{
		{"copy", "sender", "HEAD", 1},
		{"put", "peer", "PUT", 1},
		{"multipart", "peer", "POST", 64<<20 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checked atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Query().Has("list-type"):
					io.WriteString(w, "<ListBucketResult>")
					if r.URL.Path == "/source/" {
						fmt.Fprintf(w, "<Contents><Key>key</Key><Size>%d</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>", tc.size)
					}
					io.WriteString(w, "</ListBucketResult>")
				case r.Method == "GET" && r.URL.Path == "/source/key":
					w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
					w.Header().Set("Content-Length", fmt.Sprint(tc.size))
					buf := make([]byte, 32<<10)
					for left := tc.size; left > 0; left -= len(buf) {
						if _, err := w.Write(buf[:min(left, len(buf))]); err != nil {
							return
						}
					}
				case r.Method == tc.method && r.URL.Path == "/target/key":
					checked.Add(1)
					if tc.method == "HEAD" {
						w.Header().Set("Last-Modified", time.Unix(1, 0).UTC().Format(http.TimeFormat))
						return
					}
					sig := r.Header.Get("Authorization")
					if r.URL.Query().Has("uploads") != (tc.method == "POST") || r.Header.Get("If-None-Match") != "*" ||
						r.Header.Get(mirrorReplayHeader) != mirrorReplayActive || !strings.Contains(sig, "if-none-match") || !strings.Contains(sig, mirrorReplayHeader) {
						t.Error("missing signed create-only or replay condition")
					}
					w.WriteHeader(http.StatusPreconditionFailed)
					io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			withRegionTestAliases(t, server.URL, map[string]string{"sender": "us-east-1", "peer": "us-east-1"}, "us-east-1", "")
			job := mirrorJob{opts: mirrorOptions{activeActive: true, isOverwrite: true, isSummary: true}, status: NewQuietStatus(http.NoBody)}
			ch := make(chan URLs)
			go deltaSourceTarget(t.Context(), "sender/source/", tc.dst+"/target/", job.opts, ch)
			var q mirrorQueue
			defer q.close()
			for u := range ch {
				if u.Error != nil || !u.MirrorCreateOnly {
					t.Fatalf("expected a deferred create: %v", u.Error)
				}
				u.SourceContent.ETag = strings.Repeat("a", mirrorQueueMemory)
				if err := q.add(u); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.flush(); err != nil || q.file == nil {
				t.Fatalf("spill: %v", err)
			}
			err := q.replay(t.Context(), func(u URLs) {
				if !u.MirrorCreateOnly {
					t.Fatal("lost create-only in deferred plan")
				}
				if result := job.doMirror(t.Context(), u, EventInfo{}, u.TargetContent.URL.Path, nil); result.Error == nil ||
					isErrIgnored(result.Error) {
					t.Fatalf("unreported conflict: %v", result.Error)
				}
			})
			if err != nil || checked.Load() != 1 {
				t.Fatalf("checks=%d replay=%v", checked.Load(), err)
			}
		})
	}
}

// A scoped credential may get a successful, partial ListBuckets response.
// The bucket pass can purge versions before the object pass even starts.
func TestMirrorBucketRemovalProof(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int
		preview       bool
	}{
		{"present", http.StatusOK, http.StatusOK, false},
		{"denied", http.StatusForbidden, http.StatusForbidden, false},
		{"preview present", http.StatusOK, http.StatusOK, true},
		{"preview denied", http.StatusForbidden, http.StatusForbidden, true},
		{"preview recreated", http.StatusNotFound, http.StatusOK, true},
		{"preview lost access", http.StatusNotFound, http.StatusForbidden, true},
		{"recreated", http.StatusNotFound, http.StatusOK, false},
		{"lost access", http.StatusNotFound, http.StatusForbidden, false},
		{"gone", http.StatusNotFound, http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads, lists, purges, removals atomic.Int32
			src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/":
					io.WriteString(w, "<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>")
				case r.Method == http.MethodHead && r.URL.Path == "/archive/":
					heads.Add(1)
					if lists.Load() > 0 {
						w.WriteHeader(tc.after)
					} else {
						w.WriteHeader(tc.before)
					}
				default:
					t.Errorf("unexpected source request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer src.Close()
			dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/":
					io.WriteString(w, "<ListAllMyBucketsResult><Buckets>")
					if removals.Load() == 0 {
						io.WriteString(w, "<Bucket><Name>archive</Name></Bucket>")
					}
					io.WriteString(w, "</Buckets></ListAllMyBucketsResult>")
				case r.Method == http.MethodGet && r.URL.Path == "/archive/" && r.URL.Query().Has("versions"):
					lists.Add(1)
					io.WriteString(w, "<ListVersionsResult><Version><Key>old</Key><VersionId>v1</VersionId><Size>1</Size><IsLatest>true</IsLatest></Version></ListVersionsResult>")
				case r.Method == http.MethodGet && r.URL.Path == "/archive/" && r.URL.Query().Has("list-type"):
					io.WriteString(w, "<ListBucketResult/>")
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					purges.Add(1)
					io.WriteString(w, "<DeleteResult><Deleted><Key>old</Key><VersionId>v1</VersionId></Deleted></DeleteResult>")
				case r.Method == http.MethodDelete && r.URL.Path == "/archive/":
					removals.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected target request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer dst.Close()
			args := []string{"--json", "mirror", "--remove"}
			if tc.preview {
				args = append(args, "--dry-run")
			}
			env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(dst.URL, "http://")}
			r := runCLI(t, src.URL, env, append(args, "b4/", "peer/")...)
			var want int32
			if tc.after == http.StatusNotFound {
				want = 1
			}
			if heads.Load() == 0 || (tc.before == http.StatusNotFound) != (lists.Load() > 0) || purges.Load() != want || removals.Load() != want || r.exitCode != 1-int(want) || bytes.Contains(r.stdout, []byte(`"action":`)) {
				t.Fatalf("exit=%d heads=%d lists=%d purges=%d removals=%d stdout=%s stderr=%s", r.exitCode, heads.Load(), lists.Load(), purges.Load(), removals.Load(), r.stdout, r.stderr)
			}
		})
	}
}
