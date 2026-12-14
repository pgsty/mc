// Copyright (c) 2026 PGSTY
// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
)

func encryptedAdminResponse(t *testing.T, body string) http.HandlerFunc {
	t.Helper()
	data, err := madmin.EncryptData("secret", []byte(body)) // Matches the CLI harness's b4 alias.
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	}
}

func TestAdminServiceAccountListExpiration(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /minio/admin/v3/list-service-accounts", encryptedAdminResponse(t, `{"accounts":[
		{"accessKey":"omitted"},
		{"accessKey":"null","expiration":null},
		{"accessKey":"sentinel","expiration":"1970-01-01T00:00:00Z"},
		{"accessKey":"expiring","expiration":"2030-01-01T00:00:00Z"}
	]}`))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	args := []string{"admin", "user", "svcacct", "list", "b4", "test-user"}
	out := runCLI(t, srv.URL, nil, args...)
	if out.exitCode != 0 || len(out.stderr) != 0 || bytes.Count(out.stdout, []byte("no-expiry")) != 3 || !bytes.Contains(out.stdout, []byte("2030-01-01")) {
		t.Fatalf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
	}
	out = runCLI(t, srv.URL, nil, append([]string{"--json"}, args...)...)
	if out.exitCode != 0 || len(out.stderr) != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
	}
	dec := json.NewDecoder(bytes.NewReader(out.stdout))
	for _, key := range []string{"omitted", "null", "sentinel", "expiring"} {
		var record acctMessage
		if err := dec.Decode(&record); err != nil || record.Status != "success" || record.AccessKey != key || (record.Expiration != nil) != (key == "expiring") {
			t.Fatalf("invalid record for %s: %v, stdout=%s", key, err, out.stdout)
		}
	}
}

func TestAdminConfigIncompleteEnvLine(t *testing.T) {
	const body = "# MINIO_SITE_NAME=site=one\n# MINIO_SITE_REGION\nsite name=site\n# MINIO_OTHER"
	mux := http.NewServeMux()
	response := encryptedAdminResponse(t, body)
	mux.HandleFunc("GET /minio/admin/v3/get-config-kv", response)
	mux.HandleFunc("GET /minio/admin/v3/config", response)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, args := range [][]string{{"admin", "config", "get", "b4", "site"}, {"admin", "config", "export", "b4"}} {
		out := runCLI(t, srv.URL, nil, args...)
		if out.exitCode != 0 || len(out.stderr) != 0 || string(out.stdout) != body+"\n" {
			t.Errorf("args=%v exit=%d stdout=%q stderr=%q", args, out.exitCode, out.stdout, out.stderr)
		}
	}
}

func TestAdminTraceMissingHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /minio/admin/v3/trace", func(w http.ResponseWriter, _ *http.Request) {
		enc := json.NewEncoder(w)
		for _, event := range []madmin.TraceInfo{
			{TraceType: madmin.TraceS3, FuncName: "s3.GetObject", Path: "/bucket/key"},
			{TraceType: madmin.TraceInternal, FuncName: "internal.Check", Path: "/check"},
			{TraceType: madmin.TraceS3, FuncName: "s3.HeadBucket", HTTP: &madmin.TraceHTTPStats{
				RespInfo: madmin.TraceResponseInfo{StatusCode: http.StatusOK},
			}},
		} {
			_ = enc.Encode(event)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, flags := range [][]string{nil, {"--verbose"}, {"--json"}} {
		args := append([]string{"admin", "trace"}, flags...)
		out := runCLI(t, srv.URL, nil, append(args, "b4")...)
		// The finite test stream ends with EOF, which the CLI reports as an error.
		if out.exitCode != 1 || !bytes.Contains(out.stdout, []byte("s3.GetObject")) ||
			!bytes.Contains(out.stdout, []byte("internal.Check")) || !bytes.Contains(out.stdout, []byte("s3.HeadBucket")) {
			t.Fatalf("args=%v exit=%d stdout=%s stderr=%s", args, out.exitCode, out.stdout, out.stderr)
		}
		if len(flags) == 0 || flags[0] != "--json" {
			if !bytes.Contains(out.stderr, []byte("EOF")) || !bytes.Contains(out.stdout, []byte("200 OK")) {
				t.Errorf("args=%v stdout=%s stderr=%s", args, out.stdout, out.stderr)
			}
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(out.stdout))
		for _, api := range []string{"s3.GetObject", "internal.Check", "s3.HeadBucket"} {
			var record shortTraceMsg
			if err := dec.Decode(&record); err != nil || record.FuncName != api || (record.CallStats != nil) != (api == "s3.HeadBucket") {
				t.Fatalf("invalid trace for %s: %v, stdout=%s", api, err, out.stdout)
			}
		}
	}
}

func TestAdminHealProgress(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /minio/admin/v3/background-heal/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"sets":[{"disks":[
			{"state":"ok","path":"/data1"},
			{"state":"ok","path":"/data2","healing":true,
			 "heal_info":{"started":"2026-01-01T00:00:00Z","last_update":"2026-01-01T00:00:00Z"}},
			{"state":"ok","path":"/data3","healing":true}
		]},{"disks":[
			{"set_index":1,"state":"ok","usedspace":9223372036854775808},
			{"set_index":1,"state":"ok","healing":true,"usedspace":4611686018427387904,
			 "heal_info":{"started":"2026-01-01T00:00:00Z","last_update":"2026-01-01T00:00:01Z","items_healed":5}}
		]},{"disks":[
			{"set_index":2,"state":"ok","usedspace":100},
			{"set_index":2,"state":"ok","healing":true,"usedspace":29,"heal_info":{}}
		]}]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	out := runCLI(t, srv.URL, nil, "admin", "heal", "--verbose", "b4")
	for _, want := range []string{"Progress: 0%", "Progress: 50%", "Progress: 29%", "/data3", "Heal rate: 5 obj/s"} {
		if out.exitCode != 0 || len(out.stderr) != 0 || !strings.Contains(string(out.stdout), want) {
			t.Fatalf("want %q, exit=%d stdout=%s stderr=%s", want, out.exitCode, out.stdout, out.stderr)
		}
	}
}

func TestAdminHealClientFailure(t *testing.T) {
	// Inject the failure only in the isolated CLI process, after the admin
	// client succeeds but before an object client is available.
	if os.Getenv(cliHelperEnv) == "1" {
		S3New = func(*Config) (Client, *probe.Error) {
			return nil, probe.NewError(errors.New("object client unavailable"))
		}
		TestCLIHelperProcess(t)
		return
	}
	cmd := cliCommand(t, "http://127.0.0.1:1", nil, "admin", "heal", "b4")
	cmd.Args[1] = "-test.run=^" + t.Name() + "$"
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if exit := cliExitCode(t, cmd); exit != 1 || !strings.Contains(stderr.String(), "object client unavailable") {
		t.Fatalf("exit=%d stderr=%s", exit, stderr.String())
	}
}
