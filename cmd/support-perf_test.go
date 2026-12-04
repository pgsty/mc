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
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
)

// A failed test used to render as an empty object; the error must reach the
// JSON document and the saved report, scrubbed, and name the test it belongs to.
func TestPerfOutputCarriesTestErrors(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("perfsecret99")

	single := convertPerfResult(PerfTestResult{Type: DrivePerfTest, Err: "denied for perfsecret99", Final: true})
	if want := "drive: denied for " + redactedMarker; single.Error != want {
		t.Fatalf("Error = %q, want %q", single.Error, want)
	}
	if !strings.Contains(single.JSON(), `"error"`) {
		t.Fatalf("JSON document hides the failure: %s", single.JSON())
	}

	combined := convertPerfResults([]PerfTestResult{
		{Type: NetPerfTest, Err: "net down"},
		{Type: DrivePerfTest, DriveResult: nil},
		{Type: ClientPerfTest, Err: "client down"},
	})
	if want := "network: net down; client: client down"; combined.Error != want {
		t.Fatalf("combined Error = %q, want %q", combined.Error, want)
	}

	if ok := convertPerfResult(PerfTestResult{Type: DrivePerfTest, Final: true}); ok.Error != "" {
		t.Fatalf("successful test reported an error: %q", ok.Error)
	}
}

// support perf --json must not report success when every test was refused:
// each test prints a document carrying its error and the command exits non-zero.
func TestSupportPerfJSONFailureExitStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"Code":"AccessDenied","Message":"Access Denied."}`))
	}))
	defer server.Close()

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{args: []string{"--json", "support", "perf", "b4"}, want: []string{"network", "drive", "object", "client"}},
		{args: []string{"support", "perf", "drive", "b4", "--json"}, want: []string{"drive"}},
	} {
		result := runCLI(t, server.URL, nil, tc.args...)
		if result.exitCode == 0 {
			t.Fatalf("%v exited 0 although tests failed\nstdout:\n%s\nstderr:\n%s", tc.args, result.stdout, result.stderr)
		}
		decoder := json.NewDecoder(bytes.NewReader(result.stdout))
		var got []string
		for {
			var doc PerfTestOutput
			if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("%v: invalid JSON output: %v\n%s", tc.args, err, result.stdout)
			}
			if doc.Error == "" {
				t.Fatalf("missing failure in %+v", doc)
			}
			name, _, _ := strings.Cut(doc.Error, ":")
			if !strings.Contains(doc.Error, "Access Denied") {
				t.Fatalf("%v: error without the server message: %q", tc.args, doc.Error)
			}
			got = append(got, name)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("%v: failed tests reported = %v, want %v\nstdout:\n%s", tc.args, got, tc.want, result.stdout)
		}
	}
}

const (
	perfBase         = "/minio/admin/v3/speedtest"
	goodNet          = `{"nodeResults":[{"endpoint":"node"}]}`
	goodDrive        = `{"version":"v","endpoint":"node","drivePerf":[{"path":"/disk","readThroughput":9007199254740993}]}`
	unsupportedDrive = `{"endpoint":"node","drivePerf":[{"path":"/disk","error":"not implemented"}]}`
	goodObject       = `{"version":"v","PUTStats":{"servers":[{"endpoint":"n"}]},"GETStats":{"servers":[{"endpoint":"n"}]}}`
	goodSite         = `{"nodeResults":[{"endpoint":"site","rxTotalDuration":1,"txTotalDuration":1}]}`
)

func perfDocuments(t *testing.T, output []byte) []PerfTestOutput {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(output))
	var docs []PerfTestOutput
	for {
		var doc PerfTestOutput
		if err := dec.Decode(&doc); err == io.EOF {
			return docs
		} else if err != nil {
			t.Fatalf("invalid JSON: %v: %s", err, output)
		}
		docs = append(docs, doc)
	}
}

func TestPerfMeasurementsCLI(t *testing.T) {
	for _, tc := range []struct {
		name, kind, body, wantError, wantData string
	}{
		{"empty", "drive", "", "no measurements", ""},
		{"heartbeat", "drive", "{}\n{}", "no measurements", ""},
		{"null", "drive", goodDrive + " null", "null measurement", "9007199254740993"},
		{"corrupt", "drive", goodDrive + " {", "unexpected EOF", "9007199254740993"},
		{"trailing keepalive", "drive", goodDrive + " {}", "", "9007199254740993"},
		{"missing disks", "drive", `{"endpoint":"named","drivePerf":[{}]}`, "no drive measurements", "named"},
		{"net null nodes", "net", `{"nodeResults":null}`, "no measurements", ""},
		{"net placeholder", "net", `{"nodeResults":[{}]}`, "no measurements", ""},
		{"network error", "net", `{"nodeResults":[{"error":"peer offline"},{"endpoint":"healthy"}]}`, "peer offline", "healthy"},
		{"net zero", "net", goodNet + " \n", "", "node"},
		{"net tail", "net", goodNet + " {}", "after measurement", "node"},
		{"site tail", "site-replication", goodSite + " {", "after measurement", "site"},
		{"object zero", "object", goodObject + " {}", "", "\"threads\""},
		{"object decode", "object", goodObject + " [", "reading measurement", "\"threads\""},
		{"only PUT error", "object", `{"version":"v","PUTStats":{"servers":[{"endpoint":"n","err":"offline"}]}}`, "PUT n: offline", "offline"},
		{"object incomplete", "object", `{"version":"v","PUTStats":{"servers":[{"endpoint":"n"}]}}`, "GET: no server measurements", "\"PUT\""},
		{"site empty", "site-replication", "{}", "no measurements", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.body) }))
			defer server.Close()
			result := runCLI(t, server.URL, nil, "support", "perf", tc.kind, "b4", "--json")
			docs := perfDocuments(t, result.stdout)
			if len(docs) != 1 {
				t.Fatalf("docs=%d %s", len(docs), result.stdout)
			}
			wantCode := 0
			if tc.wantError != "" {
				wantCode = 1
			}
			if result.exitCode != wantCode || (tc.wantError == "" && docs[0].Error != "") || !strings.Contains(docs[0].Error, tc.wantError) || !bytes.Contains(result.stdout, []byte(tc.wantData)) {
				t.Fatalf("exit=%d doc=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
		})
	}
}

func TestPerfObjectRoundsAndQuery(t *testing.T) {
	bad := `{"version":"v","PUTStats":{"servers":[{"endpoint":"n","err":"broken secret"}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Encode(); q != "bucket=test&concurrent=2&duration=2s&noclear=true&size=1024" || r.URL.Path != perfBase {
			t.Errorf("unexpected object request: %s", r.URL)
		}
		fmt.Fprint(w, goodObject, bad, bad, goodObject, "{}")
	}))
	defer server.Close()
	r := runCLI(t, server.URL, nil, "support", "perf", "object", "b4", "--json", "--concurrent", "2", "--duration", "2s", "--size", "1KiB", "--bucket", "test", "--noclear")
	docs := perfDocuments(t, r.stdout)
	if r.exitCode != 1 || len(docs) != 1 || docs[0].ObjectResults == nil || len(docs[0].ObjectResults.GETResults.Servers) != 1 || strings.Count(docs[0].Error, "broken") != 1 || bytes.Contains(r.stdout, []byte("broken secret")) {
		t.Fatalf("exit=%d %s", r.exitCode, r.stdout)
	}
	r = runCLI(t, server.URL, nil, "support", "perf", "object", "b4", "--json", "--concurrent", "1", "--duration", "1s")
	if r.exitCode != 1 {
		t.Fatalf("invalid fixed concurrency options: %s", r.stdout)
	}
}

func perfTextCLI(t *testing.T, endpoint string, env []string, args ...string) (cliResult, string) {
	t.Helper()
	cmd := cliCommand(t, endpoint, env, args...)
	cmd.Dir = t.TempDir()
	var out, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	code := cliExitCode(t, cmd)
	return cliResult{out.Bytes(), diagnostics.Bytes(), code}, cmd.Dir
}

func TestPerfSubcommandAliasCLI(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		wantText string
		requests int32
	}{
		{[]string{"client"}, "USAGE:", 0},
		{[]string{"client", "--json"}, "Invalid command usage", 0},
		{[]string{"", "client", "--json"}, "Invalid command usage", 0},
		{[]string{"client", "client", "--json"}, "client: upload:", 1},
		{[]string{"client/", "--json"}, "network:", 4},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == perfBase+"/client/devnull" {
					_, _ = io.CopyN(io.Discard, r.Body, 4096)
				}
				http.Error(w, "forbidden", http.StatusForbidden)
			}))
			defer server.Close()
			env := []string{"MC_HOST_client=http://access:secret@" + strings.TrimPrefix(server.URL, "http://")}
			result, dir := perfTextCLI(t, server.URL, env, append([]string{"support", "perf"}, tc.args...)...)
			if result.exitCode != 1 || calls.Load() != tc.requests || !bytes.Contains(result.stdout, []byte(tc.wantText)) {
				t.Fatalf("exit=%d requests=%d stdout=%s stderr=%s", result.exitCode, calls.Load(), result.stdout, result.stderr)
			}
			if files, err := filepath.Glob(filepath.Join(dir, "*.zip")); err != nil || len(files) > 0 {
				t.Fatalf("unexpected archives %v, err=%v", files, err)
			}
		})
	}
}

func readPerfArchive(t *testing.T, path string) (out PerfTestOutput, hasInfo bool) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != supportFileMode) {
		t.Fatalf("archive permissions: %v %v", st, err)
	}
	z, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	primary := false
	for _, f := range z.File {
		if f.Name == "cluster.info" {
			hasInfo = true
			continue
		}
		if primary || !strings.HasSuffix(f.Name, ".json") {
			t.Fatalf("unexpected entry %s", f.Name)
		}
		body, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(body).Decode(&out)
		body.Close()
		if err != nil {
			t.Fatal(err)
		}
		primary = true
	}
	if !primary {
		t.Fatal("no primary report")
	}
	return out, hasInfo
}

func onlyPerfArchive(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.zip"))
	if err != nil || len(files) != 1 {
		t.Fatalf("archives: %v, %v", files, err)
	}
	return files[0]
}

func TestPerfDefaultAndSkipCLI(t *testing.T) {
	for _, tc := range []struct {
		name, body, driveBody string
		status                int
		skipNet, skipDrive    bool
		driveError            string
		objectFailure         bool
	}{
		{name: "all healthy", status: 200, body: goodNet, driveBody: goodDrive},
		{name: "single node", status: 501, body: `{"Code":"NotImplemented"}`, skipNet: true, driveBody: goodDrive},
		{name: "XML", status: 501, body: "<Error><Code>NotImplemented</Code></Error>", skipNet: true, driveBody: goodDrive},
		{name: "another failure", status: 501, body: `{"Code":"NotImplemented"}`, skipNet: true, driveBody: goodDrive + `{"string":"peer offline"}`, driveError: "peer offline"},
		{name: "truncated XML", status: 501, body: "<Error><Code>NotImplemented</Code>", driveBody: goodDrive},
		{name: "html", status: 501, body: "<html>Not Implemented</html>", driveBody: goodDrive},
		{name: "forbidden", status: 403, body: `{"Code":"NotImplemented"}`, driveBody: goodDrive},
		{name: "unsupported drives", status: 200, body: goodNet, driveBody: unsupportedDrive, skipDrive: true},
		{name: "two skips", status: 501, body: `{"Code":"NotImplemented"}`, skipNet: true, driveBody: "{}" + unsupportedDrive + unsupportedDrive, skipDrive: true},
		{name: "two skips and object failure", status: 501, body: `{"Code":"NotImplemented"}`, skipNet: true, driveBody: unsupportedDrive, skipDrive: true, objectFailure: true},
		{name: "some drives supported", status: 200, body: goodNet, driveBody: goodDrive + unsupportedDrive, driveError: "not implemented"},
		{name: "disk failure", status: 200, body: goodNet, driveBody: unsupportedDrive + `{"drivePerf":[{"path":"/bad","error":"input/output error"}]}`, driveError: "input/output error"},
		{name: "unsupported with throughput", status: 200, body: goodNet, driveBody: `{"drivePerf":[{"path":"/disk","error":"not implemented","writeThroughput":42}]}`, driveError: "not implemented"},
		{name: "node failure", status: 200, body: goodNet, driveBody: unsupportedDrive + `{"string":"not implemented"}`, driveError: "not implemented"},
		{name: "incomplete node", status: 200, body: goodNet, driveBody: unsupportedDrive + `{"version":"v"}`, driveError: "no drive measurements"},
		{name: "truncated stream", status: 200, body: goodNet, driveBody: unsupportedDrive + "{", driveError: "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploads, timings, infos atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case perfBase + "/net":
					http.SetCookie(w, &http.Cookie{Name: "fromNet", Value: "A", Path: "/"})
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				case perfBase + "/drive":
					if q := r.URL.RawQuery; q != "blocksize=4194304&filesize=1073741824" {
						t.Errorf("drive query %s", q)
					}
					fmt.Fprint(w, tc.driveBody)
				case perfBase:
					if q := r.URL.RawQuery; q != "autotune=true&concurrent=32&duration=10s&size=67108864" {
						t.Errorf("object query %s", q)
					}
					fmt.Fprint(w, goodObject)
					if tc.objectFailure {
						fmt.Fprint(w, "{")
					}
				case perfBase + "/client/devnull":
					uploads.Add(1)
					if _, err := r.Cookie("fromNet"); err != nil {
						t.Error("upload lost net affinity cookie")
					}
					_, _ = io.CopyN(io.Discard, r.Body, 1<<14)
					http.SetCookie(w, &http.Cookie{Name: "SRV", Value: "B", Path: "/"})
				case perfBase + "/client/devnull/extratime":
					timings.Add(1)
					if c, err := r.Cookie("SRV"); err != nil || c.Value != "B" {
						t.Error("timing lost upload affinity cookie")
					}
					fmt.Fprint(w, "{}")
				case "/minio/admin/v3/info":
					infos.Add(1)
					fmt.Fprint(w, `{"servers":[{}]}`)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			run := runCLI(t, server.URL, nil, "support", "perf", "b4", "--json")
			docs := perfDocuments(t, run.stdout)
			code := 0
			if tc.driveError != "" || tc.objectFailure || (tc.status != 200 && !tc.skipNet) {
				code = 1
			}
			if len(docs) != 4 || run.exitCode != code || (docs[0].Skipped != "") != tc.skipNet || (tc.skipNet && docs[0].Error != "") || docs[1].DriveResults == nil || docs[2].ObjectResults == nil || docs[3].ClientResults == nil || uploads.Load() != 1 || timings.Load() != 1 || infos.Load() != 0 {
				t.Fatalf("exit=%d: %s %s", run.exitCode, run.stdout, run.stderr)
			}
			if tc.skipNet {
				explicit := runCLI(t, server.URL, nil, "--json", "support", "perf", "net", "b4")
				if explicit.exitCode != 1 || perfDocuments(t, explicit.stdout)[0].Skipped != "" {
					t.Fatal(string(explicit.stdout))
				}
			}
			if (docs[1].Skipped == "drive: not implemented") != tc.skipDrive || (docs[1].Error != "") != (tc.driveError != "") || !strings.Contains(docs[1].Error, tc.driveError) {
				t.Fatalf("drive outcome: %s", docs[1].JSON())
			}
			if tc.skipDrive {
				explicit := runCLI(t, server.URL, nil, "--json", "support", "perf", "drive", "b4")
				doc := perfDocuments(t, explicit.stdout)[0]
				if explicit.exitCode != 1 || doc.Skipped != "" || !strings.Contains(doc.Error, "/disk: not implemented") || doc.DriveResults.Results[0].Perf[0].Error != "not implemented" {
					t.Fatalf("explicit drive: exit=%d %s", explicit.exitCode, explicit.stdout)
				}
			}
			if tc.skipDrive || tc.driveError != "" {
				result, dir := perfTextCLI(t, server.URL, nil, "support", "perf", "b4")
				out, info := readPerfArchive(t, onlyPerfArchive(t, dir))
				if tc.name == "unsupported with throughput" && !bytes.Contains(result.stdout, []byte("42 B/s")) {
					t.Fatalf("text output lost the measured write rate: %s", result.stdout)
				}
				var skipped []string
				for _, doc := range docs {
					if doc.Skipped != "" {
						skipped = append(skipped, doc.Skipped)
						if !strings.Contains(string(result.stdout), "skipped ("+doc.Skipped+")") {
							t.Fatalf("missing text notice for %s: %s", doc.Skipped, result.stdout)
						}
					}
				}
				if result.exitCode != code || out.Skipped != strings.Join(skipped, "; ") || (out.Error != "") != (code == 1) || !strings.Contains(out.Error, tc.driveError) || !info ||
					out.DriveResults == nil || out.ClientResults == nil || out.ObjectResults == nil || !reflect.DeepEqual(out.DriveResults, docs[1].DriveResults) {
					t.Fatalf("archive: exit=%d, %+v", result.exitCode, out)
				}
			}
		})
	}
}

func TestPerfTextPartialAndMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, info     string
		status         int
		quiet, partial bool
	}{
		{"healthy", `{"servers":[{}]}`, 200, false, false},
		{"quiet", "{}", 200, true, false},
		{"denied metadata", `{"Code":"AccessDenied"}`, 403, false, true},
		{"empty message", "{}", 403, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == perfBase+"/drive" {
					if r.URL.RawQuery != "blocksize=4096&filesize=16384&serial=true" {
						t.Errorf("drive options %s", r.URL.RawQuery)
					}
					fmt.Fprint(w, goodDrive)
					if tc.partial {
						fmt.Fprint(w, `{"string":"offline secret"}{"endpoint":"peer","drivePerf":[{"path":"bad","error":"I/O secret"}]}`)
					}
				} else {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.info)
				}
			}))
			defer server.Close()
			args := []string{"support", "perf", "drive", "b4", "--serial", "--filesize", "16KiB", "--blocksize", "4KiB"}
			if tc.quiet {
				args = append(args, "--quiet")
			}
			result, dir := perfTextCLI(t, server.URL, nil, args...)
			out, info := readPerfArchive(t, onlyPerfArchive(t, dir))
			code := 0
			if tc.partial {
				code = 1
			}
			if result.exitCode != code || bytes.Contains(result.stdout, []byte("\x1b")) || bytes.Contains(result.stdout, []byte("/disk")) == tc.quiet || info != (tc.name == "healthy") || out.DriveResults.Results[0].Perf[0].ReadThroughput != 9007199254740993 {
				t.Fatalf("exit=%d info=%v %s %s", result.exitCode, info, result.stdout, result.stderr)
			}
			if tc.partial && (len(out.DriveResults.Results) != 3 || !strings.Contains(out.Error, "offline") || strings.Contains(out.JSON(), " secret")) {
				t.Fatalf("archive %s", out.JSON())
			}
			if !info && bytes.Count(result.stderr, []byte("omitting cluster.info: ")) != 1 {
				t.Fatal(string(result.stderr))
			}
		})
	}
}

func TestPerfSiteStatusAndPartialRate(t *testing.T) {
	for _, body := range []string{`{"error":"forbidden"}`, `{"Code":"AccessDenied"}`, "{}", "null", `{"nodeResults":[{"endpoint":"peer","tx":1073741824,"txTotalDuration":10000000000,"rxTotalDuration":-1,"error":"disconnected secret"}]}`} {
		status := 403
		switch body {
		case "null":
			status = 501
		case "{}":
			status = 500
		default:
			if strings.Contains(body, "nodeResults") {
				status = 200
			}
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == perfBase+"/site" {
				w.WriteHeader(status)
				fmt.Fprint(w, body)
			} else {
				fmt.Fprint(w, `{"servers":[{}]}`)
			}
		}))
		r := runCLI(t, server.URL, nil, "--json", "support", "perf", "site-replication", "b4")
		text, dir := perfTextCLI(t, server.URL, nil, "support", "perf", "site-replication", "b4")
		server.Close()
		out, _ := readPerfArchive(t, onlyPerfArchive(t, dir))
		docs := perfDocuments(t, r.stdout)
		if len(docs) != 1 || r.exitCode != 1 || text.exitCode != 1 || out.Error != docs[0].Error || !strings.HasPrefix(out.Error, "siteReplication: ") {
			t.Fatalf("status %d %s %s", status, r.stdout, text.stdout)
		}
		if status == 200 && (!bytes.Contains(text.stdout, []byte("102 MiB/s")) || !bytes.Contains(text.stdout, []byte(crossTickCell)) || strings.Contains(out.JSON(), "disconnected secret")) {
			t.Fatal(string(text.stdout))
		}
	}
}

type perfBrokenWriter struct {
	writeErr, closeErr error
	closed             bool
}

func (w *perfBrokenWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(p), nil
}
func (w *perfBrokenWriter) Close() error { w.closed = true; return w.closeErr }

func TestPerfArchiveWriteFailure(t *testing.T) {
	for _, dst := range []*perfBrokenWriter{{writeErr: errors.New("disk full")}, {closeErr: errors.New("close failed")}} {
		err := writePerfArchive(dst, PerfTestOutput{Error: "benchmark failed"}, "test", nil)
		if err == nil || !dst.closed {
			t.Fatalf("writePerfArchive: err=%v closed=%v", err, dst.closed)
		}
	}
}

func TestPerfArchiveCollision(t *testing.T) {
	// All destination attempts target the same second and alias. Each attempt
	// can recover its own measurement, whichever goroutine wins the open.
	dir := t.TempDir()
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	name := filepath.Join(dir, "b4-perf_20261202000000")
	type outcome struct {
		id  string
		err error
	}
	done := make(chan outcome, 2)
	for _, id := range []string{"first run", "second run"} {
		go func() { done <- outcome{id, savePerfReport(PerfTestOutput{Error: id}, name, nil)} }()
	}
	a, b := <-done, <-done
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, os.ErrExist) {
		t.Fatalf("archive collision: %v %v", a.err, b.err)
	}
	primary, _ := readPerfArchive(t, name+".zip")
	recovery := onlyPerfArchive(t, temp)
	spare, _ := readPerfArchive(t, recovery)
	if primary.Error != a.id || spare.Error != b.id || !strings.Contains(b.err.Error(), recovery) {
		t.Fatalf("winner=%s recovered=%s diagnostic=%v", primary.Error, spare.Error, b.err)
	}
}

func TestPerfHTTPBodyReadFailure(t *testing.T) {
	for _, tc := range []struct{ kind, body string }{{"net", goodNet}, {"site-replication", goodSite}, {"drive", goodDrive}, {"object", goodObject}} {
		t.Run(tc.kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+20))
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			result := runCLI(t, server.URL, nil, "support", "perf", tc.kind, "b4", "--json")
			doc := perfDocuments(t, result.stdout)[0]
			if result.exitCode != 1 || !strings.Contains(doc.Error, "EOF") || doc.DriveResults == nil && doc.NetResults == nil && doc.SiteReplicationResults == nil && doc.ObjectResults == nil {
				t.Fatalf("truncated response: %s", result.stdout)
			}
		})
	}
}

func TestPerfReadErrorWithCompleteFrame(t *testing.T) {
	for _, single := range []bool{false, true} {
		// A reader can deliver the last bytes and a one-time error together.
		body := iotest.DataErrReader(iotest.TimeoutReader(strings.NewReader(goodDrive)))
		var endpoint string
		err := readPerfFrames(body, single, func(frame *DriveTestResult) {
			endpoint = frame.Endpoint
		})
		if endpoint != "node" || !errors.Is(err, iotest.ErrTimeout) {
			t.Errorf("single=%t: got endpoint %q and error %v", single, endpoint, err)
		}
	}
}

func TestPerfArchiveErrorKeepsBenchmarkReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == perfBase+"/drive" {
			fmt.Fprint(w, `{"string":"peer offline"}`)
		} else {
			fmt.Fprint(w, `{"servers":[{}]}`)
		}
	}))
	defer server.Close()
	missing := filepath.Join(t.TempDir(), "missing")
	cmd := cliCommand(t, server.URL, []string{"TMPDIR=" + missing, "TMP=" + missing, "TEMP=" + missing}, "support", "perf", "drive", "b4")
	cmd.Dir = t.TempDir()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if code := cliExitCode(t, cmd); code != 1 || !strings.Contains(out.String(), "peer offline") ||
		!strings.Contains(out.String(), missing) || strings.Contains(out.String(), "report saved") {
		t.Fatalf("exit %d: %s", code, out.String())
	}
}

func TestPerfStructuredErrorCode(t *testing.T) {
	const doc = "<Error><Code>NotImplemented</Code></Error>"
	for _, body := range []string{"noise" + doc, doc + "broken", doc + doc, doc + "{", "<Error><Code>NotImplemented</Code>", `{"Code":"NotImplemented","Message":[]}`} {
		if got := parseAdminError([]byte(body)).Code; got != "" {
			t.Fatalf("parsed code %s from %q", got, body)
		}
	}
	if parseAdminError([]byte("<!--gateway-->"+doc+"<!--end-->")).Code != "NotImplemented" {
		t.Fatal("lost valid XML code")
	}
}

func TestPerfMoveFailures(t *testing.T) {
	errClose := errors.New("failed to close destination")
	writer := &perfBrokenWriter{closeErr: errClose}
	if err := copySupportFile(writer, io.NopCloser(strings.NewReader("report"))); !errors.Is(err, errClose) {
		t.Fatalf("lost close error: %v", err)
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "source")
	dst := filepath.Join(tmp, "final")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := moveFileWithFlags(src, dst, os.O_EXCL); err == nil {
		t.Fatal("copied a directory as a report")
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete destination: %v", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source lost: %v", err)
	}
}
