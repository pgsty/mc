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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/notification"
	checkv1 "gopkg.in/check.v1"
)

func TestMirrorDeleteChecksCurrentSource(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		code        string
		marker      bool
		cancel      bool
		clientError bool
		dryRun      bool
		wantDeleted bool
		wantError   bool
	}{
		{name: "current version exists", status: http.StatusOK},
		{name: "object deleted", status: http.StatusNotFound, code: "NoSuchKey", wantDeleted: true},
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
			result := runMirrorDeleteEvent(ctx, t, "mirrortest/bucket", target, event, mirrorOptions{isRemove: true, isFake: tc.dryRun})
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

func runMirrorDeleteEvent(ctx context.Context, t *testing.T, source, target string, event EventInfo, opts mirrorOptions) URLs {
	t.Helper()
	oldLoad := loadMcConfig
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	defer func() { loadMcConfig = oldLoad }()
	results := make(chan URLs, 1)
	parallel := newParallelManager(results, 1)
	defer parallel.stopAndWait()
	status := NewQuietStatus(parallel)
	defer status.(*QuietStatus).Stat()
	job := &mirrorJob{sourceURL: source, targetURL: target, opts: opts, parallel: parallel, status: status}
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
	for _, key := range []string{"prefix/", "object", "dir/space + 中文"} {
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
					"eventName": eventType, "s3": map[string]any{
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

func TestMirrorDeleteFilesystemSource(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	file := filepath.Join(target, "object")
	if err := os.WriteFile(file, []byte("deleted source"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runMirrorDeleteEvent(context.Background(), t, source, target, EventInfo{
		Type: notification.ObjectRemovedDelete, Path: filepath.Join(source, "object"),
	}, mirrorOptions{isRemove: true})
	if _, err := os.Stat(file); !os.IsNotExist(err) || result.Error != nil {
		t.Fatalf("filesystem delete failed: stat=%v task=%v", err, result.Error)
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
		result := runCLI(t, "http://localhost", nil, "--json", "mirror", "--summary", source, target)
		if result.exitCode != 1 || !bytes.Contains(result.stdout, []byte(`"status":"failure"`)) {
			t.Fatalf("incomplete listing: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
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
