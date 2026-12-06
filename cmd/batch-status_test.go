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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/minio/madmin-go/v3"
)

type batchStatusFixture struct {
	describe http.HandlerFunc
	metrics  http.HandlerFunc
	status   http.HandlerFunc
}

func batchStatusNoSuchJob(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"Code":"XMinioAdminNoSuchJob","Message":"The specified job does not exist."}`)
}

func newBatchStatusServer(t *testing.T, fixture batchStatusFixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("status observation must not mutate jobs: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		handler := fixture.describe
		switch r.URL.Path {
		case "/minio/admin/v3/describe-job":
			if handler == nil {
				handler = func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "version: v1\n")
				}
			}
		case "/minio/admin/v3/status-job":
			handler = fixture.status
			if handler == nil {
				handler = batchStatusNoSuchJob
			}
		case "/minio/admin/v3/metrics":
			handler = fixture.metrics
			q := r.URL.Query()
			if q.Get("by-jobID") != "job" || q.Get("types") != strconv.Itoa(int(madmin.MetricsBatchJobs)) || q.Get("n") != "0" {
				t.Errorf("unexpected metrics options: %s", r.URL)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if r.URL.Path != "/minio/admin/v3/metrics" && r.URL.Query().Get("jobId") != "job" {
			t.Errorf("unexpected job ID: %s", r.URL)
		}
		if handler == nil {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func batchStatusTestMetric(status string) madmin.JobMetric {
	return madmin.JobMetric{
		JobID:      "job",
		JobType:    string(madmin.BatchJobReplicate),
		StartTime:  time.Unix(100, 0).UTC(),
		LastUpdate: time.Unix(102, 0).UTC(),
		Complete:   status == "complete",
		Failed:     status == "failed",
		Replicate:  &madmin.ReplicateInfo{Objects: 2, BytesTransferred: 1024},
	}
}

func batchStatusTestSample(status string) madmin.RealtimeMetrics {
	sample := madmin.RealtimeMetrics{}
	if status == "nil" {
		return sample
	}
	sample.Aggregated.BatchJobs = &madmin.BatchJobMetrics{Jobs: make(map[string]madmin.JobMetric)}
	if status == "empty" {
		return sample
	}
	if status == "other" {
		other := batchStatusTestMetric("complete")
		other.JobID = "other"
		sample.Aggregated.BatchJobs.Jobs["other"] = other
		return sample
	}
	sample.Aggregated.BatchJobs.Jobs["job"] = batchStatusTestMetric(status)
	return sample
}

func runBatchStatusCLI(t *testing.T, endpoint string, jsonMode bool) cliResult {
	t.Helper()
	args := []string{"batch", "status", "b4", "job"}
	if jsonMode {
		args = append([]string{"--json"}, args...)
	}
	command := cliCommand(t, endpoint, nil, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(15 * time.Second):
		_ = command.Process.Kill()
		<-done
		t.Fatalf("batch status hung: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return cliResult{exitCode: code, stdout: stdout.Bytes(), stderr: stderr.Bytes()}
}

func batchStatusRecords(t *testing.T, output []byte) []batchJobStatusMessage {
	t.Helper()
	var records []batchJobStatusMessage
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var record batchJobStatusMessage
		if err := decoder.Decode(&record); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("invalid JSON output %q: %v", output, err)
			}
			return records
		}
		records = append(records, record)
	}
}

func TestBatchStatusCLIWaitsForMetrics(t *testing.T) {
	for _, empty := range []string{"empty", "nil", "other"} {
		for _, terminal := range []string{"complete", "failed"} {
			for _, jsonMode := range []bool{true, false} {
				t.Run(empty+"/"+terminal+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
					var delivered atomic.Int32
					disconnected := make(chan struct{})
					server := newBatchStatusServer(t, batchStatusFixture{metrics: func(w http.ResponseWriter, r *http.Request) {
						defer close(disconnected)
						for i, status := range []string{empty, "in-progress", terminal} {
							if i > 0 {
								select {
								case <-time.After(150 * time.Millisecond):
								case <-r.Context().Done():
									return
								}
							}
							_ = json.NewEncoder(w).Encode(batchStatusTestSample(status))
							w.(http.Flusher).Flush()
							delivered.Add(1)
						}
						<-r.Context().Done()
					}})
					result := runBatchStatusCLI(t, server.URL, jsonMode)
					if result.exitCode != 0 || len(result.stderr) != 0 {
						t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
					}
					if delivered.Load() != 3 {
						t.Errorf("disconnected before terminal result: delivered %d samples", delivered.Load())
					}
					select {
					case <-disconnected:
					case <-time.After(time.Second):
						t.Error("metrics subscription not canceled")
					}
					if jsonMode {
						records := batchStatusRecords(t, result.stdout)
						var statuses []string
						for _, record := range records {
							statuses = append(statuses, record.Status)
						}
						if !reflect.DeepEqual(statuses, []string{"pending", "in-progress", terminal}) {
							t.Fatalf("statuses=%v, want pending, in-progress, %s; stdout=%s", statuses, terminal, result.stdout)
						}
						if !reflect.DeepEqual(records[2].Metric, batchStatusTestMetric(terminal)) {
							t.Errorf("terminal metric changed: %+v", records[2])
						}
					} else {
						text := string(result.stdout)
						if !strings.Contains(text, "pending") || !strings.Contains(text, "in-progress") || strings.Count(text, terminal) != 1 || strings.Contains(text, "\x1b") {
							t.Errorf("missing or duplicated text states: %q", text)
						}
					}
				})
			}
		}
	}
}

func assertBatchStatusResult(t *testing.T, result cliResult, jsonMode bool, wantExit int, wantStatus, wantCause string) {
	t.Helper()
	if result.exitCode != wantExit {
		t.Fatalf("exit=%d want=%d stdout=%s stderr=%s", result.exitCode, wantExit, result.stdout, result.stderr)
	}
	output := string(result.stdout) + string(result.stderr)
	if !strings.Contains(output, wantCause) || strings.Contains(output, "panic:") {
		t.Fatalf("missing cause %q: %s", wantCause, output)
	}
	if jsonMode {
		records := batchStatusRecords(t, result.stdout)
		terminalCount, errorCount := 0, 0
		for _, record := range records {
			switch record.Status {
			case "complete", "failed":
				terminalCount++
				if record.Status != wantStatus || !reflect.DeepEqual(record.Metric, batchStatusTestMetric(wantStatus)) {
					t.Errorf("wrong terminal result: %+v", record)
				}
			case "error":
				errorCount++
			case "pending", "in-progress":
			default:
				t.Errorf("unexpected status %q", record.Status)
			}
		}
		wantTerminal := 0
		if wantStatus != "" {
			wantTerminal = 1
		}
		if terminalCount != wantTerminal || errorCount != wantExit || len(result.stderr) != 0 {
			t.Errorf("terminal=%d errors=%d stdout=%s stderr=%s", terminalCount, errorCount, result.stdout, result.stderr)
		}
	} else {
		if strings.Contains(output, "\x1b") || strings.Contains(output, `"status"`) {
			t.Errorf("unexpected UI/JSON in text output: %q", output)
		}
		if wantStatus != "" && strings.Count(string(result.stdout), wantStatus) != 1 {
			t.Errorf("expected one %s result: %q", wantStatus, result.stdout)
		}
	}
}

func TestBatchStatusCLITerminalBufferedTail(t *testing.T) {
	for _, terminal := range []string{"complete", "failed"} {
		for _, jsonMode := range []bool{true, false} {
			t.Run(terminal+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
				server := newBatchStatusServer(t, batchStatusFixture{
					metrics: func(w http.ResponseWriter, _ *http.Request) {
						var body bytes.Buffer
						for _, status := range []string{terminal, "in-progress", terminal} {
							_ = json.NewEncoder(&body).Encode(batchStatusTestSample(status))
						}
						body.WriteString("not JSON")
						_, _ = w.Write(body.Bytes())
					},
					status: func(w http.ResponseWriter, _ *http.Request) {
						_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: batchStatusTestMetric(terminal)})
					},
				})
				result := runBatchStatusCLI(t, server.URL, jsonMode)
				assertBatchStatusResult(t, result, jsonMode, 0, terminal, "")
				if jsonMode && len(batchStatusRecords(t, result.stdout)) != 1 {
					t.Errorf("output after terminal result: %s", result.stdout)
				}
			})
		}
	}
}

func TestBatchStatusCLIExtendedDetails(t *testing.T) {
	type extendedMetric struct {
		madmin.JobMetric
		VersionsSkippedLocked int64  `json:"versionsSkippedLocked"`
		KeysRefused           int64  `json:"keysRefused"`
		FailureReason         string `json:"failureReason,omitempty"`
		PausedReason          string `json:"pausedReason,omitempty"`
	}
	type extendedStatus struct {
		LastMetric extendedMetric `json:"LastMetric"`
	}
	for _, jsonMode := range []bool{true, false} {
		t.Run("complete-with-skips/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
			metric := batchStatusTestMetric("complete")
			server := newBatchStatusServer(t, batchStatusFixture{
				metrics: func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(batchStatusTestSample("complete"))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				},
				status: func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(extendedStatus{LastMetric: extendedMetric{
						JobMetric:             metric,
						VersionsSkippedLocked: 3,
						KeysRefused:           1,
					}})
				},
			})
			result := runBatchStatusCLI(t, server.URL, jsonMode)
			if result.exitCode != 0 || len(result.stderr) != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			if jsonMode {
				records := batchStatusRecords(t, result.stdout)
				if len(records) != 1 || records[0].Status != "complete-with-skips" || records[0].Details == nil {
					t.Fatalf("unexpected records: %+v", records)
				}
				if records[0].Details.VersionsSkippedLocked != 3 || records[0].Details.KeysRefused != 1 {
					t.Errorf("details=%+v", records[0].Details)
				}
			} else {
				text := string(result.stdout)
				for _, want := range []string{"complete-with-skips", "VersionsSkippedLocked", "3", "KeysRefused", "1"} {
					if !strings.Contains(text, want) {
						t.Errorf("text output missing %q: %q", want, text)
					}
				}
			}
		})
	}
}

func TestBatchStatusCLIPersisted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     string
		body       string
		httpCode   int
		wantExit   int
		wantCause  string
		wantStatus string
	}{
		{name: "complete", status: "complete", wantStatus: "complete"},
		{name: "failed", status: "failed", wantStatus: "failed"},
		{name: "nonterminal", status: "in-progress", wantExit: 1, wantCause: "no active definition or terminal report"},
		{name: "missing", httpCode: http.StatusNotFound, wantExit: 1, wantCause: "missing or expired"},
		{name: "unavailable", httpCode: http.StatusForbidden, body: `{"Code":"AccessDenied","Message":"persisted status denied"}`, wantExit: 1, wantCause: "persisted status denied"},
		{name: "empty_response", body: `{}`, wantExit: 1, wantCause: "persisted status returned job ID"},
		{name: "null_metric", body: `{"LastMetric":null}`, wantExit: 1, wantCause: "persisted status returned job ID"},
		{name: "wrong_job", body: `{"LastMetric":{"jobID":"other","complete":true}}`, wantExit: 1, wantCause: "persisted status returned job ID"},
		{name: "decode_error", body: `{"LastMetric":`, wantExit: 1, wantCause: "unexpected EOF"},
	} {
		for _, jsonMode := range []bool{true, false} {
			t.Run(tc.name+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
				server := newBatchStatusServer(t, batchStatusFixture{
					describe: batchStatusNoSuchJob,
					status: func(w http.ResponseWriter, r *http.Request) {
						if tc.httpCode == http.StatusNotFound {
							batchStatusNoSuchJob(w, r)
						} else if tc.httpCode != 0 {
							w.WriteHeader(tc.httpCode)
							_, _ = io.WriteString(w, tc.body)
						} else if tc.body != "" {
							_, _ = io.WriteString(w, tc.body)
						} else {
							_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: batchStatusTestMetric(tc.status)})
						}
					},
				})
				result := runBatchStatusCLI(t, server.URL, jsonMode)
				assertBatchStatusResult(t, result, jsonMode, tc.wantExit, tc.wantStatus, tc.wantCause)
			})
		}
	}
}

func TestBatchStatusCLIStreamFallback(t *testing.T) {
	for _, final := range []bool{true, false} {
		for _, terminal := range []string{"complete", "failed"} {
			for _, jsonMode := range []bool{true, false} {
				t.Run("final="+strconv.FormatBool(final)+"/"+terminal+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
					server := newBatchStatusServer(t, batchStatusFixture{
						metrics: func(w http.ResponseWriter, r *http.Request) {
							sample := batchStatusTestSample("empty")
							sample.Final = final
							_ = json.NewEncoder(w).Encode(sample)
							w.(http.Flusher).Flush()
							if final {
								<-r.Context().Done()
							}
						},
						status: func(w http.ResponseWriter, _ *http.Request) {
							_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: batchStatusTestMetric(terminal)})
						},
					})
					result := runBatchStatusCLI(t, server.URL, jsonMode)
					assertBatchStatusResult(t, result, jsonMode, 0, terminal, "")
					if jsonMode {
						records := batchStatusRecords(t, result.stdout)
						if len(records) != 2 || records[0].Status != "pending" {
							t.Errorf("missing pending/terminal sequence: %s", result.stdout)
						}
					}
				})
			}
		}
	}
}

func TestBatchStatusCLIErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		description bool
		denied      bool
		sample      string
		final       bool
		streamError bool
		transport   bool
		tail        string
		wantCause   string
	}{
		{name: "describe_denied", description: true, denied: true, wantCause: "Access Denied"},
		{name: "metrics_denied", denied: true, wantCause: "live metrics stream failed"},
		{name: "empty_stream", wantCause: "unexpected EOF"},
		{name: "empty_then_eof", sample: "empty", wantCause: "unexpected EOF"},
		{name: "ongoing_then_eof", sample: "in-progress", wantCause: "unexpected EOF"},
		{name: "malformed", tail: "not JSON", wantCause: "invalid character"},
		{name: "truncated", tail: `{"aggregated":`, wantCause: "unexpected EOF"},
		{name: "ongoing_then_malformed", sample: "in-progress", tail: "not JSON", wantCause: "invalid character"},
		{name: "stream_error", sample: "empty", streamError: true, wantCause: "metrics collection failed"},
		{name: "final_nonterminal", sample: "in-progress", final: true, wantCause: "stream ended before a terminal"},
		{name: "final_empty", sample: "empty", final: true, wantCause: "stream ended before a terminal"},
		{name: "broken_transport", transport: true, wantCause: "invalid byte in chunk length"},
	} {
		for _, jsonMode := range []bool{true, false} {
			t.Run(tc.name+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
				handler := func(w http.ResponseWriter, r *http.Request) {
					if tc.transport {
						conn, rw, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.Close()
						_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\ninvalid\r\n")
						_ = rw.Flush()
						return
					}
					if tc.denied {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, `{"Code":"AccessDenied","Message":"Access Denied"}`)
						return
					}
					if tc.sample != "" {
						sample := batchStatusTestSample(tc.sample)
						sample.Final = tc.final
						if tc.streamError {
							sample.Errors = []string{"metrics collection failed"}
						}
						_ = json.NewEncoder(w).Encode(sample)
						w.(http.Flusher).Flush()
					}
					_, _ = io.WriteString(w, tc.tail)
					if tc.final || tc.streamError {
						<-r.Context().Done()
					}
				}
				fixture := batchStatusFixture{metrics: handler}
				if tc.description {
					fixture.describe, fixture.metrics = handler, nil
				}
				server := newBatchStatusServer(t, fixture)
				result := runBatchStatusCLI(t, server.URL, jsonMode)
				assertBatchStatusResult(t, result, jsonMode, 1, "", tc.wantCause)
			})
		}
	}
}

func TestBatchStatusMissingMetricsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sample     string
		persisted  string
		missing    bool
		wantCause  string
		wantStatus string
	}{
		{name: "queued", sample: "empty", wantCause: "exists but its status is unavailable"},
		{name: "nil", sample: "nil", wantCause: "exists but its status is unavailable"},
		{name: "other_job", sample: "other", wantCause: "exists but its status is unavailable"},
		{name: "missing", sample: "empty", missing: true, wantCause: "missing or expired"},
		{name: "persisted_complete", sample: "empty", persisted: "complete", wantStatus: "complete"},
		{name: "persisted_failed", sample: "empty", persisted: "failed", wantStatus: "failed"},
		{name: "persisted_nonterminal", sample: "empty", persisted: "in-progress", wantCause: "persisted status is still in-progress"},
		{name: "silent_stream", wantCause: "no live metrics"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var describes atomic.Int32
			disconnected := make(chan struct{})
			server := newBatchStatusServer(t, batchStatusFixture{
				describe: func(w http.ResponseWriter, r *http.Request) {
					if describes.Add(1) > 1 && tc.missing {
						batchStatusNoSuchJob(w, r)
					} else {
						_, _ = io.WriteString(w, "version: v1\n")
					}
				},
				metrics: func(w http.ResponseWriter, r *http.Request) {
					defer close(disconnected)
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					for {
						if tc.sample != "" {
							_ = json.NewEncoder(w).Encode(batchStatusTestSample(tc.sample))
						}
						w.(http.Flusher).Flush()
						select {
						case <-ticker.C:
						case <-r.Context().Done():
							return
						}
					}
				},
				status: func(w http.ResponseWriter, r *http.Request) {
					if tc.persisted == "" {
						batchStatusNoSuchJob(w, r)
					} else {
						_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: batchStatusTestMetric(tc.persisted)})
					}
				},
			})
			client := newTestAdminClient(t, server.URL)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var records []batchJobStatusMessage
			err := watchBatchJobStatus(ctx, client, "job", 100*time.Millisecond, func(msg batchJobStatusMessage) {
				records = append(records, msg)
			})
			if tc.wantStatus != "" {
				if err != nil || len(records) != 2 || records[1].Status != tc.wantStatus {
					t.Fatalf("err=%v records=%+v", err, records)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantCause) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err=%v, want %q before overall deadline", err, tc.wantCause)
			}
			if tc.sample != "" && (len(records) == 0 || records[0].Status != "pending") {
				t.Errorf("no explicit pending state: %+v", records)
			}
			pending := 0
			for _, record := range records {
				if record.Status == "pending" {
					pending++
				}
			}
			if pending > 1 {
				t.Errorf("repeated empty samples spammed %d pending messages", pending)
			}
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Error("stream not canceled after deadline")
			}
		})
	}
}

func TestBatchStatusCLICancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt is not supported on Windows")
	}
	for _, phase := range []string{"describe", "metrics", "persisted"} {
		for _, jsonMode := range []bool{true, false} {
			t.Run(phase+"/json="+strconv.FormatBool(jsonMode), func(t *testing.T) {
				ready, disconnected := make(chan struct{}), make(chan struct{})
				block := func(w http.ResponseWriter, r *http.Request) {
					if phase == "metrics" {
						_ = json.NewEncoder(w).Encode(batchStatusTestSample("empty"))
						w.(http.Flusher).Flush()
					}
					close(ready)
					<-r.Context().Done()
					close(disconnected)
				}
				fixture := batchStatusFixture{metrics: block}
				switch phase {
				case "describe":
					fixture.describe = block
				case "persisted":
					fixture.describe, fixture.status = batchStatusNoSuchJob, block
				}
				server := newBatchStatusServer(t, fixture)
				args := []string{"batch", "status", "b4", "job"}
				if jsonMode {
					args = append(args, "--json") // Also exercise the leaf flag.
				}
				command := cliCommand(t, server.URL, nil, args...)
				var stdout, stderr bytes.Buffer
				command.Stdout, command.Stderr = &stdout, &stderr
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- command.Wait() }()
				t.Cleanup(func() { _ = command.Process.Kill() })
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("CLI did not start request")
				}
				if err := command.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() == 0 {
						t.Fatalf("cancellation must not succeed: err=%v stdout=%s stderr=%s", err, &stdout, &stderr)
					}
					if exit.ExitCode() != globalCancelExitStatus && exit.ExitCode() != globalErrorExitStatus {
						t.Errorf("unexpected cancellation exit: %d", exit.ExitCode())
					}
				case <-time.After(5 * time.Second):
					t.Fatal("CLI hung after interruption")
				}
				select {
				case <-disconnected:
				case <-time.After(time.Second):
					t.Fatal("request remained open after cancellation")
				}
			})
		}
	}
}

func TestBatchStatusContextCancellation(t *testing.T) {
	for _, phase := range []string{"describe", "metrics", "persisted"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			disconnected := make(chan struct{})
			block := func(_ http.ResponseWriter, r *http.Request) {
				cancel()
				<-r.Context().Done()
				close(disconnected)
			}
			fixture := batchStatusFixture{metrics: block}
			switch phase {
			case "describe":
				fixture.describe = block
			case "persisted":
				fixture.describe, fixture.status = batchStatusNoSuchJob, block
			}
			server := newBatchStatusServer(t, fixture)
			client := newTestAdminClient(t, server.URL)
			err := watchBatchJobStatus(ctx, client, "job", time.Second, func(msg batchJobStatusMessage) {
				t.Errorf("unexpected output after cancellation: %+v", msg)
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err=%v, want context cancellation", err)
			}
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Error("request did not disconnect")
			}
		})
	}
}

func TestBatchStatusCLIRequestTimeout(t *testing.T) {
	for _, phase := range []string{"describe", "persisted"} {
		t.Run(phase, func(t *testing.T) {
			disconnected := make(chan struct{})
			block := func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				close(disconnected)
			}
			fixture := batchStatusFixture{describe: block}
			if phase == "persisted" {
				fixture.describe, fixture.status = batchStatusNoSuchJob, block
			}
			server := newBatchStatusServer(t, fixture)
			jsonMode := phase == "describe"
			result := runBatchStatusCLI(t, server.URL, jsonMode)
			assertBatchStatusResult(t, result, jsonMode, 1, "", "context deadline exceeded")
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Error("timed-out status request remained open")
			}
		})
	}
}

func TestBatchStatusLiveMetricValidation(t *testing.T) {
	for _, jobID := range []string{"", "other"} {
		t.Run("returned="+jobID, func(t *testing.T) {
			server := newBatchStatusServer(t, batchStatusFixture{
				metrics: func(w http.ResponseWriter, r *http.Request) {
					sample := batchStatusTestSample("complete")
					job := sample.Aggregated.BatchJobs.Jobs["job"]
					job.JobID = jobID
					sample.Aggregated.BatchJobs.Jobs["job"] = job
					_ = json.NewEncoder(w).Encode(sample)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				},
			})
			result := runBatchStatusCLI(t, server.URL, true)
			assertBatchStatusResult(t, result, true, 1, "", "live metrics returned job ID")
		})
	}
}

func TestBatchStatusProgressAfterMetricGap(t *testing.T) {
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			for _, status := range []string{"in-progress", "empty", "nil", "other", "in-progress", "complete"} {
				_ = json.NewEncoder(w).Encode(batchStatusTestSample(status))
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		},
	})
	result := runBatchStatusCLI(t, server.URL, true)
	assertBatchStatusResult(t, result, true, 0, "complete", "")
	var statuses []string
	for _, record := range batchStatusRecords(t, result.stdout) {
		statuses = append(statuses, record.Status)
	}
	if !reflect.DeepEqual(statuses, []string{"in-progress", "pending", "in-progress", "complete"}) {
		t.Errorf("lost state after metric gap: %v", statuses)
	}
}

func TestBatchStatusUIMissingDetails(t *testing.T) {
	for _, jobType := range []string{"", "replicate", "expire", "catalog"} {
		model := initBatchJobMetricsUI("job")
		_, _ = model.Update(batchJobStatusMessage{Status: "pending", Metric: madmin.JobMetric{JobID: "job"}})
		if view := model.View(); !strings.Contains(view, "pending") || !strings.Contains(view, "queued") {
			t.Errorf("missing pending explanation: %q", view)
		}
		_, quit := model.Update(newBatchStatusMessage(madmin.JobMetric{JobID: "job", JobType: jobType, Failed: true}, nil))
		if view := model.View(); !strings.Contains(view, "failed") || quit == nil {
			t.Errorf("missing failed state or quit command: %q", view)
		}
	}
	model := initBatchJobMetricsUI("job")
	_, quit := model.Update(batchJobStatusDoneMsg{})
	if !model.quitting || quit == nil {
		t.Error("UI must stop on observer failure")
	}
	model = initBatchJobMetricsUI("job")
	_, quit = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !model.canceled || quit == nil {
		t.Error("UI must stop on user cancellation")
	}
}

func TestBatchStatusPausedResumesWithoutStaleDetails(t *testing.T) {
	var phase atomic.Int32
	base := batchStatusTestMetric("in-progress")
	metric := func(state int32) madmin.JobMetric {
		job := base
		job.LastUpdate = base.LastUpdate.Add(time.Duration(state) * time.Second)
		job.Complete = state == 2
		return job
	}
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				sample := batchStatusTestSample("in-progress")
				sample.Aggregated.BatchJobs.Jobs["job"] = metric(phase.Load())
				_ = json.NewEncoder(w).Encode(sample)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
				}
			}
		},
		status: func(w http.ResponseWriter, _ *http.Request) {
			state := phase.Load()
			status := map[string]any{"jobID": "job", "lastUpdate": metric(state).LastUpdate, "complete": state == 2}
			if state == 0 {
				status["pausedReason"] = "authorization plugin unavailable"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"LastMetric": status})
		},
	})
	client := newTestAdminClient(t, server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	paused, resumed, finished := 0, false, false
	err := watchBatchJobStatus(ctx, client, "job", batchStatusIdleTimeout, func(msg batchJobStatusMessage) {
		switch msg.Status {
		case "paused":
			paused++
			if msg.Metric.Complete || msg.Metric.Failed || msg.Details == nil || msg.Details.PausedReason == "" {
				t.Errorf("pause became terminal or lost reason: %+v", msg)
			}
			// The next live sample with the same timestamp must retain the
			// pause. Only fresh progress permits clearing it.
			if paused == 2 {
				phase.Store(1)
			}
		case "in-progress":
			if paused == 1 {
				t.Error("unchanged live metric cleared the pause")
			}
			if paused >= 2 {
				resumed = true
				if msg.Details != nil && msg.Details.PausedReason != "" {
					t.Error("stale pause attached to resumed progress")
				}
				phase.Store(2)
			}
		case "complete":
			finished = true
		}
	})
	if err != nil || paused < 2 || !resumed || !finished {
		t.Fatalf("err=%v paused=%d resumed=%t finished=%t", err, paused, resumed, finished)
	}
}

func TestBatchStatusPersistedPausedAndFailedReasons(t *testing.T) {
	for _, state := range []string{"paused", "failed"} {
		t.Run(state, func(t *testing.T) {
			server := newBatchStatusServer(t, batchStatusFixture{
				metrics: func(w http.ResponseWriter, _ *http.Request) {
					sample := batchStatusTestSample("empty")
					sample.Final = true
					_ = json.NewEncoder(w).Encode(sample)
				},
				status: func(w http.ResponseWriter, _ *http.Request) {
					field := "pausedReason"
					if state == "failed" {
						field = "failureReason"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"LastMetric": map[string]any{
						"jobID": "job", "failed": state == "failed", field: "test reason",
					}})
				},
			})
			result := runBatchStatusCLI(t, server.URL, true)
			records := batchStatusRecords(t, result.stdout)
			if len(records) > 0 && records[0].Status == "pending" {
				records = records[1:]
			}
			if len(records) == 0 || records[0].Status != state || records[0].Details == nil {
				t.Fatalf("missing %s: %s", state, result.stdout)
			}
			if state == "paused" && (result.exitCode == 0 || records[0].Metric.Failed || !strings.Contains(string(result.stdout), "persisted status is still paused")) {
				t.Fatalf("pause reported as a terminal result: %s", result.stdout)
			}
			if state == "failed" && result.exitCode != 0 {
				t.Fatalf("failed result was not retrieved: %s", result.stdout)
			}
			model := initBatchJobMetricsUI("job")
			_, quit := model.Update(records[0])
			if (quit != nil) != (state == "failed") || !strings.Contains(model.View(), "test reason") || !strings.Contains(model.View(), state) {
				t.Errorf("UI lost state or reason: %s", model.View())
			}
		})
	}
}

func TestBatchStatusTerminalRejectsStaleDetails(t *testing.T) {
	for _, body := range []string{
		`{"LastMetric":{"jobID":"other","complete":true,"keysRefused":10}}`,
		`{"LastMetric":{"jobID":"job","complete":true,"lastUpdate":"1970-01-01T00:01:41Z","keysRefused":10}}`,
		`{"LastMetric":{"jobID":"job","complete":false,"lastUpdate":"1970-01-01T00:01:42Z","pausedReason":"stale pause"}}`,
		`{"LastMetric":{"jobID":"job","complete":true,"failed":true,"lastUpdate":"1970-01-01T00:01:42Z","keysRefused":10}}`,
	} {
		server := newBatchStatusServer(t, batchStatusFixture{
			metrics: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(batchStatusTestSample("complete"))
			},
			status: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) },
		})
		result := runBatchStatusCLI(t, server.URL, true)
		records := batchStatusRecords(t, result.stdout)
		if result.exitCode != 0 || len(records) != 1 || records[0].Status != "complete" || records[0].Details != nil || records[0].DetailsUnavailable == "" {
			t.Errorf("stale details changed terminal result: %s", result.stdout)
		}
	}
}

func TestBatchStatusTerminalDetailsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(batchStatusTestSample("complete"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		status: func(_ http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
		},
	})
	client := newTestAdminClient(t, server.URL)
	if err := watchBatchJobStatus(ctx, client, "job", time.Second, func(msg batchJobStatusMessage) {
		t.Errorf("emitted after canceled details request: %+v", msg)
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want cancellation", err)
	}
}

func TestBatchStatusFallbackRejectsOlderTerminal(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		for _, terminal := range []string{"complete", "failed"} {
			t.Run(terminal+"/json="+fmt.Sprint(jsonMode), func(t *testing.T) {
				server := newBatchStatusServer(t, batchStatusFixture{
					metrics: func(w http.ResponseWriter, r *http.Request) {
						sample := batchStatusTestSample("in-progress")
						sample.Final = true
						_ = json.NewEncoder(w).Encode(sample)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					},
					status: func(w http.ResponseWriter, _ *http.Request) {
						job := batchStatusTestMetric(terminal)
						job.LastUpdate = job.LastUpdate.Add(-time.Second)
						_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: job})
					},
				})
				result := runBatchStatusCLI(t, server.URL, jsonMode)
				assertBatchStatusResult(t, result, jsonMode, 1, "", "persisted status is older than observed progress")
			})
		}
	}
}

func TestBatchStatusIgnoresOlderLiveTerminal(t *testing.T) {
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(batchStatusTestSample("in-progress"))
			sample := batchStatusTestSample("complete")
			job := sample.Aggregated.BatchJobs.Jobs["job"]
			job.LastUpdate = job.LastUpdate.Add(-time.Second)
			sample.Aggregated.BatchJobs.Jobs["job"] = job
			sample.Final = true
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		status: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: batchStatusTestMetric("in-progress")})
		},
	})
	result := runBatchStatusCLI(t, server.URL, true)
	assertBatchStatusResult(t, result, true, 1, "", "persisted status is still in-progress")
}

func TestBatchStatusFallbackRejectsContradictoryTerminal(t *testing.T) {
	server := newBatchStatusServer(t, batchStatusFixture{
		describe: batchStatusNoSuchJob,
		status: func(w http.ResponseWriter, _ *http.Request) {
			job := batchStatusTestMetric("complete")
			job.Failed = true
			_ = json.NewEncoder(w).Encode(madmin.BatchJobStatus{LastMetric: job})
		},
	})
	result := runBatchStatusCLI(t, server.URL, true)
	assertBatchStatusResult(t, result, true, 1, "", "persisted status reports both complete and failed")
}

// The server publishes live metrics from a copy it saves before it stamps and
// persists the job, so a live sample's lastUpdate is never later than the
// saved status and usually lags it. These tests model that ordering, which the
// other fixtures leave out by giving both sources the same timestamp.

// batchStatusLiveStream pushes metric() every 50ms until the client leaves.
func batchStatusLiveStream(metric func() madmin.JobMetric) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			sample := batchStatusTestSample("in-progress")
			sample.Aggregated.BatchJobs.Jobs["job"] = metric()
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}
}

func batchStatusPersisted(metric madmin.JobMetric, extra map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(metric)
		fields := make(map[string]any)
		_ = json.Unmarshal(body, &fields)
		for k, v := range extra {
			fields[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"LastMetric": fields})
	}
}

// A healthy job whose saved status is newer than its live samples keeps
// streaming after the status poll; the poll must not start the idle timeout.
func TestBatchStatusLiveSamplesContinueAfterNewerPersistedPoll(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	var objects atomic.Int64
	live := func() madmin.JobMetric {
		m := base
		m.Replicate = &madmin.ReplicateInfo{Objects: objects.Add(1)}
		return m
	}
	persisted := base
	persisted.LastUpdate = base.LastUpdate.Add(time.Second)
	persisted.Replicate = &madmin.ReplicateInfo{Objects: 1}
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: batchStatusLiveStream(live),
		status:  batchStatusPersisted(persisted, nil),
	})
	ctx, cancel := context.WithTimeout(t.Context(), batchStatusDetailsPollInterval+3*time.Second)
	defer cancel()
	start := time.Now()
	var afterPoll int
	var last int64
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 2*time.Second, func(msg batchJobStatusMessage) {
		if msg.Status != "in-progress" || msg.Metric.Replicate == nil {
			t.Errorf("unexpected message: %+v", msg)
			return
		}
		if msg.Metric.Replicate.Objects < last {
			t.Errorf("progress went backwards: %d after %d", msg.Metric.Replicate.Objects, last)
		}
		last = msg.Metric.Replicate.Objects
		if time.Since(start) > batchStatusDetailsPollInterval+time.Second {
			afterPoll++
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a healthy job ended the observation: %v", err)
	}
	if afterPoll < 10 {
		t.Fatalf("live samples stopped after the status poll: %d messages after it", afterPoll)
	}
}

// A paused job with a newer saved status stays observable as paused after the
// poll instead of being reported as having no live metrics.
func TestBatchStatusPausedRemainsObservedAfterPoll(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	persisted := base
	persisted.LastUpdate = base.LastUpdate.Add(time.Second)
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: batchStatusLiveStream(func() madmin.JobMetric { return base }),
		status:  batchStatusPersisted(persisted, map[string]any{"pausedReason": "authorization plugin unavailable"}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), batchStatusDetailsPollInterval+3*time.Second)
	defer cancel()
	start := time.Now()
	var pausedLate int
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 2*time.Second, func(msg batchJobStatusMessage) {
		if msg.Status == "paused" && time.Since(start) > batchStatusDetailsPollInterval+time.Second {
			pausedLate++
			if msg.Details == nil || msg.Details.PausedReason == "" || msg.Metric.Complete || msg.Metric.Failed {
				t.Errorf("pause lost its reason or became terminal: %+v", msg)
			}
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a paused job ended the observation: %v", err)
	}
	if pausedLate < 10 {
		t.Fatalf("paused status stopped after the status poll: %d messages after it", pausedLate)
	}
}

// A completion that the status poll sees before the live stream does is
// reported at once, also without details, not after the idle timeout.
func TestBatchStatusPollReportsCompletionBeforeLiveStream(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	done := base
	done.Complete = true
	done.LastUpdate = base.LastUpdate.Add(time.Second)
	start := time.Now()
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: batchStatusLiveStream(func() madmin.JobMetric { return base }),
		status: func(w http.ResponseWriter, r *http.Request) {
			if time.Since(start) < batchStatusDetailsPollInterval-time.Second {
				batchStatusPersisted(base, nil)(w, r)
				return
			}
			batchStatusPersisted(done, nil)(w, r)
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), batchStatusDetailsPollInterval+10*time.Second)
	defer cancel()
	var completed time.Duration
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", batchStatusIdleTimeout, func(msg batchJobStatusMessage) {
		if msg.Status == "complete" && completed == 0 {
			completed = time.Since(start)
		}
	})
	if err != nil {
		t.Fatalf("completion was not returned: %v", err)
	}
	if completed == 0 || completed > batchStatusDetailsPollInterval+2*time.Second {
		t.Fatalf("completion reported after %s, want right after the first poll", completed)
	}
}

// The live sample has the latest counters; a saved snapshot of a running job
// must not freeze or roll back the progress it reports.
func TestBatchStatusPersistedSnapshotKeepsLiveProgress(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	var objects atomic.Int64
	objects.Store(100)
	live := func() madmin.JobMetric {
		m := base
		m.Replicate = &madmin.ReplicateInfo{Objects: objects.Add(1)}
		return m
	}
	persisted := base
	persisted.Replicate = &madmin.ReplicateInfo{Objects: 7}
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: batchStatusLiveStream(live),
		status:  batchStatusPersisted(persisted, nil),
	})
	ctx, cancel := context.WithTimeout(t.Context(), batchStatusDetailsPollInterval+2*time.Second)
	defer cancel()
	start := time.Now()
	var last, lastAfterPoll int64
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", batchStatusIdleTimeout, func(msg batchJobStatusMessage) {
		if msg.Metric.Replicate == nil {
			t.Errorf("unexpected message: %+v", msg)
			return
		}
		got := msg.Metric.Replicate.Objects
		if got < last {
			t.Errorf("progress went backwards: %d after %d", got, last)
		}
		last = got
		if time.Since(start) > batchStatusDetailsPollInterval+500*time.Millisecond {
			lastAfterPoll = got
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("observation ended: %v", err)
	}
	if lastAfterPoll <= 100 {
		t.Fatalf("progress froze at the saved counters after the poll: %d", lastAfterPoll)
	}
}

func TestBatchStatusSnapshotChoosesNewestMetric(t *testing.T) {
	live := batchStatusTestMetric("in-progress")
	live.Replicate = &madmin.ReplicateInfo{Objects: 20}
	older := live
	older.Replicate = &madmin.ReplicateInfo{Objects: 5}
	newer := older
	newer.LastUpdate = live.LastUpdate.Add(time.Second)
	newer.Replicate = &madmin.ReplicateInfo{Objects: 25}
	done := newer
	done.Complete = true
	paused := &batchStatusDetails{PausedReason: "paused"}

	msg, valid := batchStatusSnapshotMessage(live, older, paused)
	if !valid || msg.Metric.Replicate.Objects != 20 || msg.Status != "paused" {
		t.Fatalf("a running job must keep the live counters with the saved details: %+v valid=%t", msg, valid)
	}
	msg, valid = batchStatusSnapshotMessage(live, newer, paused)
	if !valid || msg.Metric.Replicate.Objects != 20 || msg.Status != "paused" {
		t.Fatalf("a newer saved snapshot of a running job must not replace the live counters: %+v valid=%t", msg, valid)
	}
	msg, valid = batchStatusSnapshotMessage(live, done, nil)
	if !valid || !msg.Metric.Complete || msg.Status != "complete" {
		t.Fatalf("a saved terminal snapshot must be reported as saved: %+v valid=%t", msg, valid)
	}
	msg, valid = batchStatusSnapshotMessage(madmin.JobMetric{}, older, nil)
	if !valid || msg.Metric.Replicate.Objects != 5 {
		t.Fatalf("without a live sample the saved snapshot stands: %+v valid=%t", msg, valid)
	}
	if got := newestBatchMetric(live, older); got.Replicate.Objects != 20 {
		t.Fatalf("a tie must keep the first metric: %+v", got)
	}
	if got := newestBatchMetric(live, newer); got.Replicate.Objects != 25 {
		t.Fatalf("the later timestamp must win: %+v", got)
	}
}

func TestBatchStatusCLILiveDetails(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		for _, state := range []string{"complete", "complete-with-skips", "failed", "paused"} {
			t.Run(fmt.Sprintf("%s/json=%t", state, jsonMode), func(t *testing.T) {
				var savedRequests atomic.Int32
				server := newBatchStatusServer(t, batchStatusFixture{
					metrics: func(writer http.ResponseWriter, request *http.Request) {
						job := batchStatusTestMetric(state)
						job.Complete = strings.HasPrefix(state, "complete")
						metric := batchStatusMetric{JobMetric: job}
						switch state {
						case "complete-with-skips":
							metric.VersionsSkippedLocked, metric.KeysRefused = 2, 1
						case "failed":
							metric.FailureReason = "authorization denied"
						case "paused":
							metric.PausedReason = "authorization plugin unavailable"
						}
						emit := func(final bool) {
							data, err := json.Marshal(metric)
							if err != nil {
								t.Error(err)
								return
							}
							fields := make(map[string]any)
							if err := json.Unmarshal(data, &fields); err != nil {
								t.Error(err)
								return
							}
							fields["versionsSkippedLocked"] = metric.VersionsSkippedLocked
							sample := map[string]any{
								"aggregated": map[string]any{"batchJobs": map[string]any{"Jobs": map[string]any{"job": fields}}},
								"final":      final,
							}
							if err := json.NewEncoder(writer).Encode(sample); err != nil {
								t.Error(err)
							}
							writer.(http.Flusher).Flush()
						}
						emit(state != "paused")
						if state == "paused" {
							metric.PausedReason = ""
							metric.Complete = true
							emit(true)
						}
						<-request.Context().Done()
					},
					status: func(writer http.ResponseWriter, _ *http.Request) {
						savedRequests.Add(1)
						http.Error(writer, "saved status unavailable", http.StatusServiceUnavailable)
					},
				})
				result := runBatchStatusCLI(t, server.URL, jsonMode)
				if result.exitCode != 0 || savedRequests.Load() < 1 {
					t.Fatalf("terminal check or live details failed: exit=%d requests=%d stdout=%s stderr=%s",
						result.exitCode, savedRequests.Load(), result.stdout, result.stderr)
				}
				if jsonMode {
					records := batchStatusRecords(t, result.stdout)
					if len(records) == 0 || records[0].Status != state || records[0].DetailsUnavailable != "" {
						t.Fatalf("lost live status: %s", result.stdout)
					}
					switch state {
					case "complete-with-skips":
						if records[0].Details == nil || records[0].Details.KeysRefused != 1 || records[0].Details.VersionsSkippedLocked != 2 {
							t.Fatalf("lost live counters: %s", result.stdout)
						}
					case "failed":
						if records[0].Details == nil || records[0].Details.FailureReason != "authorization denied" {
							t.Fatalf("lost live refusal: %s", result.stdout)
						}
					case "paused":
						if len(records) != 2 || records[0].Metric.Complete || records[0].Metric.Failed ||
							records[0].Details == nil || records[0].Details.PausedReason == "" ||
							records[1].Status != "complete" || records[1].Details != nil {
							t.Fatalf("pause was terminal or leaked into completion: %s", result.stdout)
						}
					}
				} else {
					for _, want := range map[string][]string{
						"complete":            {"complete"},
						"complete-with-skips": {"complete-with-skips", "VersionsSkippedLocked", "KeysRefused"},
						"failed":              {"failed", "authorization denied"},
						"paused":              {"paused", "authorization plugin unavailable", "complete"},
					}[state] {
						if !strings.Contains(string(result.stdout), want) {
							t.Errorf("missing %q in terminal output: %s", want, result.stdout)
						}
					}
				}
			})
		}
	}
}

func TestBatchStatusLiveDetailsPresence(t *testing.T) {
	for _, testCase := range []struct {
		body    string
		present bool
	}{
		{`{"jobID":"job","complete":true}`, false},
		{`{"jobID":"job","complete":true,"versionsSkippedLocked":0}`, true},
		{`{"jobID":"job","complete":true,"keysRefused":1}`, true},
		{`{"jobID":"job","pausedReason":"unavailable"}`, true},
	} {
		var metric batchStatusMetric
		if err := json.Unmarshal([]byte(testCase.body), &metric); err != nil {
			t.Fatal(err)
		}
		if metric.detailsPresent != testCase.present || metric.JobID != "job" {
			t.Fatalf("details presence for %s: %+v", testCase.body, metric)
		}
	}
}

// A saved running snapshot may be newer than live counters because the server
// stamps LastUpdate while persisting. That ordering is valid for progress, but
// an older terminal sample must not end observation after the saved snapshot.
func TestBatchStatusRejectsTerminalOlderThanSavedObservation(t *testing.T) {
	for _, source := range []string{"live", "live with details", "poll"} {
		t.Run(source, func(t *testing.T) {
			base := batchStatusTestMetric("in-progress")
			saved := base
			saved.LastUpdate = base.LastUpdate.Add(2 * time.Second)
			stale := base
			stale.Failed = true
			stale.LastUpdate = base.LastUpdate.Add(time.Second)
			polled := make(chan struct{})
			var once sync.Once
			var reads atomic.Int32
			var sentStale atomic.Bool
			fixture := batchStatusFixture{
				metrics: func(w http.ResponseWriter, r *http.Request) {
					sample := batchStatusTestSample("in-progress")
					sample.Aggregated.BatchJobs.Jobs["job"] = base
					_ = json.NewEncoder(w).Encode(sample)
					w.(http.Flusher).Flush()
					select {
					case <-polled:
					case <-r.Context().Done():
						return
					}
					if source != "poll" {
						metric := batchStatusMetric{JobMetric: stale}
						if source == "live with details" {
							metric.FailureReason = "job failed"
						}
						var terminal batchRealtimeMetrics
						terminal.Aggregated.BatchJobs = &batchLiveJobs{Jobs: map[string]batchStatusMetric{"job": metric}}
						_ = json.NewEncoder(w).Encode(terminal)
						w.(http.Flusher).Flush()
						sentStale.Store(true)
					}
					<-r.Context().Done()
				},
				status: func(w http.ResponseWriter, r *http.Request) {
					if reads.Add(1) > 1 && source == "poll" {
						batchStatusPersisted(stale, nil)(w, r)
						sentStale.Store(true)
						return
					}
					batchStatusPersisted(saved, map[string]any{"pausedReason": "newer saved observation"})(w, r)
				},
			}
			server := newBatchStatusServer(t, fixture)
			timeout := batchStatusDetailsPollInterval + time.Second
			if source == "poll" {
				timeout += batchStatusDetailsPollInterval
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			terminal := false
			err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 20*time.Second, func(msg batchJobStatusMessage) {
				if msg.Status == "paused" {
					once.Do(func() { close(polled) })
				}
				if msg.Metric.Complete || msg.Metric.Failed {
					terminal = true
					t.Errorf("accepted %s terminal %s older than saved running state %s", source, msg.Metric.LastUpdate, saved.LastUpdate)
				}
			})
			if !sentStale.Load() {
				t.Fatal("the older terminal result was never sent")
			}
			if terminal || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stale terminal ended observation: terminal=%v err=%v", terminal, err)
			}
		})
	}
}

// This covers the race before the five-second details poll has recorded the
// saved snapshot: the terminal details request itself can prove the live
// terminal is stale.
func TestBatchStatusTerminalProbeRejectsNewerRunningStatus(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	stale := base
	stale.Failed = true
	stale.LastUpdate = base.LastUpdate.Add(time.Second)
	saved := base
	saved.LastUpdate = base.LastUpdate.Add(2 * time.Second)
	released := make(chan struct{})
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			sample := batchStatusTestSample("in-progress")
			sample.Aggregated.BatchJobs.Jobs["job"] = base
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			<-released
			// SILO sends this field even when its value is zero.
			metric := struct {
				madmin.JobMetric
				VersionsSkippedLocked int `json:"versionsSkippedLocked"`
			}{JobMetric: stale}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"aggregated": map[string]any{"batchJobs": map[string]any{"Jobs": map[string]any{"job": metric}}},
			})
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		status: batchStatusPersisted(saved, nil),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var once sync.Once
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 20*time.Second, func(msg batchJobStatusMessage) {
		if msg.Status == "in-progress" {
			once.Do(func() { close(released) })
		}
		if msg.Metric.Complete || msg.Metric.Failed {
			t.Fatalf("accepted stale terminal despite newer saved status: %+v", msg)
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stale terminal ended observation: %v", err)
	}
}

// A saved snapshot found by a terminal probe must remain the fallback floor;
// an immediately following stale Final sample must not replace it.
func TestBatchStatusRetainsTerminalProbeOrderingFloor(t *testing.T) {
	base := batchStatusTestMetric("in-progress")
	stale := base
	stale.Failed = true
	stale.LastUpdate = base.LastUpdate.Add(time.Second)
	saved := base
	saved.LastUpdate = base.LastUpdate.Add(2 * time.Second)
	freshRead := make(chan struct{})
	var reads atomic.Int32
	server := newBatchStatusServer(t, batchStatusFixture{
		metrics: func(w http.ResponseWriter, r *http.Request) {
			sample := batchStatusTestSample("in-progress")
			sample.Aggregated.BatchJobs.Jobs["job"] = base
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			sample.Aggregated.BatchJobs.Jobs["job"] = stale
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			select {
			case <-freshRead:
			case <-r.Context().Done():
				return
			}
			sample.Final = true
			_ = json.NewEncoder(w).Encode(sample)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		status: func(w http.ResponseWriter, r *http.Request) {
			if reads.Add(1) == 1 {
				batchStatusPersisted(saved, nil)(w, r)
				close(freshRead)
				return
			}
			batchStatusPersisted(stale, nil)(w, r)
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	terminal := false
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 20*time.Second, func(msg batchJobStatusMessage) {
		if msg.Metric.Complete || msg.Metric.Failed {
			terminal = true
		}
	})
	if terminal || err == nil || !strings.Contains(err.Error(), "persisted status is older than observed progress") {
		t.Fatalf("direct status was forgotten or Final was ignored: terminal=%v err=%v reads=%d", terminal, err, reads.Load())
	}
}

func TestBatchReplicateMetricsViewRates(t *testing.T) {
	for _, tc := range []struct {
		objects           int64
		oneSecond, oneDay string
	}{
		{0, "0.00 objs/s", "0.00 objs/s"},
		{9_223_372_035, "9223372035.00 objs/s", "106751.99 objs/s"},
		{9_223_372_036, "9223372036.00 objs/s", "106751.99 objs/s"},
		{9_223_372_037, "9223372037.00 objs/s", "106751.99 objs/s"},
		// The existing float64 display rounds MaxInt64 to 2^63.
		{math.MaxInt64, "9223372036854775808.00 objs/s", "106751991167300.64 objs/s"},
	} {
		for _, period := range []struct {
			elapsed          time.Duration
			iops, throughput string
		}{
			{time.Second, tc.oneSecond, "84 MiB/s"},
			{24 * time.Hour, tc.oneDay, "1.0 KiB/s"},
			{0, "", ""},
			{-time.Second, "", ""},
		} {
			t.Run(fmt.Sprintf("%d/%s", tc.objects, period.elapsed), func(t *testing.T) {
				start := time.Unix(1, 0).UTC()
				m := initBatchJobMetricsUI("rate-test")
				m.metric = madmin.JobMetric{
					JobType:    string(madmin.BatchJobReplicate),
					StartTime:  start,
					LastUpdate: start.Add(period.elapsed),
					Replicate: &madmin.ReplicateInfo{
						Objects:          tc.objects,
						BytesTransferred: 24 * 60 * 60 * 1024,
					},
				}

				rendered := reAnsi.ReplaceAllString(m.View(), "")
				if strings.Contains(rendered, "NaN") || strings.Contains(rendered, "Inf") {
					t.Errorf("non-finite value in batch status: %s", rendered)
				}

				// Match whole fields, including signs, against fixed expectations.
				rows := make(map[string]string)
				for _, line := range strings.Split(rendered, "\n") {
					if fields := strings.Fields(line); len(fields) > 1 {
						rows[fields[0]] = strings.Join(fields[1:], " ")
					}
				}
				if rows["JobType:"] != "replicate" {
					t.Fatalf("missing batch replicate status table: %s", rendered)
				}
				for label, want := range map[string]string{
					"IOPs:":        period.iops,
					"Throughput:":  period.throughput,
					"Transferred:": "84 MiB",
				} {
					got, present := rows[label]
					if want == "" {
						if present {
							t.Errorf("%s must be absent for nonpositive elapsed time, got %q", label, got)
						}
					} else if !present || got != want {
						t.Errorf("%s got %q, want %q", label, got, want)
					}
				}
			})
		}
	}
}

func TestBatchStatusRepeatedMetricsAfterCancellation(t *testing.T) {
	var checks atomic.Int32
	metric := batchStatusTestMetric("in-progress")
	server := newBatchStatusServer(t, batchStatusFixture{
		describe: func(w http.ResponseWriter, r *http.Request) {
			if checks.Add(1) == 1 {
				_, _ = io.WriteString(w, "version: v1\n")
				return
			}
			batchStatusNoSuchJob(w, r)
		},
		metrics: batchStatusLiveStream(func() madmin.JobMetric { return metric }),
		status:  batchStatusPersisted(metric, nil),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	err := watchBatchJobStatus(ctx, newTestAdminClient(t, server.URL), "job", 350*time.Millisecond, func(batchJobStatusMessage) {})
	if err == nil || !strings.Contains(err.Error(), "canceled or expired") {
		t.Fatalf("status after cancellation: %v", err)
	}
}
