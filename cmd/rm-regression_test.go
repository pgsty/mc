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
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/mc/pkg/probe"
)

func TestRmResultMessage(t *testing.T) {
	for _, tc := range []struct{ alias, bucket, object, want string }{
		{"s3", "bucket", "/a//./b/../c/", "s3/bucket//a//./b/../c/"},
		{"s3", "bucket", "", "s3/bucket"},
		{"", "", "./local//file", "local/file"},
	} {
		result := RemoveResult{BucketName: tc.bucket}
		result.ObjectName = tc.object
		result.ObjectVersionID = "v1"
		if got := rmResultMessage(tc.alias, result); got.Key != tc.want || got.VersionID != "v1" || got.DeleteMarker {
			t.Errorf("receipt for %q: %+v", tc.object, got)
		}
	}
	result := RemoveResult{BucketName: "bucket"}
	result.ObjectName, result.ObjectVersionID = "directory/", "old"
	result.DeleteMarker, result.DeleteMarkerVersionID = true, "marker"
	if got := rmResultMessage("s3", result); got.Key != "s3/bucket/directory/" || !got.DeleteMarker || got.VersionID != "marker" || !strings.HasPrefix(got.String(), "Created delete marker ") {
		t.Errorf("delete marker receipt: %+v", got)
	}
	result.removedDeleteMarker = true
	result.DeleteMarkerVersionID = ""
	msg := rmResultMessage("s3", result)
	if msg.VersionID != "old" || !strings.HasPrefix(msg.String(), "Removed delete marker ") {
		t.Errorf("removed marker receipt: %+v", msg)
	}
	msg.DryRun = true
	if !strings.HasPrefix(msg.String(), "DRYRUN: Removing delete marker ") {
		t.Errorf("marker preview: %+v", msg)
	}
}

func TestRmDirectoryReceiptCLI(t *testing.T) {
	const target = "b4/bucket/"
	keys := []string{"directory", "directory/", "directory/child"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			io.WriteString(w, "<ListBucketResult>")
			for _, key := range keys {
				if strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
					fmt.Fprintf(w, "<Contents><Key>%s</Key><LastModified>2026-11-01T00:00:00Z</LastModified></Contents>", key)
				}
			}
			io.WriteString(w, "</ListBucketResult>")
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			var request struct {
				Keys []string `xml:"Object>Key"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			io.WriteString(w, "<DeleteResult>")
			for _, key := range request.Keys {
				fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", key)
			}
			io.WriteString(w, "</DeleteResult>")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		name       string
		args, keys []string
	}{
		{"single", []string{"rm", target + "directory/"}, []string{"directory/"}},
		{"recursive", []string{"rm", "--recursive", "--force", target}, keys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{"MC_REGION=us-east-1", "MC_NO_COLOR=1"}
			plain := runCLI(t, server.URL, env, tc.args...)
			structured := runCLI(t, server.URL, env, append([]string{"--json"}, tc.args...)...)
			var wantText strings.Builder
			dec := json.NewDecoder(bytes.NewReader(structured.stdout))
			for _, key := range tc.keys {
				fmt.Fprintf(&wantText, "Removed `%s%s`.\n", target, key)
				var msg rmMessage
				if err := dec.Decode(&msg); err != nil || msg.Status != "success" || msg.Key != target+key {
					t.Fatalf("unexpected receipt %+v (%v)", msg, err)
				}
			}
			if structured.exitCode != 0 || dec.More() {
				t.Errorf("JSON exit=%d stdout=%q stderr=%s", structured.exitCode, structured.stdout, structured.stderr)
			}
			if plain.exitCode != 0 || string(plain.stdout) != wantText.String() {
				t.Errorf("text exit=%d stdout=%q stderr=%s", plain.exitCode, plain.stdout, plain.stderr)
			}
		})
	}
}

func TestRmNonEmptyLocalDirectoryCLI(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nonempty")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "item")
	if err := os.WriteFile(child, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{dir, dir + string(filepath.Separator)} {
		for _, flags := range [][]string{nil, {"--dry-run"}, {"--fake"}, {"--force", "--purge", "--dry-run"}, {"--force", "--purge"}} {
			args := append([]string{"--json", "rm"}, flags...)
			result := runCLI(t, "", nil, append(args, target)...)
			var msg errorMessageWrapper
			if err := json.Unmarshal(result.stdout, &msg); err != nil || result.exitCode != 1 ||
				msg.Status != "error" || !strings.Contains(msg.Error.Message, target) || msg.Error.Cause.Message == "" {
				t.Errorf("target=%q flags=%v exit=%d stdout=%s stderr=%s", target, flags, result.exitCode, result.stdout, result.stderr)
			}
			if data, err := os.ReadFile(child); err != nil || string(data) != "keep" {
				t.Fatalf("target=%q child=%q error=%v", target, data, err)
			}
		}
	}

	// The age filter removes this directory from the plan before probing.
	if r := runCLI(t, "", nil, "--json", "rm", "--dry-run", "--older-than=7d", dir); r.exitCode != 0 || len(r.stdout) != 0 {
		t.Fatalf("filtered: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{empty, empty + string(filepath.Separator), child} {
		r := runCLI(t, "", nil, "--json", "rm", "--dry-run", target)
		var msg rmMessage
		if err := json.Unmarshal(r.stdout, &msg); err != nil || r.exitCode != 0 || !msg.DryRun || msg.Status != "success" {
			t.Errorf("target=%q exit=%d stdout=%s stderr=%s", target, r.exitCode, r.stdout, r.stderr)
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("preview changed %q: %v", target, err)
		}
	}
}

func TestRmLocalDirectoryCleanupCLI(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nested")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old, fresh := filepath.Join(dir, "old"), filepath.Join(dir, "fresh")
	for _, file := range []string{old, fresh} {
		if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Both the file and the directory match, but the fresh sibling must stay.
	past := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{old, dir} {
		if err := os.Chtimes(name, past, past); err != nil {
			t.Fatal(err)
		}
	}
	checkRemoval := func(target string, result cliResult) {
		t.Helper()
		var msg rmMessage
		if err := json.Unmarshal(result.stdout, &msg); err != nil || result.exitCode != 0 ||
			msg.Status != "success" || filepath.Clean(msg.Key) != target {
			t.Fatalf("expected only %q to be removed: exit=%d stdout=%s stderr=%s", target, result.exitCode, result.stdout, result.stderr)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("target %q still present: %v", target, err)
		}
	}
	checkRemoval(old, runCLI(t, "", nil, "--json", "rm", "--recursive", "--force", "--older-than=1d", root+string(filepath.Separator)))
	if data, err := os.ReadFile(fresh); err != nil || string(data) != "data" {
		t.Fatalf("fresh file=%q error=%v", data, err)
	}
	checkRemoval(fresh, runCLI(t, "", nil, "--json", "rm", fresh))
	checkRemoval(dir, runCLI(t, "", nil, "--json", "rm", dir))
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("removed parent outside the target: %v", err)
	}
}

func TestRmLocalParentBoundary(t *testing.T) {
	// A shared filesystem client can receive paths outside its initial base.
	base := filepath.Join(t.TempDir(), "base")
	sibling := base + "-other"
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sibling, "item")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := deleteFile(base, file); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("pruned sibling sharing the base prefix: %v", err)
	}
}

func TestRmPurgeDryRunDoesNotDeleteLocalFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	result := runCLI(t, "http://127.0.0.1:1", nil,
		"--json", "rm", "--force", "--purge", "--dry-run", file)
	if result.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "keep" {
		t.Fatalf("dry run changed source: data=%q error=%v", got, err)
	}
	var message rmMessage
	if err := json.Unmarshal(result.stdout, &message); err != nil || !message.DryRun {
		t.Fatalf("dry-run result did not identify itself: %s", result.stdout)
	}
}

func TestRmNamespaceGuardChecksEveryTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{"bucket-first", []string{"b4/bucket/", "b4/"}, "", "site-wide"},
		{"namespace-first", []string{"b4/", "b4/bucket/"}, "", "site-wide"},
		{"normalized", []string{"b4/bucket/", "b4/."}, "", "Invalid target"},
		{"stdin", nil, "b4/\n", "site-wide"},
		{"empty-components", []string{"--dangerous", "b4/bucket/", "b4///"}, "", "Invalid target"},
		{"uri-suffix-stdin", []string{"--dangerous"}, "b4/https://archive.invalid\n", "Invalid target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				http.Error(w, "must reject before contacting storage", http.StatusForbidden)
			}))
			defer server.Close()
			args := []string{"--json", "rm", "--recursive", "--force"}
			if tc.stdin != "" {
				args = append(args, "--stdin")
			}
			args = append(args, tc.args...)
			command := cliCommand(t, server.URL, nil, args...)
			command.Stdin = strings.NewReader(tc.stdin)
			var output bytes.Buffer
			command.Stdout, command.Stderr = &output, &output
			if code := cliExitCode(t, command); code != 1 || !strings.Contains(output.String(), tc.want) {
				t.Fatalf("exit=%d output=%s", code, &output)
			}
			if requests.Load() != 0 {
				t.Fatalf("contacted storage before rejection: %d", requests.Load())
			}
		})
	}
}

func TestRmPurgeDryRunDoesNotDeleteRemotePrefix(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "dry-run must not delete", http.StatusForbidden)
	}))
	defer server.Close()
	result := runCLI(t, server.URL, nil, "--json", "rm", "--force", "--purge", "--dry-run", "b4/bucket/prefix/")
	if result.exitCode != 0 || requests.Load() != 0 {
		t.Fatalf("exit=%d requests=%d stdout=%s stderr=%s", result.exitCode, requests.Load(), result.stdout, result.stderr)
	}
	var msg rmMessage
	if err := json.Unmarshal(result.stdout, &msg); err != nil || !msg.DryRun || msg.Key != "b4/bucket/prefix/" {
		t.Fatalf("unexpected purge preview: %s error=%v", result.stdout, err)
	}
}

func TestRmStdinHonorsDangerous(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>`)
	}))
	defer server.Close()
	command := cliCommand(t, server.URL, nil, "--json", "rm", "--recursive", "--force", "--dangerous", "--stdin")
	command.Stdin = strings.NewReader("b4/\n")
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if code := cliExitCode(t, command); code != 0 {
		t.Fatalf("exit=%d output=%s", code, &output)
	}
}

// POSIX parent-directory permissions control unlink; Windows ACLs and root
// bypass these mode bits and need a separate platform-specific fixture.
func TestRmPermissionFailuresCLI(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions and a non-root user")
	}
	for _, mode := range []string{"text", "json"} {
		for _, kind := range []string{"single", "recursive", "listing"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				deniedDir := filepath.Join(root, "a-denied")
				if err := os.Mkdir(deniedDir, 0o700); err != nil {
					t.Fatal(err)
				}
				deniedFile := filepath.Join(deniedDir, "keep")
				allowedFile := filepath.Join(root, "z-delete")
				for _, name := range []string{deniedFile, allowedFile} {
					if err := os.WriteFile(name, []byte("payload"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				permission := os.FileMode(0o500)
				if kind == "listing" {
					permission = 0
				}
				if err := os.Chmod(deniedDir, permission); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(deniedDir, 0o700) })
				args := []string{"rm"}
				if mode == "json" {
					args = append([]string{"--json"}, args...)
				}
				if kind == "single" {
					args = append(args, deniedFile, allowedFile)
				} else {
					args = append(args, "--recursive", "--force", root+string(os.PathSeparator))
				}
				result := runCLI(t, "http://127.0.0.1:1", nil, args...)
				if result.exitCode != 1 {
					t.Errorf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
				}
				if err := os.Chmod(deniedDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(deniedFile); err != nil || string(data) != "payload" {
					t.Errorf("failed removal changed file: data=%q error=%v", data, err)
				}
				if _, err := os.Stat(allowedFile); !os.IsNotExist(err) {
					t.Errorf("independent file not removed: %v", err)
				}
				if mode == "json" {
					decoder := json.NewDecoder(bytes.NewReader(result.stdout))
					var failed, succeeded bool
					for {
						var record struct{ Status, Key string }
						if err := decoder.Decode(&record); err == io.EOF {
							break
						} else if err != nil {
							t.Fatal(err)
						}
						failed = failed || record.Status == "error"
						succeeded = succeeded || (record.Status == "success" && record.Key == allowedFile)
					}
					if !failed || !succeeded {
						t.Errorf("missing per-target results: %s", result.stdout)
					}
				}
			})
		}
	}
}

func TestRmForceKeepsListingPermissionError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions and a non-root user")
	}
	for _, mode := range []string{"text", "json"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			denied := filepath.Join(root, "denied")
			if err := os.Mkdir(denied, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(denied, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(denied, 0o700) })
			// No files can be enumerated; --force must retain the listing failure.
			args := []string{"rm", "--recursive", "--force", denied + string(os.PathSeparator)}
			if mode == "json" {
				args = append([]string{"--json"}, args...)
			}
			result := runCLI(t, "http://127.0.0.1:1", nil, args...)
			if result.exitCode != 1 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			if _, err := os.Stat(denied); err != nil {
				t.Fatalf("failed listing removed directory: %v", err)
			}
		})
	}
}

func TestRmForceMissingPrefixStillSucceeds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
		} else if r.Method != http.MethodHead {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
	}))
	defer server.Close()
	for _, mode := range []string{"text", "json"} {
		args := []string{"rm", "--recursive", "--force", "b4/bucket/missing/"}
		if mode == "json" {
			args = append([]string{"--json"}, args...)
		}
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
		if result.exitCode != 0 {
			t.Fatalf("%s exit=%d stdout=%s stderr=%s", mode, result.exitCode, result.stdout, result.stderr)
		}
	}
}

func TestRmSingleDeleteCLI(t *testing.T) {
	const key = "report\f2026"
	const target = "b4/bucket/" + key
	for _, mode := range []string{"text", "json", "credentials", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			var singles, batches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
					io.WriteString(w, "<ListVersionsResult><EncodingType>url</EncodingType>")
					for _, obj := range [][2]string{{"a", "v1"}, {"report%0C2026", "held"}, {"report%0C2026", "free"}} {
						fmt.Fprintf(w, "<Version><Key>%s</Key><VersionId>%s</VersionId><LastModified>2026-11-01T00:00:00Z</LastModified></Version>", obj[0], obj[1])
					}
					io.WriteString(w, "</ListVersionsResult>")
				case r.Method == http.MethodDelete && r.URL.Path == "/bucket/"+key:
					singles.Add(1)
					switch r.URL.Query().Get("versionId") {
					case "held":
						switch mode {
						case "credentials":
							w.WriteHeader(http.StatusForbidden)
							io.WriteString(w, "<Error><Code>InvalidAccessKeyId</Code><Message>bad credentials</Message></Error>")
						case "truncated":
							w.Header().Set("Content-Length", "100")
							w.WriteHeader(http.StatusBadRequest)
							io.WriteString(w, "<Error>")
						default:
							w.WriteHeader(http.StatusBadRequest)
							io.WriteString(w, "<Error><Code>InvalidRequest</Code><Message>version held</Message></Error>")
						}
					case "free":
						w.WriteHeader(http.StatusNoContent)
					default:
						t.Errorf("unexpected DELETE version %s", r.URL)
					}
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					batches.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Contains(body, []byte("<Object><Key>a</Key><VersionId>v1</VersionId></Object>")) || bytes.Count(body, []byte("<Object>")) != 1 {
						t.Errorf("unexpected batch %q (%v)", body, err)
					}
					io.WriteString(w, "<DeleteResult><Deleted><Key>a</Key><VersionId>v1</VersionId></Deleted></DeleteResult>")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			args := []string{"rm", "--recursive", "--force", "--versions", "b4/bucket/"}
			if mode == "json" {
				args = append([]string{"--json"}, args...)
			}
			got := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			if got.exitCode != 1 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", got.exitCode, got.stdout, got.stderr)
			}
			wantError := "Failed to remove `" + target + "` (versionId=held)."
			if mode == "json" {
				dec := json.NewDecoder(bytes.NewReader(got.stdout))
				want := map[string]string{target: "free", "b4/bucket/a": "v1"}
				var failures int
				for dec.More() {
					var row struct {
						rmMessage
						Error struct{ Message string }
					}
					if err := dec.Decode(&row); err != nil {
						t.Fatal(err)
					}
					switch {
					case row.Status == "error" && row.Error.Message == wantError:
						failures++
					case row.Status == "success" && row.VersionID != "" && want[row.Key] == row.VersionID:
						delete(want, row.Key)
					default:
						t.Fatalf("unexpected result %+v", row)
					}
				}
				if len(want) != 0 || failures != 1 {
					t.Fatalf("missing successes=%v errors=%d", want, failures)
				}
			} else if !bytes.Contains(got.stderr, []byte(wantError)) {
				t.Fatalf("missing rejected key/version in %q", got.stderr)
			}
			if mode == "truncated" || mode == "credentials" {
				if singles.Load() != 1 || batches.Load() != 0 || len(got.stdout) != 0 {
					t.Fatalf("fatal DELETE: singles=%d batches=%d stdout=%q", singles.Load(), batches.Load(), got.stdout)
				}
				return
			}
			if singles.Load() != 2 || batches.Load() != 1 {
				t.Errorf("singles=%d batches=%d", singles.Load(), batches.Load())
			}
			if mode == "text" && (!bytes.Contains(got.stdout, []byte("Removed `"+target+"` (versionId=free).")) ||
				!bytes.Contains(got.stdout, []byte("Removed `b4/bucket/a` (versionId=v1).")) || bytes.Count(got.stdout, []byte("Removed `")) != 2) {
				t.Errorf("unexpected success messages %q", got.stdout)
			}
		})
	}
}

func TestRmWORMFailureCLI(t *testing.T) {
	const wormMessage = "Object is WORM protected and cannot be overwritten"
	// The 1001-version case leaves one eligible tail after two rejections in
	// the first request, including when --non-current drains the final key.
	for _, tc := range []struct {
		name        string
		count, held int
		versions    bool
		batchError  string
	}{
		{name: "text", count: 1005, held: 1},
		{name: "json", count: 1005, held: 1},
		{name: "final-drain", count: 1001, held: 2, versions: true},
		{name: "batch-denied", count: 1005, batchError: wormMessage},
		{name: "truncated-response", count: 1005, batchError: io.ErrUnexpectedEOF.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var removed, rejected, batches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.Method == http.MethodGet && r.URL.Query().Has("versions") && tc.versions:
					start, end := 0, 1000
					if r.URL.Query().Get("key-marker") != "" {
						start, end = 1000, tc.count
					}
					fmt.Fprintf(w, "<ListVersionsResult><IsTruncated>%t</IsTruncated>", end < tc.count)
					if end < tc.count {
						io.WriteString(w, "<NextKeyMarker>object-0999</NextKeyMarker><NextVersionIdMarker>v999</NextVersionIdMarker>")
					}
					for i := start; i < end; i++ {
						fmt.Fprintf(w, "<Version><Key>object-%04d</Key><VersionId>v%d</VersionId><LastModified>2026-11-01T00:00:00Z</LastModified><Size>1</Size></Version>", i, i)
					}
					io.WriteString(w, "</ListVersionsResult>")
				case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
					start, end := 0, 1000
					if r.URL.Query().Get("continuation-token") == "next" {
						start, end = 1000, tc.count
					}
					_, _ = fmt.Fprintf(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>%t</IsTruncated>`, end < tc.count)
					if end < tc.count {
						_, _ = io.WriteString(w, `<NextContinuationToken>next</NextContinuationToken>`)
					}
					for i := start; i < end; i++ {
						_, _ = fmt.Fprintf(w, `<Contents><Key>object-%04d</Key><LastModified>2026-11-01T00:00:00Z</LastModified><Size>1</Size></Contents>`, i)
					}
					_, _ = io.WriteString(w, `</ListBucketResult>`)
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					batches.Add(1)
					if r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
						t.Error("removal bypassed retention")
					}
					if tc.name == "truncated-response" {
						w.Header().Set("Content-Length", "1024")
						io.WriteString(w, "<DeleteResult>")
						return
					}
					if tc.batchError != "" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(w, "<Error><Code>AccessDenied</Code><Message>%s</Message></Error>", wormMessage)
						return
					}
					var request struct {
						Objects []struct {
							Key       string
							VersionID string `xml:"VersionId"`
						} `xml:"Object"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Errorf("decode delete request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = io.WriteString(w, `<DeleteResult>`)
					for _, object := range request.Objects {
						if object.Key == "object-0000" || (tc.held == 2 && object.Key == "object-0001") {
							rejected.Add(1)
							_, _ = fmt.Fprintf(w, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>AccessDenied</Code><Message>%s</Message></Error>`, object.Key, object.VersionID, wormMessage)
						} else {
							removed.Add(1)
							_, _ = fmt.Fprintf(w, `<Deleted><Key>%s</Key><VersionId>%s</VersionId></Deleted>`, object.Key, object.VersionID)
						}
					}
					_, _ = io.WriteString(w, `</DeleteResult>`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			args := []string{"rm", "--recursive", "--force", "b4/bucket/"}
			if tc.versions {
				args = []string{"rm", "--recursive", "--force", "--versions", "--non-current", "b4/bucket/"}
			}
			if tc.name == "json" {
				args = append([]string{"--json"}, args...)
			}
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			if result.exitCode != 1 {
				t.Errorf("exit=%d, want 1; stderr=%s", result.exitCode, result.stderr)
			}
			if tc.batchError != "" {
				if batches.Load() != 1 || len(result.stdout) != 0 || bytes.Count(result.stderr, []byte(tc.batchError)) != 1 {
					t.Errorf("whole-request failure: batches=%d stdout=%s stderr=%s", batches.Load(), result.stdout, result.stderr)
				}
				return
			}
			if int(removed.Load()) != tc.count-tc.held || int(rejected.Load()) != tc.held {
				t.Errorf("removed=%d rejected=%d; independent removals must continue", removed.Load(), rejected.Load())
			}
			lastKey := fmt.Sprintf("b4/bucket/object-%04d", tc.count-1)
			if tc.name != "json" {
				lastMessage := fmt.Sprintf("Removed `%s`.", lastKey)
				if tc.versions {
					lastMessage = fmt.Sprintf("Removed `%s` (versionId=v%d).", lastKey, tc.count-1)
				}
				if strings.Count(string(result.stdout), "Removed `") != tc.count-tc.held ||
					!strings.Contains(string(result.stdout), lastMessage) ||
					strings.Contains(string(result.stdout), "Removed `b4/bucket/object-0000`") ||
					!strings.Contains(string(result.stderr), "b4/bucket/object-0000") ||
					!strings.Contains(string(result.stderr), wormMessage) {
					t.Errorf("missing or incorrect text removal reports; stderr=%s", result.stderr)
				}
				if tc.versions {
					for i := range tc.held {
						want := fmt.Sprintf("`b4/bucket/object-%04d` (versionId=v%d)", i, i)
						if !bytes.Contains(result.stderr, []byte(want)) {
							t.Errorf("missing rejected version %s: %s", want, result.stderr)
						}
					}
				}
				return
			}
			decoder := json.NewDecoder(bytes.NewReader(result.stdout))
			var successes, failures int
			var lastRemoved bool
			for {
				var record struct {
					Status, Key string
					Error       json.RawMessage
				}
				if err := decoder.Decode(&record); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				switch record.Status {
				case "success":
					successes++
					lastRemoved = lastRemoved || record.Key == lastKey
					if record.Key == "b4/bucket/object-0000" {
						t.Error("WORM-protected object reported as removed")
					}
				case "error":
					failures++
					if !bytes.Contains(record.Error, []byte(wormMessage)) || !bytes.Contains(record.Error, []byte("b4/bucket/object-0000")) {
						t.Errorf("missing WORM error: %s", record.Error)
					}
				default:
					t.Errorf("unexpected status: %s", record.Status)
				}
			}
			if successes != tc.count-tc.held || failures != tc.held || !lastRemoved {
				t.Errorf("successes=%d failures=%d lastRemoved=%t", successes, failures, lastRemoved)
			}
		})
	}
}

// Before rm can queue key 1002, the SDK must have received the first batch's
// results. A later LIST failure must discard the queued partial batch.
func TestRmLateListingFailure(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			start, end, next := 0, 1000, "tail"
			switch r.URL.Query().Get("continuation-token") {
			case "tail":
				start, end, next = 1000, 1002, "fail"
			case "fail":
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>listing stopped</Message></Error>")
				return
			}
			fmt.Fprintf(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken>", next)
			for i := start; i < end; i++ {
				fmt.Fprintf(w, "<Contents><Key>k%04d</Key><LastModified>2026-11-01T00:00:00Z</LastModified></Contents>", i)
			}
			io.WriteString(w, "</ListBucketResult>")
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			if posts.Add(1) != 1 {
				t.Error("listing failure flushed the partial delete batch")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, "<DeleteResult>")
			for i := range 1000 {
				fmt.Fprintf(w, "<Deleted><Key>k%04d</Key></Deleted>", i)
			}
			io.WriteString(w, "</DeleteResult>")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "rm", "--recursive", "--force", "b4/bucket/")
	reports := bytes.Count(result.stdout, []byte("Removed `"))
	if result.exitCode != 1 || posts.Load() != 1 || reports != 1000 || !bytes.Contains(result.stderr, []byte("listing stopped")) {
		t.Fatalf("exit=%d posts=%d reports=%d stderr=%s", result.exitCode, posts.Load(), reports, result.stderr)
	}
}

type rmWaitingListingClient struct {
	*S3Client
	done chan struct{}
}

func (c *rmWaitingListingClient) List(ctx context.Context, _ ListOptions) <-chan *ClientContent {
	out := make(chan *ClientContent)
	go func() {
		defer close(out)
		defer close(c.done)
		// One XML-incompatible key initiates a DELETE while the next page waits.
		out <- &ClientContent{URL: *newClientURL(c.targetURL.String() + "a\fb"), Time: time.Now()}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		// S3 List can already be committed to sending its terminal result.
		out <- &ClientContent{Err: probe.NewError(io.ErrUnexpectedEOF)}
	}()
	return out
}

func TestRmFatalDeleteReleasesListing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "<Error><Code>InvalidAccessKeyId</Code><Message>bad credentials</Message></Error>")
	}))
	defer server.Close()
	c := &rmWaitingListingClient{newSDKRegressionClient(t, server), make(chan struct{})}
	c.targetURL = newClientURL(server.URL + "/bucket/")
	oldNew, oldLoad := S3New, loadMcConfig
	defer func() { S3New, loadMcConfig = oldNew, oldLoad }()
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Setenv("MC_HOST_rmlist", server.URL)
	S3New = func(*Config) (Client, *probe.Error) { return c, nil }
	var err error
	out := captureCommandJSON(t, func() {
		err = listAndRemove("rmlist/bucket/", removeOpts{isForce: true, isRecursive: true})
	})
	if err == nil || !strings.Contains(out, "bad credentials") {
		t.Fatalf("status=%v output=%s", err, out)
	}
	select {
	case <-c.done:
	default:
		t.Fatal("LIST still blocked after rm returned")
	}
}

// Exercise the error-only listing contract independently of directory records
// emitted by the filesystem walker.
type rmDeniedListingClient struct{ Client }

func (rmDeniedListingClient) List(context.Context, ListOptions) <-chan *ClientContent {
	ch := make(chan *ClientContent, 1)
	ch <- &ClientContent{Err: probe.NewError(PathInsufficientPermission{Path: "denied"})}
	close(ch)
	return ch
}

func (rmDeniedListingClient) Remove(_ context.Context, _, _, _, _ bool, entries <-chan *ClientContent) <-chan RemoveResult {
	results := make(chan RemoveResult)
	go func() {
		defer close(results)
		for range entries {
		}
	}()
	return results
}

func TestRmForceErrorOnlyListing(t *testing.T) {
	oldNew, oldLoad := S3New, loadMcConfig
	defer func() { S3New, loadMcConfig = oldNew, oldLoad }()
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	t.Setenv("MC_HOST_rmdenied", "http://access:secret@localhost")
	S3New = func(*Config) (Client, *probe.Error) { return rmDeniedListingClient{}, nil }
	for _, dryRun := range []bool{false, true} {
		captureCommandJSON(t, func() {
			err := listAndRemove("rmdenied/bucket/", removeOpts{isForce: true, isRecursive: true, isFake: dryRun})
			if err == nil {
				t.Errorf("dryRun=%v: --force erased a listing failure", dryRun)
			}
		})
	}
}

func TestRmIncompleteReceipts(t *testing.T) {
	var aborted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("uploads"):
			_, _ = io.WriteString(w, "<ListMultipartUploadsResult><Bucket>bucket</Bucket><Upload><Key>first</Key><UploadId>A</UploadId><Initiated>2026-01-01T00:00:00Z</Initiated></Upload><Upload><Key>second</Key><UploadId>B</UploadId><Initiated>2026-01-01T00:00:00Z</Initiated></Upload></ListMultipartUploadsResult>")
		case r.Method == http.MethodDelete && r.URL.Path == "/bucket/first" && r.URL.Query().Get("uploadId") == "A":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>access denied</Message></Error>")
		case r.Method == http.MethodDelete && r.URL.Path == "/bucket/second" && r.URL.Query().Get("uploadId") == "B":
			aborted.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "rm", "--incomplete", "--recursive", "--force", "b4/bucket/")
	if r.exitCode != 1 || aborted.Load() != 1 || !bytes.Contains(r.stdout, []byte("b4/bucket/second")) || !strings.Contains(string(r.stdout)+string(r.stderr), "b4/bucket/first") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestRmSingleRewind(t *testing.T) {
	const cutoff = "2026-01-02T00:00:00Z"
	const current = "<Version><Key>doc</Key><VersionId>new</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified></Version>"
	const older = "<Version><Key>doc</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>"
	const sibling = "<Version><Key>doc.old</Key><VersionId>other</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified></Version>"
	const deleted = "<DeleteMarker><Key>doc</Key><VersionId>gone</VersionId><LastModified>2026-01-01T12:00:00Z</LastModified></DeleteMarker>"
	for _, tc := range []struct {
		name, entries           string
		stdin, preview, wantErr bool
	}{
		{"exact", current + older + sibling, false, false, false},
		{"stdin", current + older, true, false, false},
		{"preview", current + older, false, true, false},
		{"missing", current, false, false, true},
		{"sibling", current + sibling, false, false, true},
		{"deleted", current + deleted + older, false, false, true},
		{"no-version", strings.Replace(older, "<VersionId>old</VersionId>", "", 1), false, false, true},
		{"bad-request", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes, lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
					lists.Add(1)
					if r.URL.Query().Get("prefix") != "doc" {
						t.Errorf("wrong prefix %s", r.URL)
					}
					if tc.name == "bad-request" {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, "<Error><Code>InvalidArgument</Code></Error>")
						return
					}
					fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.entries)
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					deletes.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Contains(body, []byte("<Key>doc</Key><VersionId>old</VersionId>")) || bytes.Count(body, []byte("<Object>")) != 1 {
						t.Errorf("wrong delete: %s, %v", body, err)
					}
					fmt.Fprint(w, "<DeleteResult><Deleted><Key>doc</Key><VersionId>old</VersionId></Deleted></DeleteResult>")
				case r.Method == http.MethodHead:
					w.Header().Set("Last-Modified", "Sat, 03 Jan 2026 00:00:00 GMT")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			args := []string{"--json", "rm", "--rewind", cutoff}
			if tc.preview {
				args = append(args, "--dry-run")
			}
			if tc.stdin {
				args = append(args, "--force", "--stdin")
			} else {
				args = append(args, "b4/bucket/doc")
			}
			c := cliCommand(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
			if tc.stdin {
				c.Stdin = strings.NewReader("b4/bucket/doc\n")
			}
			var out bytes.Buffer
			c.Stdout, c.Stderr = &out, &out
			exit := cliExitCode(t, c)
			var wantDeletes int32
			if !tc.preview && !tc.wantErr {
				wantDeletes = 1
			}
			if (exit != 0) != tc.wantErr || deletes.Load() != wantDeletes || lists.Load() != 1 {
				t.Fatalf("exit=%d lists=%d deletes=%d %s", exit, lists.Load(), deletes.Load(), &out)
			}
			if !tc.wantErr {
				var msg rmMessage
				if err := json.Unmarshal(out.Bytes(), &msg); err != nil || msg.VersionID != "old" || msg.DryRun != tc.preview {
					t.Fatalf("unexpected receipt: %s", &out)
				}
			}
		})
	}
}

func TestRmRewindUnsupported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "report")
	for _, flags := range [][]string{nil, {"--force", "--purge"}, {"--incomplete"}} {
		if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		args := append([]string{"--json", "rm", "--rewind", "7d"}, flags...)
		r := runCLI(t, "", nil, append(args, file)...)
		if b, err := os.ReadFile(file); r.exitCode == 0 || err != nil || string(b) != "keep" || !bytes.Contains(r.stdout, []byte("--rewind")) {
			t.Errorf("flags=%v exit=%d content=%q err=%v %s %s", flags, r.exitCode, b, err, r.stdout, r.stderr)
		}
	}
}

func TestRmRejectsLocalVersionSelectors(t *testing.T) {
	for _, tc := range []struct {
		name             string
		flags            []string
		directory, stdin bool
	}{
		{"recursive rewind", []string{"-r", "--rewind=365d"}, true, false},
		{"all versions", []string{"-r", "--versions"}, true, false},
		{"single version", []string{"--vid=v1"}, false, false},
		{"stdin", []string{"--version-id=null"}, false, true},
		{"recursive stdin", []string{"-r", "--rewind=1d"}, true, true},
		{"preview", []string{"--dry-run", "-r", "--rewind=1d"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "today")
			if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			target := file
			if tc.directory {
				target = dir + string(os.PathSeparator)
			}
			args := append([]string{"--json", "rm", "--force"}, tc.flags...)
			if tc.stdin {
				args = append(args, "--stdin")
			} else {
				args = append(args, target)
			}
			c := cliCommand(t, "", nil, args...)
			if tc.stdin {
				c.Stdin = strings.NewReader(target + "\n")
			}
			var out bytes.Buffer
			c.Stdout, c.Stderr = &out, &out
			exit := cliExitCode(t, c)
			if b, err := os.ReadFile(file); exit != 1 || err != nil || string(b) != "keep" || !strings.Contains(out.String(), "S3") {
				t.Fatalf("exit=%d content=%q err=%v output=%s", exit, b, err, &out)
			}
		})
	}
}

func TestRmChecksAllVersionTargetsBeforeRemoving(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "rm", "--rewind=1d", "b4/bucket/key", t.TempDir())
	if r.exitCode != 1 || requests.Load() != 0 || !bytes.Contains(r.stdout, []byte("--rewind")) {
		t.Fatalf("exit=%d requests=%d %s", r.exitCode, requests.Load(), r.stdout)
	}
}

func TestRmVersionSelectionAndReceipts(t *testing.T) {
	const marker = "<DeleteMarker><Key>doc</Key><VersionId>gone</VersionId><LastModified>2026-01-03T00:00:00Z</LastModified><IsLatest>true</IsLatest></DeleteMarker>"
	const older = "<Version><Key>doc</Key><VersionId>earlier</VersionId><LastModified>2026-01-02T00:00:00Z</LastModified></Version>"
	const other = "<Version><Key>doc.old</Key><VersionId>null</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><IsLatest>true</IsLatest></Version>"
	const rewind = "--rewind=2026-01-04T00:00:00Z"
	const history = marker + older + other
	const future = "<Version><Key>doc</Key><VersionId>new</VersionId><LastModified>2099-01-01T00:00:00Z</LastModified><IsLatest>true</IsLatest></Version>"
	const undated = "<Version><Key>doc</Key><VersionId>null</VersionId></Version>"
	type version struct{ key, id string }
	removed := version{"doc", "gone"}
	body := version{"doc", "earlier"}
	sibling := version{"doc.old", "null"}
	for _, tc := range []struct {
		name, listing string
		flags         []string
		want          map[version]bool
		fail          bool
	}{
		{"snapshot", history, []string{"-r", rewind}, map[version]bool{sibling: false}, false},
		{"hidden", marker + older, []string{"-r", rewind}, nil, false},
		{"exact history", history, []string{"--versions"}, map[version]bool{removed: true, body: false}, false},
		{"sibling only", other, []string{"--versions"}, nil, false},
		{"no implicit cutoff", future + older + other, []string{"--versions"}, map[version]bool{{"doc", "new"}: false, body: false}, false},
		{"delayed stdin", future + older + other, []string{"--versions", "--stdin"}, map[version]bool{{"doc", "new"}: false, body: false}, false},
		{"undated", undated, []string{"--versions"}, map[version]bool{{"doc", "null"}: false}, false},
		{"explicit cutoff", future + older, []string{"--versions", rewind}, map[version]bool{body: false}, false},
		{"undated rewind", undated, []string{"--versions", rewind}, nil, true},
		{"undated older", undated, []string{"--versions", "--older-than=1d"}, nil, true},
		{"undated newer", undated, []string{"--versions", "--newer-than=1d"}, nil, true},
		{"missing version ID", "<Version><Key>doc</Key></Version>", []string{"--versions"}, nil, true},
		{"explicit marker", "", []string{"--vid=gone"}, map[version]bool{removed: true}, false},
		{"all", history, []string{"-r", rewind, "--versions"}, map[version]bool{removed: true, body: false, sibling: false}, false},
		{"non-current", history, []string{"-r", "--versions", "--non-current"}, map[version]bool{removed: true, body: false}, false},
		{"same ID on different keys", strings.Replace(history, ">gone<", ">null<", 1), []string{"-r", "--versions"}, map[version]bool{{"doc", "null"}: true, body: false, sibling: false}, false},
		{"no id", strings.Replace(other, "<VersionId>null</VersionId>", "", 1), []string{"-r", rewind}, nil, true},
		{"unsupported", "unsupported", []string{"-r", rewind}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			ready := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && q.Has("versions"):
					if q.Get("prefix") == "ready" {
						ready <- struct{}{}
						fmt.Fprint(w, "<ListVersionsResult/>")
						return
					}
					if tc.listing == "unsupported" {
						w.WriteHeader(http.StatusNotImplemented)
						fmt.Fprint(w, "<Error><Code>NotImplemented</Code></Error>")
						return
					}
					fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", tc.listing)
				case r.Method == http.MethodHead && q.Get("versionId") == "gone":
					w.Header().Set("X-Amz-Delete-Marker", "true")
					w.Header().Set("X-Amz-Version-Id", "gone")
					w.WriteHeader(http.StatusMethodNotAllowed)
				case r.Method == http.MethodPost && q.Has("delete"):
					posts.Add(1)
					var req struct {
						Objects []struct {
							Key string
							ID  string `xml:"VersionId"`
						} `xml:"Object"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return
					}
					fmt.Fprint(w, "<DeleteResult>")
					// Some servers acknowledge a removed marker with just key and
					// version. Return results in the reverse of the request order.
					for i := len(req.Objects) - 1; i >= 0; i-- {
						obj := req.Objects[i]
						if _, ok := tc.want[version{obj.Key, obj.ID}]; !ok {
							t.Errorf("unexpected delete %+v", obj)
						}
						fmt.Fprintf(w, "<Deleted><Key>%s</Key><VersionId>%s</VersionId></Deleted>", obj.Key, obj.ID)
					}
					fmt.Fprint(w, "</DeleteResult>")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			for _, preview := range []bool{true, false} {
				args := append([]string{"--json", "rm", "--force"}, tc.flags...)
				if preview {
					args = append(args, "--dry-run")
				}
				var r cliResult
				env := []string{"MC_REGION=us-east-1"}
				if tc.name == "delayed stdin" {
					// Release the second line only after the process has parsed
					// its flags and listed the first. Do not rely on a sleep.
					cmd := cliCommand(t, srv.URL, env, args...)
					in, err := cmd.StdinPipe()
					if err != nil {
						t.Fatal(err)
					}
					go func() {
						defer in.Close()
						if _, err := io.WriteString(in, "b4/bucket/ready\n"); err != nil {
							return
						}
						select {
						case <-ready:
							_, _ = io.WriteString(in, "b4/bucket/doc\n")
						case <-t.Context().Done():
						}
					}()
					var out, stderr bytes.Buffer
					cmd.Stdout, cmd.Stderr = &out, &stderr
					r.exitCode = cliExitCode(t, cmd)
					r.stdout, r.stderr = out.Bytes(), stderr.Bytes()
				} else {
					r = runCLI(t, srv.URL, env, append(args, "b4/bucket/doc")...)
				}
				wantPosts := int32(0)
				if !preview && len(tc.want) > 0 {
					wantPosts = 1
				}
				if (r.exitCode != 0) != tc.fail || posts.Load() != wantPosts {
					t.Fatalf("preview=%t exit=%d posts=%d output=%s %s", preview, r.exitCode, posts.Load(), r.stdout, r.stderr)
				}
				if tc.fail {
					if tc.listing == undated && !bytes.Contains(r.stdout, []byte("missing modification time")) {
						t.Fatalf("missing time diagnostic: %s", r.stdout)
					}
					continue
				}
				seen := make(map[version]bool)
				for line := range bytes.Lines(r.stdout) {
					var msg struct {
						Status, Key, VersionID                    string
						ModTime                                   *time.Time
						DryRun, DeleteMarker, RemovedDeleteMarker bool
					}
					if err := json.Unmarshal(line, &msg); err != nil {
						t.Fatal(err)
					}
					v := version{strings.TrimPrefix(msg.Key, "b4/bucket/"), msg.VersionID}
					if preview && tc.listing == undated && msg.ModTime != nil {
						t.Errorf("incorrect modification time for %q: %v", msg.VersionID, msg.ModTime)
					}
					marker, ok := tc.want[v]
					if msg.Status != "success" || msg.DryRun != preview || msg.DeleteMarker != marker || msg.RemovedDeleteMarker != marker ||
						!ok || seen[v] || msg.Key != "b4/bucket/"+v.key {
						t.Fatalf("unexpected receipt %s", line)
					}
					seen[v] = true
				}
				if len(seen) != len(tc.want) {
					t.Fatalf("missing receipts, got %s want %v", r.stdout, tc.want)
				}
			}
		})
	}
}

func TestLocalRemoveTrailingSlash(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
	// Other callers of Remove may not have run the CLI preflight.
	missing := filepath.Join(dir, "missing") + string(filepath.Separator)
	if err := deleteFile(missing, missing); err != nil {
		t.Fatalf("already absent: %v", err)
	}
	for _, name := range []string{link, target} {
		path := name + string(filepath.Separator)
		if err := deleteFile(path, path); (err == nil) != (name == target) {
			t.Fatalf("deleteFile(%q): %v", path, err)
		}
		if name == link {
			if _, err := os.Stat(link); err != nil {
				t.Fatalf("link or referent removed: %v", err)
			}
		}
	}
}

func TestRmLocalSymlinkTarget(t *testing.T) {
	for _, kind := range []string{"empty directory", "nonempty directory", "file", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			target, link := filepath.Join(root, "target"), filepath.Join(root, "link")
			var keep string
			switch kind {
			case "empty directory", "nonempty directory":
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				if kind == "nonempty directory" {
					keep = filepath.Join(target, "child")
				}
			case "file":
				keep = target
			}
			if keep != "" {
				if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("cannot create symlink: %v", err)
				}
				t.Fatal(err)
			}
			check := func(removed bool) {
				t.Helper()
				info, err := os.Lstat(link)
				if removed && !os.IsNotExist(err) || !removed && (err != nil || info.Mode()&os.ModeSymlink == 0) {
					t.Fatalf("link removed=%t, info=%v err=%v", removed, info, err)
				}
				if _, err := os.Stat(target); (kind == "dangling") != os.IsNotExist(err) {
					t.Fatalf("referent changed: %v", err)
				}
				if keep != "" {
					if data, err := os.ReadFile(keep); err != nil || string(data) != "keep" {
						t.Fatalf("referent data=%q err=%v", data, err)
					}
				}
			}
			for _, flags := range [][]string{{"--force", "--purge", "--dry-run"}, {"--force", "--purge"}} {
				args := append([]string{"--json", "rm"}, flags...)
				r := runCLI(t, "", nil, append(args, link+string(filepath.Separator))...)
				if r.exitCode != 1 {
					t.Errorf("flags=%v exit=%d stdout=%s stderr=%s", flags, r.exitCode, r.stdout, r.stderr)
				}
				check(false)
			}
			for _, slash := range []bool{true, false} {
				for _, preview := range []bool{true, false} {
					args := []string{"--json", "rm"}
					if preview {
						args = append(args, "--dry-run")
					}
					path := link
					if slash {
						path += string(filepath.Separator)
					}
					r := runCLI(t, "", nil, append(args, path)...)
					if (r.exitCode != 0) != slash {
						t.Errorf("slash=%t preview=%t exit=%d stdout=%s stderr=%s", slash, preview, r.exitCode, r.stdout, r.stderr)
					} else if !slash {
						var msg rmMessage
						if err := json.Unmarshal(r.stdout, &msg); err != nil || msg.Status != "success" || msg.DryRun != preview || filepath.Base(msg.Key) != "link" || os.IsPathSeparator(msg.Key[len(msg.Key)-1]) {
							t.Errorf("wrong link receipt %s: %v", r.stdout, err)
						}
					}
					check(!slash && !preview)
				}
			}
		})
	}
}
