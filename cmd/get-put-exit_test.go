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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetPutFailureExitStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, status := "AccessDenied", http.StatusForbidden
		if r.URL.Path == "/bucket/missing" {
			code, status = "NoSuchKey", http.StatusNotFound
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("X-Minio-Error-Code", code)
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}))
	defer server.Close()
	source := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(source, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"default", "quiet", "json"} {
		for _, tc := range []struct {
			name      string
			args      []string
			errorType string
		}{
			{"get local source", []string{"get", source, filepath.Join(t.TempDir(), "out")}, "error"},
			{"put missing source", []string{"put", source + "-missing", "b4/bucket/object"}, "error"},
			{"get missing object", []string{"get", "b4/bucket/missing", filepath.Join(t.TempDir(), "out")}, "fatal"},
			{"get denied transfer", []string{"get", "b4/bucket/denied", filepath.Join(t.TempDir(), "out")}, "fatal"},
			{"put denied transfer", []string{"put", source, "b4/bucket/denied"}, "fatal"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				args := append([]string{}, tc.args...)
				if mode != "default" {
					args = append([]string{"--" + mode}, args...)
				}
				result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
				if result.exitCode != 1 {
					t.Errorf("exit = %d, want 1; stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
				}
				combined := string(result.stdout) + string(result.stderr)
				if strings.Contains(combined, "Invalid command usage") {
					t.Errorf("transfer error reported as command usage: %s", combined)
				}
				if mode == "json" {
					decoder := json.NewDecoder(bytes.NewReader(result.stdout))
					errors, records := 0, 0
					var record struct {
						Status string `json:"status"`
						Total  *int64 `json:"total"`
						Error  struct {
							Type string `json:"type"`
						} `json:"error"`
					}
					for {
						if err := decoder.Decode(&record); err == io.EOF {
							break
						} else if err != nil {
							t.Fatalf("invalid JSON: %s (%v)", result.stdout, err)
						}
						records++
						if record.Total != nil {
							t.Errorf("failed transfer emitted success statistics: %s", result.stdout)
						}
						if record.Status == "error" {
							errors++
						}
					}
					// Only put may emit a transfer-start record before the error.
					singleError := tc.args[0] == "get" || tc.errorType == "error"
					if errors != 1 || record.Status != "error" || record.Error.Type != tc.errorType || (singleError && records != 1) {
						t.Errorf("wrong error contract: %s", result.stdout)
					}
					if len(result.stderr) != 0 {
						t.Errorf("JSON stderr = %s", result.stderr)
					}
				} else if len(result.stderr) == 0 {
					t.Error("missing error diagnostic")
				}
			})
		}
	}
}

func TestGetPutSuccessfulTransfers(t *testing.T) {
	for _, data := range [][]byte{[]byte("ordinary payload\n"), {}} {
		for _, mode := range []string{"default", "quiet", "json"} {
			t.Run(fmt.Sprintf("%s/%d bytes", mode, len(data)), func(t *testing.T) {
				var mu sync.Mutex
				var uploaded []byte
				var puts int
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/bucket/object" {
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Last-Modified", time.Unix(100, 0).UTC().Format(http.TimeFormat))
					w.Header().Set("ETag", `"test-etag"`)
					switch r.Method {
					case http.MethodPut:
						var reader io.Reader = r.Body
						if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
							reader = httputil.NewChunkedReader(reader)
						}
						body, err := io.ReadAll(reader)
						if err != nil {
							t.Error(err)
						}
						mu.Lock()
						uploaded = body
						puts++
						mu.Unlock()
					case http.MethodGet, http.MethodHead:
						w.Header().Set("Content-Length", fmt.Sprint(len(data)))
						if r.Method == http.MethodGet {
							_, _ = w.Write(data)
						}
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusMethodNotAllowed)
					}
				}))
				defer server.Close()
				source, target := filepath.Join(t.TempDir(), "input"), filepath.Join(t.TempDir(), "output")
				if err := os.WriteFile(source, data, 0o600); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{{"put", source, "b4/bucket/object"}, {"get", "b4/bucket/object", target}} {
					if mode != "default" {
						args = append([]string{"--" + mode}, args...)
					}
					result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
					if result.exitCode != 0 {
						t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
					}
				}
				got, err := os.ReadFile(target)
				if err != nil || !bytes.Equal(got, data) {
					t.Errorf("download = %q, err=%v, want %q", got, err, data)
				}
				mu.Lock()
				defer mu.Unlock()
				if puts != 1 || !bytes.Equal(uploaded, data) {
					t.Errorf("PUT count=%d body=%q, want %q", puts, uploaded, data)
				}
			})
		}
	}
}

func TestGetJSON(t *testing.T) {
	for _, tc := range []struct {
		name, data, version                      string
		directory, chunked, failWrite, truncated bool
	}{
		{name: "file", data: "hello"},
		{name: "empty"},
		{name: "uppercase UUID", data: "previous", version: "950F925B-144F-49BB-9AD9-4DB5644A1F27"},
		{name: "saved version into directory", data: "older contents", version: "old", directory: true},
		{name: "unknown length", data: strings.Repeat("chunk", 16384), chunked: true},
		{name: "short response", data: "part", truncated: true},
		{name: "local rename failure", data: "hello", directory: true, failWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/bucket/blob" || r.URL.Query().Get("versionId") != tc.version {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Last-Modified", time.Unix(100, 0).UTC().Format(http.TimeFormat))
				w.Header().Set("ETag", `"test-etag"`)
				if tc.version != "" {
					w.Header().Set("X-Amz-Version-Id", strings.ToLower(tc.version))
				}
				if tc.chunked {
					w.(http.Flusher).Flush()
				} else if tc.truncated {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.data)+1))
				} else {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.data)))
				}
				_, _ = io.WriteString(w, tc.data)
			}))
			defer server.Close()

			dir := t.TempDir()
			target := filepath.Join(dir, "download")
			output := target
			if tc.directory {
				target, output = dir, filepath.Join(dir, "blob")
			}
			if tc.failWrite {
				// The temporary file is fully written before rename fails.
				if err := os.Mkdir(output, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--json", "get"}
			if tc.version != "" {
				args = append(args, "--version-id", tc.version)
			}
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/blob", target)...)
			if requests.Load() != 1 || len(result.stderr) != 0 {
				t.Fatalf("requests=%d stdout=%s stderr=%s", requests.Load(), result.stdout, result.stderr)
			}
			if tc.failWrite || tc.truncated {
				var record struct{ Status string }
				if result.exitCode != 1 || json.Unmarshal(result.stdout, &record) != nil || record.Status != "error" {
					t.Fatalf("want only a transfer error, exit=%d stdout=%s", result.exitCode, result.stdout)
				}
				if _, err := os.Stat(output); tc.truncated && !os.IsNotExist(err) {
					t.Errorf("short response published a file, stat error: %v", err)
				}
				return
			}
			got, err := os.ReadFile(output)
			if result.exitCode != 0 || err != nil || string(got) != tc.data {
				t.Fatalf("exit=%d download=%d bytes err=%v stdout=%s", result.exitCode, len(got), err, result.stdout)
			}

			decoder := json.NewDecoder(bytes.NewReader(result.stdout))
			object := copyMessage{Size: -1, TotalSize: -1}
			summary := accountStat{Total: -1, Transferred: -1}
			if decoder.Decode(&object) != nil || decoder.Decode(&summary) != nil || decoder.Decode(new(any)) != io.EOF {
				t.Fatalf("want object and summary, got %s", result.stdout)
			}
			size := int64(len(tc.data))
			if object.Status != "success" || object.Source != "b4/bucket/blob" || object.Target != filepath.ToSlash(output) ||
				object.TotalCount != 1 || object.Size != size || object.TotalSize != size ||
				summary.Status != "success" || summary.Total != size || summary.Transferred != size {
				t.Errorf("want one object and %d bytes, got %s", size, result.stdout)
			}
		})
	}
}
