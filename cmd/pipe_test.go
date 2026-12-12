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

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func TestPreparePipeReader(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		reader, size, err := preparePipeReader(strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		if size != 0 {
			t.Fatalf("stream size = %d, want 0", size)
		}
		contents, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if len(contents) != 0 {
			t.Fatalf("empty stream returned %d byte(s)", len(contents))
		}
	})

	t.Run("non-empty", func(t *testing.T) {
		reader, size, err := preparePipeReader(strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		if size != -1 {
			t.Fatalf("stream size = %d, want -1", size)
		}
		contents, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if string(contents) != "payload" {
			t.Fatalf("stream contents = %q, want payload", contents)
		}
	})

	t.Run("read error", func(t *testing.T) {
		wantErr := errors.New("read failure")
		_, _, err := preparePipeReader(iotest.ErrReader(wantErr))
		if !errors.Is(err, wantErr) {
			t.Fatalf("preparePipeReader() error = %v, want %v", err, wantErr)
		}
	})
}

// A zero-length upload carries no trailer, so the pinned SDK's trailer gate
// (contentLength > 0) drops an explicitly requested checksum unless mc supplies
// it as a plain header instead. TestEmptyPipeRetainsExplicitChecksum guards
// (*S3Client).Put's size==0 header fallback for the `pipe` path with CRC32C
// and SHA256.
func TestEmptyPipeRetainsExplicitChecksum(t *testing.T) {
	for _, algorithm := range []struct{ name, header, value string }{
		{"CRC32C", "X-Amz-Checksum-Crc32c", "AAAAAA=="},
		{"SHA256", "X-Amz-Checksum-Sha256", "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="},
	} {
		t.Run(algorithm.name, func(t *testing.T) {
			var mu sync.Mutex
			var checksum string
			var puts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Query().Has("location") {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
					return
				}
				if r.Method != http.MethodPut || r.URL.Path != "/archive/empty" || r.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				puts++
				checksum = r.Header.Get(algorithm.header)
				if checksum == "" {
					checksum = r.Trailer.Get(algorithm.header)
				}
				mu.Unlock()
				w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			}))
			defer server.Close()
			result := runCLI(t, server.URL, nil, "pipe", "--checksum", algorithm.name, "b4/archive/empty")
			if result.exitCode != 0 {
				t.Fatalf("pipe exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			mu.Lock()
			defer mu.Unlock()
			if puts != 1 || checksum != algorithm.value {
				t.Fatalf("empty pipe requested %s: PUTs=%d, checksum=%q; want one regular PUT with %q", algorithm.name, puts, checksum, algorithm.value)
			}
		})
	}

	// Object lock only supplies the implicit MD5 default. An explicit
	// checksum must reach the PUT on both ordinary and locked buckets.
	for _, tc := range []struct {
		name, algorithm, header, value string
		lock                           bool
	}{
		{"CRC32C-cp", "CRC32C", "X-Amz-Checksum-Crc32c", "AAAAAA==", false},
		{"locked-SHA256", "SHA256", "X-Amz-Checksum-Sha256", "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=", true},
		{"locked-default", "", "Content-MD5", "1B2M2Y8AsgTpgAmY7PhCfg==", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var checksum string
			var puts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && q.Has("location"):
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
					return
				case r.Method == http.MethodGet && q.Has("object-lock"):
					if tc.lock {
						w.Header().Set("Content-Type", "application/xml")
						_, _ = io.WriteString(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>")
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
					return
				case r.Method == http.MethodHead && r.URL.Path == "/archive/empty":
					w.WriteHeader(http.StatusNotFound)
					return
				case r.Method == http.MethodGet && q.Get("list-type") == "2":
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
						`<Name>archive</Name><Prefix>`+q.Get("prefix")+`</Prefix><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
					return
				case r.Method == http.MethodPut && r.URL.Path == "/archive/empty" && r.URL.RawQuery == "":
					_, _ = io.Copy(io.Discard, r.Body)
					mu.Lock()
					puts++
					checksum = r.Header.Get(tc.header)
					if checksum == "" {
						checksum = r.Trailer.Get(tc.header)
					}
					mu.Unlock()
					w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
					return
				}
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer server.Close()

			t.Chdir(t.TempDir())
			emptyFile := "empty"
			if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			args := []string{"--json", "cp"}
			if tc.algorithm != "" {
				args = append(args, "--checksum", tc.algorithm)
			}
			result := runCLI(t, server.URL, nil, append(args, emptyFile, "b4/archive/empty")...)
			if result.exitCode != 0 {
				t.Fatalf("cp exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			mu.Lock()
			defer mu.Unlock()
			if puts != 1 || checksum != tc.value {
				t.Fatalf("empty cp: PUTs=%d, %s=%q; want one regular PUT with %q", puts, tc.header, checksum, tc.value)
			}
		})
	}
}

// runPipeCLI streams stdin into a real mcli subprocess whose stdout is a pipe,
// which is what a redirect or a shell pipeline looks like to the process. It
// reuses the shared CLI harness, so the child runs Main with a clean
// MC_* environment; the endpoint is never contacted because the target is a
// local path.
func runPipeCLI(t *testing.T, stdin io.Reader, args ...string) cliResult {
	t.Helper()
	command := cliCommand(t, "http://127.0.0.1:1", nil, args...)
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	exitCode := cliExitCode(t, command)
	return cliResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), exitCode: exitCode}
}

// trickleReader hands out its payload a few bytes at a time with a pause in
// between, so the progress bar has time to redraw during the upload. Without
// it a local target finishes inside one refresh interval and the absence of
// bar frames would prove nothing.
type trickleReader struct {
	chunks [][]byte
	pause  time.Duration
}

func (r *trickleReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.pause)
	n := copy(p, r.chunks[0])
	r.chunks = r.chunks[1:]
	return n, nil
}

// TestPipeOutputContract pins what `mcli pipe` writes to a stdout that is not
// a terminal: the summary, in the form the flags ask for, and nothing else.
// Progress redraws belong to the terminal UI and must not reach a captured
// stream, which is the rule pgsty/mc#5 settled for this global.
func TestPipeOutputContract(t *testing.T) {
	const payload = "silo pipe output contract"

	// Main raises quiet for a stdout with no window size on every platform but
	// Windows, so only there does a run without an explicit flag depend on it.
	autoQuiet := runtime.GOOS != "windows"

	for _, tc := range []struct {
		name     string
		appFlags []string
		cmdFlags []string
		wantJSON bool
		wantText bool
		explicit bool // a flag suppresses the bar without help from auto-quiet
	}{
		{name: "no flags", wantText: true},
		{name: "json before command", appFlags: []string{"--json"}, wantJSON: true, explicit: true},
		{name: "json after command", cmdFlags: []string{"--json"}, wantJSON: true, explicit: true},
		{name: "quiet before command", appFlags: []string{"--quiet"}, wantText: true, explicit: true},
		{name: "quiet after command", cmdFlags: []string{"--quiet"}, wantText: true, explicit: true},
		{name: "explicit json false", cmdFlags: []string{"--json=false"}, wantText: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "object")
			args := append([]string{}, tc.appFlags...)
			args = append(args, "pipe")
			args = append(args, tc.cmdFlags...)
			args = append(args, target)

			result := runPipeCLI(t, strings.NewReader(payload), args...)
			if result.exitCode != 0 {
				t.Fatalf("exit code %d, want 0; stderr=%s", result.exitCode, result.stderr)
			}
			if got, e := os.ReadFile(target); e != nil || string(got) != payload {
				t.Fatalf("target = %q, %v; want %q", got, e, payload)
			}
			if (tc.explicit || autoQuiet) && bytes.ContainsRune(result.stdout, '\r') {
				t.Fatalf("progress redraw reached a captured stdout: %q", result.stdout)
			}
			switch {
			case tc.wantJSON:
				var msg pipeMessage
				if e := json.Unmarshal(bytes.TrimSpace(result.stdout), &msg); e != nil {
					t.Fatalf("stdout is not one JSON document: %v in %q", e, result.stdout)
				}
				if msg.Status != "success" || msg.Size != int64(len(payload)) {
					t.Fatalf("JSON summary = %+v, want success and %d bytes", msg, len(payload))
				}
			case tc.wantText:
				if !strings.Contains(string(result.stdout), "bytes -> ") {
					t.Fatalf("stdout %q does not carry the human summary", result.stdout)
				}
			}
		})
	}

	t.Run("no redraw during a slow upload", func(t *testing.T) {
		if !autoQuiet {
			t.Skip("Main does not raise auto-quiet on this platform, so the bar is expected here")
		}
		target := filepath.Join(t.TempDir(), "object")
		stdin := &trickleReader{
			chunks: [][]byte{[]byte("aaaa"), []byte("bbbb"), []byte("cccc")},
			pause:  400 * time.Millisecond,
		}
		result := runPipeCLI(t, stdin, "pipe", target)
		if result.exitCode != 0 {
			t.Fatalf("exit code %d, want 0; stderr=%s", result.exitCode, result.stderr)
		}
		if n := bytes.Count(result.stdout, []byte{'\r'}); n != 0 {
			t.Fatalf("%d progress redraws reached a captured stdout: %q", n, result.stdout)
		}
		if got, e := os.ReadFile(target); e != nil || string(got) != "aaaabbbbcccc" {
			t.Fatalf("target = %q, %v", got, e)
		}
	})
}
