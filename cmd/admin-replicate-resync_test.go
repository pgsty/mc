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
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/minio/madmin-go/v3"
)

func newResyncOperationTestServer(t *testing.T, op string, response []byte, requestError bool) *httptest.Server {
	t.Helper()
	var siteRequests, peerRequests, mutationRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /minio/admin/v3/site-replication/info":
			siteRequests.Add(1)
			_, _ = io.WriteString(w, `{"enabled":true,"sites":[{"deploymentID":"peer-site"}]}`)
		case "GET /minio/admin/v3/info":
			peerRequests.Add(1)
			_, _ = io.WriteString(w, `{"deploymentID":"peer-site","servers":[]}`)
		case "PUT /minio/admin/v3/site-replication/resync/op":
			mutationRequests.Add(1)
			if q := r.URL.Query(); q.Get("operation") != op || q.Get("api-version") != madmin.SiteReplAPIVersion {
				t.Errorf("unexpected resync options: %s", r.URL)
			}
			var peer madmin.PeerInfo
			if err := json.NewDecoder(r.Body).Decode(&peer); err != nil || peer.DeploymentID != "peer-site" {
				t.Errorf("unexpected resync peer: %+v, err=%v", peer, err)
			}
			if requestError {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"Code":"AccessDenied","Message":"resync mutation denied"}`)
				return
			}
			_, _ = w.Write(response)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if siteRequests.Load() != 1 || peerRequests.Load() != 1 || mutationRequests.Load() != 1 {
			t.Errorf("requests: site=%d peer=%d mutation=%d, want one each without retry",
				siteRequests.Load(), peerRequests.Load(), mutationRequests.Load())
		}
	})
	return server
}

func TestAdminReplicateResyncOperationsCLI(t *testing.T) {
	for _, op := range []string{"start", "cancel"} {
		for _, mode := range []string{"text", "json", "json_leaf_flag"} {
			for _, tc := range []struct {
				name         string
				status       string
				topError     string
				buckets      []madmin.ResyncBucketStatus
				requestError bool
				wantExit     int
			}{
				{name: "success"},
				{
					name:    "success_with_bucket",
					buckets: []madmin.ResyncBucketStatus{{Bucket: "healthy-bucket", Status: "Completed"}},
				},
				{
					name:     "top_only",
					topError: "site resync operation encountered a metadata error",
					wantExit: 1,
				},
				{
					name:     "top_only_failed_status",
					status:   "Failed",
					topError: "site resync operation could not be applied",
					wantExit: 1,
				},
				{
					name: "bucket_only_empty_status",
					buckets: []madmin.ResyncBucketStatus{
						{Bucket: "healthy-bucket", Status: "Completed"},
						{Bucket: "failed-bucket", ErrDetail: "unable to update replication target"},
					},
					wantExit: 1,
				},
				{
					name:     "mixed",
					topError: "site resync operation encountered a metadata error",
					buckets: []madmin.ResyncBucketStatus{
						{Bucket: "healthy-bucket", Status: "Completed"},
						{Bucket: "failed-bucket", ErrDetail: "unable to update replication target"},
						{Bucket: "other-bucket", Status: "Failed", ErrDetail: "unable to save bucket metadata"},
					},
					wantExit: 1,
				},
				{name: "request_error", requestError: true, wantExit: 1},
			} {
				t.Run(op+"/"+mode+"/"+tc.name, func(t *testing.T) {
					status := "Ongoing"
					success := "Site resync started with ID operation-test"
					if op == "cancel" {
						status = "Canceled"
						success = "Site resync with ID operation-test canceled successfully."
					}
					if tc.status != "" {
						status = tc.status
					}
					// SILO returns errorDetail without a bucket status for target
					// configuration errors, including after workers are canceled.
					response, err := json.Marshal(madmin.SRResyncOpStatus{
						OpType:    op,
						ResyncID:  "operation-test",
						Status:    status,
						Buckets:   tc.buckets,
						ErrDetail: tc.topError,
					})
					if err != nil {
						t.Fatal(err)
					}
					server := newResyncOperationTestServer(t, op, response, tc.requestError)
					args := []string{"admin", "replicate", "resync", op, "b4", "peer2"}
					switch mode {
					case "json":
						args = append([]string{"--json"}, args...)
					case "json_leaf_flag":
						args = append(args, "--json")
					}
					result := runCLI(t, server.URL, []string{
						"MC_HOST_peer2=http://access:secret@" + strings.TrimPrefix(server.URL, "http://"),
					}, args...)
					if result.exitCode != tc.wantExit {
						t.Errorf("exit=%d, want %d; stdout=%q stderr=%q",
							result.exitCode, tc.wantExit, result.stdout, result.stderr)
					}

					if tc.requestError {
						wantMessage := "Unable to " + op + " replication resync"
						if mode != "text" {
							var got struct {
								Status string       `json:"status"`
								Error  errorMessage `json:"error"`
							}
							if err := json.Unmarshal(result.stdout, &got); err != nil {
								t.Fatalf("expected one JSON error: %v; stdout=%q", err, result.stdout)
							}
							if got.Status != "error" || got.Error.Type != "fatal" || got.Error.Message != wantMessage ||
								got.Error.Cause.Message != "resync mutation denied" {
								t.Errorf("unexpected API error: %+v", got)
							}
							if len(result.stderr) != 0 {
								t.Errorf("unexpected stderr: %q", result.stderr)
							}
						} else if len(result.stdout) != 0 || strings.Count(string(result.stderr), wantMessage) != 1 ||
							strings.Count(string(result.stderr), "resync mutation denied") != 1 {
							t.Errorf("unexpected API error output: stdout=%q stderr=%q", result.stdout, result.stderr)
						}
						return
					}
					if len(result.stderr) != 0 {
						t.Errorf("unexpected stderr: %q", result.stderr)
					}
					if mode != "text" {
						// Compare the complete document, including null buckets,
						// empty status fields and omitted errorDetail fields.
						var got, want any
						if err := json.Unmarshal(result.stdout, &got); err != nil {
							t.Fatalf("expected exactly one JSON response: %v; stdout=%q", err, result.stdout)
						}
						if err := json.Unmarshal(response, &want); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(got, want) {
							t.Errorf("JSON response changed: got %s, want %s", result.stdout, response)
						}
						return
					}
					output := string(result.stdout)
					if tc.wantExit == 0 {
						if output != success+"\n" {
							t.Errorf("stdout=%q, want %q", output, success+"\n")
						}
						return
					}
					if strings.Contains(output, success) {
						t.Errorf("partial failure reported unconditional success: %q", output)
					}
					if op == "cancel" {
						if status == "Canceled" && !strings.Contains(output, "canceled, but cleanup is incomplete") {
							t.Errorf("missing canceled-with-incomplete-cleanup explanation: %q", output)
						}
						if status != "Canceled" && strings.Contains(output, "canceled") {
							t.Errorf("cancellation was not confirmed by the server: %q", output)
						}
					}
					if tc.topError != "" && strings.Count(output, tc.topError) != 1 {
						t.Errorf("top-level error missing or repeated: %q", output)
					}
					for _, bucket := range tc.buckets {
						if bucket.ErrDetail == "" {
							continue
						}
						detail := fmt.Sprintf("Bucket %s: %s", bucket.Bucket, bucket.ErrDetail)
						if strings.Count(output, detail) != 1 {
							t.Errorf("bucket detail %q missing or repeated: %q", detail, output)
						}
					}
				})
			}
		}
	}
}

func TestResyncMetricsUITerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		terminal     bool
		marker       string
		failedCount  int64
	}{
		{status: "Completed", terminal: true, marker: tickCell},
		{status: "Canceled", terminal: true},
		{status: "Failed", terminal: true, marker: crossTickCell},
		{status: "completed", terminal: true, marker: tickCell},
		{status: "cAnCeLeD", terminal: true},
		{status: "FAILED", terminal: true, marker: crossTickCell},
		{name: "completed_with_failed_objects", status: "Completed", terminal: true, marker: crossTickCell, failedCount: 1},
		{status: "Pending"},
		{status: "Ongoing"},
		{status: "Unknown"},
	} {
		name := tc.name
		if name == "" {
			name = tc.status
		}
		t.Run(name, func(t *testing.T) {
			ui := initResyncMetricsUI("peer-site")
			sample := resyncJSONTestSample(tc.status, 0).Aggregated.SiteResync
			// A site can fail without a nonzero object failure counter.
			sample.FailedCount = tc.failedCount
			_, cmd := ui.Update(sample)
			if ui.quitting != tc.terminal {
				t.Errorf("quitting=%t, want %t", ui.quitting, tc.terminal)
			}
			if tc.terminal {
				if cmd == nil {
					t.Error("terminal status did not return a quit command")
				} else if _, ok := cmd().(tea.QuitMsg); !ok {
					t.Error("terminal status did not request a graceful quit")
				}
			} else if cmd != nil {
				t.Error("nonterminal status must keep watching")
			}
			view := reAnsi.ReplaceAllString(ui.View(), "")
			if !strings.Contains(view, tc.status) || !strings.Contains(view, sample.ResyncID) {
				t.Errorf("lost final status: %q", view)
			}
			if tc.marker != "" && !strings.Contains(view, tc.marker) {
				t.Errorf("missing %q marker: %q", tc.marker, view)
			}
			if tc.marker != tickCell && strings.Contains(view, tickCell) {
				t.Errorf("unsuccessful resync rendered as success: %q", view)
			}
			if tc.terminal && strings.Contains(view, reAnsi.ReplaceAllString(ui.spinner.View(), "")) {
				t.Errorf("spinner remains after terminal status: %q", view)
			}
		})
	}
}

func TestResyncMetricsUICtrlC(t *testing.T) {
	ui := initResyncMetricsUI("peer-site")
	ui.current = *resyncJSONTestSample("Ongoing", 0).Aggregated.SiteResync
	_, cmd := ui.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !ui.quitting || cmd == nil {
		t.Fatal("Ctrl+C must stop the UI")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("Ctrl+C must request a graceful quit")
	}
	view := reAnsi.ReplaceAllString(ui.View(), "")
	if !strings.Contains(view, "Ongoing") || strings.Contains(view, tickCell) {
		t.Errorf("interruption lost or misrepresented the last status: %q", view)
	}
}

func TestResyncMetricsUIDone(t *testing.T) {
	ui := initResyncMetricsUI("peer-site")
	sample := resyncJSONTestSample("Ongoing", 0).Aggregated.SiteResync
	_, _ = ui.Update(sample)
	_, cmd := ui.Update(resyncMetricsDoneMsg{})
	if !ui.quitting || cmd == nil {
		t.Fatal("end of stream must stop the UI")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("end of stream must request a graceful quit")
	}
	if !strings.Contains(ui.View(), "Ongoing") || strings.Contains(ui.View(), tickCell) {
		t.Errorf("end of stream lost or misrepresented the last status: %q", ui.View())
	}
	// Queued spinner ticks and samples must not restart or change the final UI.
	for _, msg := range []tea.Msg{ui.spinner.Tick(), resyncJSONTestSample("Completed", 1).Aggregated.SiteResync} {
		if _, cmd := ui.Update(msg); cmd != nil {
			t.Fatal("quitting UI scheduled more work")
		}
	}
	if ui.current.ResyncStatus != "Ongoing" {
		t.Fatal("quitting UI accepted a late sample")
	}
}

func TestResyncMetricsUICancellation(t *testing.T) {
	for _, cancelUI := range []bool{false, true} {
		name := "query_context"
		if cancelUI {
			name = "ui_context"
		}
		t.Run(name, func(t *testing.T) {
			delivered := make(chan struct{})
			disconnected := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(resyncJSONTestSample("Ongoing", 0))
				w.(http.Flusher).Flush()
				close(delivered)
				select {
				case <-r.Context().Done():
					close(disconnected)
				case <-t.Context().Done():
				}
			}))
			defer server.Close()
			client := newTestAdminClient(t, server.URL)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			uiCtx, cancelProgram := context.WithCancel(t.Context())
			defer cancelProgram()
			ui := tea.NewProgram(initResyncMetricsUI("peer-site"), tea.WithContext(uiCtx),
				tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutSignalHandler())
			go func() {
				select {
				case <-delivered:
					if cancelUI {
						cancelProgram()
					} else {
						cancel()
					}
				case <-ctx.Done():
				}
			}()
			result := make(chan error, 1)
			go func() {
				result <- runResyncMetricsUI(ctx, client, madmin.MetricsOptions{Type: madmin.MetricsSiteResync}, ui)
			}()
			select {
			case err := <-result:
				if cancelUI {
					if !errors.Is(err, tea.ErrProgramKilled) {
						t.Errorf("UI error was lost: %v", err)
					}
				} else if err != nil {
					t.Errorf("canceled query reported an error: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("UI/metrics worker failed to stop after cancellation")
			}
			select {
			case <-disconnected:
			case <-time.After(5 * time.Second):
				t.Fatal("UI returned without closing its metrics request")
			}
		})
	}
}

func TestAdminReplicateResyncStatusDisabled(t *testing.T) {
	for _, mode := range []string{"text", "json", "leaf_json"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/minio/admin/v3/site-replication/info" {
					t.Errorf("disabled replication requested %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"enabled":false}`)
			}))
			defer server.Close()
			// The peer is deliberately not configured: no lookup is needed.
			args := []string{"admin", "replicate", "resync", "status", "b4", "unused-peer"}
			switch mode {
			case "json":
				args = append([]string{"--json"}, args...)
			case "leaf_json":
				args = append(args, "--json")
			}
			result := runCLI(t, server.URL, nil, args...)
			if result.exitCode != 0 || len(result.stderr) != 0 {
				t.Fatalf("disabled query failed: exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			if requests.Load() != 1 {
				t.Errorf("requests=%d, want only the site info query", requests.Load())
			}
			if mode == "text" {
				if !strings.Contains(string(result.stdout), "SiteReplication is not enabled") {
					t.Errorf("missing disabled explanation: %q", result.stdout)
				}
			} else {
				var resultInfo struct {
					Enabled *bool `json:"enabled"`
				}
				if err := json.Unmarshal(result.stdout, &resultInfo); err != nil {
					t.Fatalf("invalid disabled JSON: %v; stdout=%q", err, result.stdout)
				}
				if resultInfo.Enabled == nil || *resultInfo.Enabled {
					t.Errorf("JSON must explicitly report enabled=false: %s", result.stdout)
				}
			}
		})
	}
}

func newResyncJSONTestServer(t *testing.T, metrics http.HandlerFunc) *httptest.Server {
	t.Helper()
	var siteRequests, peerRequests, metricsRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/minio/admin/v3/site-replication/info":
			siteRequests.Add(1)
			_, _ = io.WriteString(w, `{"enabled":true,"sites":[{"deploymentID":"peer-site"}]}`)
		case "/minio/admin/v3/info":
			peerRequests.Add(1)
			_, _ = io.WriteString(w, `{"deploymentID":"peer-site","servers":[]}`)
		case "/minio/admin/v3/metrics":
			metricsRequests.Add(1)
			if q := r.URL.Query(); q.Get("by-depID") != "peer-site" || q.Get("types") != strconv.Itoa(int(madmin.MetricsSiteResync)) || q.Get("n") != "0" {
				t.Errorf("unexpected metrics options: %s", r.URL)
			}
			metrics(w, r)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if siteRequests.Load() != 1 || peerRequests.Load() != 1 || metricsRequests.Load() != 1 {
			t.Errorf("requests: site=%d peer=%d metrics=%d, want one each", siteRequests.Load(), peerRequests.Load(), metricsRequests.Load())
		}
	})
	return server
}

func resyncJSONTestSample(status string, sequence int) madmin.RealtimeMetrics {
	metrics := madmin.RealtimeMetrics{Hosts: []string{"silo1"}}
	if status == "" {
		return metrics
	}
	start := time.Unix(100, 0).UTC()
	metrics.Aggregated.SiteResync = &madmin.SiteResyncMetrics{
		ResyncID:        "resync-test",
		DeplID:          "peer-site",
		ResyncStatus:    status,
		StartTime:       start,
		LastUpdate:      start.Add(time.Duration(sequence+1) * time.Second),
		ReplicatedSize:  int64(sequence+1) << 30,
		ReplicatedCount: int64(sequence + 1),
		FailedCount:     1,
		FailedBuckets:   []string{"failed-bucket"},
		Bucket:          "test-bucket",
		Object:          fmt.Sprintf("object-%d", sequence),
	}
	return metrics
}

type resyncJSONCLI struct {
	records <-chan json.RawMessage
	done    chan struct{}
	err     error
	stderr  bytes.Buffer
}

// The CLI runs with /dev/null as stdin and pipes for output, without a TTY.
// Decode while it is running so the server can wait for each observed sample.
func startResyncJSONCLI(t *testing.T, endpoint string, leafFlag bool) *resyncJSONCLI {
	t.Helper()
	args := []string{"admin", "replicate", "resync", "status", "b4", "peer2"}
	if leafFlag {
		args = append(args, "--json")
	} else {
		args = append([]string{"--json"}, args...)
	}
	command := cliCommand(t, endpoint, []string{
		"MC_HOST_peer2=http://access:secret@" + strings.TrimPrefix(endpoint, "http://"),
	}, args...)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	records := make(chan json.RawMessage, 16)
	process := &resyncJSONCLI{records: records, done: make(chan struct{})}
	command.Stderr = &process.stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		decoder := json.NewDecoder(stdout)
		for {
			var record json.RawMessage
			if err := decoder.Decode(&record); err != nil {
				if !errors.Is(err, io.EOF) {
					process.err = fmt.Errorf("invalid CLI JSON: %w", err)
					_ = command.Process.Kill()
				}
				break
			}
			select {
			case records <- record:
			case <-t.Context().Done():
			}
		}
		close(records)
		waitErr := command.Wait()
		if process.err == nil {
			process.err = waitErr
		}
		close(process.done)
	}()
	t.Cleanup(func() {
		_ = command.Process.Kill()
		select {
		case <-process.done:
		case <-time.After(10 * time.Second):
			t.Error("CLI did not stop after being killed")
		}
	})
	return process
}

func (p *resyncJSONCLI) next(t *testing.T) json.RawMessage {
	t.Helper()
	select {
	case record, ok := <-p.records:
		if !ok {
			t.Fatal("CLI exited without the expected JSON record")
		}
		return record
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for streaming JSON output")
		return nil
	}
}

func (p *resyncJSONCLI) finish(t *testing.T, wantExit int) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("CLI did not exit after the stream finished")
	}
	exitCode := 0
	if p.err != nil {
		var exitErr *exec.ExitError
		if !errors.As(p.err, &exitErr) {
			t.Fatal(p.err)
		}
		exitCode = exitErr.ExitCode()
	}
	if exitCode != wantExit {
		t.Errorf("exit=%d, want %d; stderr=%q", exitCode, wantExit, p.stderr.String())
	}
	for record := range p.records {
		t.Errorf("unexpected JSON after last event: %s", record)
	}
	if p.stderr.Len() != 0 {
		t.Errorf("unexpected stderr: %q", p.stderr.String())
	}
}

func TestAdminReplicateResyncStatusJSONStream(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []string
		leafFlag bool
		final    bool
	}{
		{name: "completed_root_flag", statuses: []string{"", "Pending", "Ongoing", "Ongoing", "Completed"}},
		{name: "completed_leaf_flag", statuses: []string{"", "Pending", "Ongoing", "Ongoing", "Completed"}, leafFlag: true},
		{name: "canceled", statuses: []string{"Ongoing", "Canceled"}},
		{name: "failed", statuses: []string{"Ongoing", "Failed"}},
		{name: "already_completed", statuses: []string{"Completed"}},
		{name: "already_canceled", statuses: []string{"Canceled"}},
		{name: "already_failed", statuses: []string{"Failed"}},
		{name: "lowercase_completed", statuses: []string{"completed"}},
		{name: "lowercase_canceled", statuses: []string{"canceled"}},
		{name: "mixed_case_failed", statuses: []string{"fAiLeD"}},
		{name: "final_packet", statuses: []string{"Ongoing"}, final: true},
		{name: "final_packet_without_resync", statuses: []string{""}, final: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := make(chan struct{})
			disconnected := make(chan struct{})
			server := newResyncJSONTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				for i, status := range tc.statuses {
					sample := resyncJSONTestSample(status, i)
					sample.Final = tc.final
					if err := json.NewEncoder(w).Encode(sample); err != nil {
						t.Errorf("writing sample: %v", err)
						return
					}
					w.(http.Flusher).Flush()
					if i < len(tc.statuses)-1 {
						select {
						case <-observed:
						case <-r.Context().Done():
							return
						case <-t.Context().Done():
							return
						}
					}
				}
				// Keep the response open after the terminal status. The client
				// must cancel its subscription, not wait for EOF or Final=true.
				select {
				case <-r.Context().Done():
					close(disconnected)
				case <-t.Context().Done():
				}
			})
			process := startResyncJSONCLI(t, server.URL, tc.leafFlag)
			for i, status := range tc.statuses {
				var got madmin.RealtimeMetrics
				if err := json.Unmarshal(process.next(t), &got); err != nil {
					t.Fatal(err)
				}
				want := resyncJSONTestSample(status, i)
				want.Final = tc.final
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("sample %d: got %+v, want %+v", i, got, want)
				}
				if i < len(tc.statuses)-1 {
					select {
					case observed <- struct{}{}:
					case <-time.After(10 * time.Second):
						t.Fatal("server stopped before the terminal sample")
					}
				}
			}
			process.finish(t, 0)
			select {
			case <-disconnected:
			case <-time.After(10 * time.Second):
				t.Fatal("metrics subscription remained open after terminal status")
			}
		})
	}
}

func TestAdminReplicateResyncStatusJSONBufferedTail(t *testing.T) {
	server := newResyncJSONTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		// A decoder may have read ahead before cancellation. Nothing after a
		// successfully printed terminal event belongs to this subscription.
		var body bytes.Buffer
		_ = json.NewEncoder(&body).Encode(resyncJSONTestSample("Completed", 0))
		_ = json.NewEncoder(&body).Encode(resyncJSONTestSample("Ongoing", 1))
		body.WriteString("invalid JSON\n")
		_, _ = w.Write(body.Bytes())
	})
	process := startResyncJSONCLI(t, server.URL, false)
	var got madmin.RealtimeMetrics
	if err := json.Unmarshal(process.next(t), &got); err != nil {
		t.Fatal(err)
	}
	if want := resyncJSONTestSample("Completed", 0); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	process.finish(t, 0)
}

func TestAdminReplicateResyncStatusJSONErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		denied    bool
		ongoing   bool
		transport bool
		tail      string
		wantCause string
	}{
		{name: "metrics_forbidden", denied: true, wantCause: "403 Forbidden"},
		{name: "malformed_json", tail: "not JSON", wantCause: "invalid character"},
		{name: "malformed_json_after_sample", ongoing: true, tail: "not JSON", wantCause: "invalid character"},
		{name: "truncated_json", tail: `{"aggregated":`, wantCause: "unexpected EOF"},
		{name: "empty_stream", wantCause: "unexpected EOF"},
		{name: "unexpected_eof_after_sample", ongoing: true, wantCause: "unexpected EOF"},
		{name: "invalid_chunked_transfer", transport: true, wantCause: "invalid byte in chunk length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newResyncJSONTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.transport {
					conn, rw, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("hijacking metrics response: %v", err)
						return
					}
					defer conn.Close()
					_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\ninvalid\r\n")
					_ = rw.Flush()
					return
				}
				if tc.denied {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"Code":"AccessDenied","Message":"Access Denied."}`)
					return
				}
				if tc.ongoing {
					_ = json.NewEncoder(w).Encode(resyncJSONTestSample("Ongoing", 0))
				}
				_, _ = io.WriteString(w, tc.tail)
			})
			process := startResyncJSONCLI(t, server.URL, false)
			if tc.ongoing {
				var got madmin.RealtimeMetrics
				if err := json.Unmarshal(process.next(t), &got); err != nil {
					t.Fatal(err)
				}
				if want := resyncJSONTestSample("Ongoing", 0); !reflect.DeepEqual(got, want) {
					t.Fatalf("lost sample before failure: %+v", got)
				}
			}
			record := process.next(t)
			var got struct {
				Status string       `json:"status"`
				Error  errorMessage `json:"error"`
			}
			if err := json.Unmarshal(record, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status != "error" || got.Error.Message != "Unable to get resync status" || got.Error.Cause.Message == "" || !bytes.Contains(record, []byte(tc.wantCause)) {
				t.Errorf("missing resync request error (%s): %s", tc.wantCause, record)
			}
			process.finish(t, 1)
		})
	}
}

func TestResyncMetricsViewRates(t *testing.T) {
	// Largest counter that can be multiplied by nanoseconds per second in int64.
	const lastSafe = int64(9_223_372_036)

	for _, tc := range []struct {
		name             string
		size, count      int64
		elapsed          time.Duration
		throughput, iops string
	}{
		{
			name: "zero counters", elapsed: time.Second,
			throughput: "0 B/s", iops: "0.00 objs/s",
		},
		{
			name: "subsecond duration", size: 1024, count: 3, elapsed: 500 * time.Millisecond,
			throughput: "2.0 KiB/s", iops: "6.00 objs/s",
		},
		{
			name: "byte counter below last safe value", size: lastSafe - 1, count: 3, elapsed: time.Second,
			throughput: "8.6 GiB/s", iops: "3.00 objs/s",
		},
		{
			name: "byte counter at last safe value", size: lastSafe, count: 3, elapsed: time.Second,
			throughput: "8.6 GiB/s", iops: "3.00 objs/s",
		},
		{
			name: "byte counter at first overflow", size: lastSafe + 1, count: 3, elapsed: time.Second,
			throughput: "8.6 GiB/s", iops: "3.00 objs/s",
		},
		{
			name: "101 GiB in 95.5 seconds", size: 101 << 30, count: 191, elapsed: 95500 * time.Millisecond,
			throughput: "1.1 GiB/s", iops: "2.00 objs/s",
		},
		{
			name: "847 GiB in 13 hours 45 minutes", size: 847 << 30, count: 99_000, elapsed: 13*time.Hour + 45*time.Minute,
			throughput: "18 MiB/s", iops: "2.00 objs/s",
		},
		{
			name: "object counter below last safe value", size: 1024, count: lastSafe - 1, elapsed: time.Second,
			throughput: "1.0 KiB/s", iops: "9223372035.00 objs/s",
		},
		{
			name: "object counter at last safe value", size: 1024, count: lastSafe, elapsed: time.Second,
			throughput: "1.0 KiB/s", iops: "9223372036.00 objs/s",
		},
		{
			name: "object counter at first overflow", size: 1024, count: lastSafe + 1, elapsed: time.Second,
			throughput: "1.0 KiB/s", iops: "9223372037.00 objs/s",
		},
		{
			name: "zero duration", size: lastSafe + 1, count: lastSafe + 1,
		},
		{
			name: "negative duration", size: lastSafe + 1, count: lastSafe + 1, elapsed: -time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(1, 0).UTC()
			m := initResyncMetricsUI("peer")
			m.current = madmin.SiteResyncMetrics{
				ResyncID:        "rate-test",
				ResyncStatus:    "Ongoing",
				StartTime:       start,
				LastUpdate:      start.Add(tc.elapsed),
				ReplicatedSize:  tc.size,
				ReplicatedCount: tc.count,
			}

			// Check the displayed rows with fixed expectations, independent of
			// the rate calculation and platform-specific overflow conversions.
			rendered := reAnsi.ReplaceAllString(m.View(), "")
			rows := make(map[string]string)
			for _, line := range strings.Split(rendered, "\n") {
				if fields := strings.Fields(line); len(fields) > 1 {
					rows[fields[0]] = strings.Join(fields[1:], " ")
				}
			}
			if rows["ResyncID:"] != "rate-test" {
				t.Fatalf("missing resync status table: %s", rendered)
			}
			for label, want := range map[string]string{
				"Throughput:": tc.throughput,
				"IOPs:":       tc.iops,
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
