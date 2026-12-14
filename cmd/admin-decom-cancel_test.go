// Copyright (c) 2026 PGSTY
// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/madmin-go/v3"
)

// Check the entire exchange, including the absence of any extra mutations.
func runPoolCLI(t *testing.T, request string, code int, body string, args ...string) cliResult {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Method + " " + r.URL.RequestURI(); got != request {
			t.Errorf("request = %q, want %q", got, request)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	out := runCLI(t, srv.URL, nil, append([]string{"admin", "decommission"}, args...)...)
	if calls.Load() != 1 {
		t.Fatalf("got %d requests, want only %s, stdout=%s stderr=%s", calls.Load(), request, out.stdout, out.stderr)
	}
	return out
}

const (
	listPoolsRequest = "GET /minio/admin/v3/pools/list"
	drainingPool     = `{"id":1,"cmdline":"pool-b","decommissionInfo":{"startTime":"2026-01-01T00:00:00Z","totalSize":4096,"currentSize":1024,"objectsDecommissioned":27}}`
	terminalPools    = `{"id":2,"cmdline":"done","decommissionInfo":{"startTime":"2026-01-01T00:00:00Z","complete":true}},
		{"id":3,"cmdline":"canceled","decommissionInfo":{"startTime":"2026-01-01T00:00:00Z","canceled":true}},
		{"id":4,"cmdline":"failed","decommissionInfo":{"startTime":"2026-01-01T00:00:00Z","failed":true}}`
)

func TestAdminDecommissionCancelList(t *testing.T) {
	const (
		active  = `{"id":0,"cmdline":"pool-a","decommissionInfo":{"totalSize":4096,"currentSize":1024}}`
		missing = `{"cmdline":"missing"},{"cmdline":"null","decommissionInfo":null}`
		invalid = `{"id":6,"cmdline":"pool-g","decommissionInfo":{"startTime":"2026-02-02T00:00:00Z","totalSize":1,"currentSize":2}}`
	)
	for _, tc := range []struct {
		name, body, want string
	}{
		{"omitted and null", "[" + missing + "]", "[]"},
		{"active before draining", "[" + active + "," + drainingPool + "]", "[" + drainingPool + "]"},
		{"terminal", "[" + terminalPools + "]", "[]"},
		{"empty", "[]", "[]"},
		{"null list", "null", "[]"},
		{"mixed", "[" + missing + "," + active + "," + drainingPool + "," + terminalPools + "," + invalid + "]", "[" + drainingPool + "," + invalid + "]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runPoolCLI(t, listPoolsRequest, http.StatusOK, tc.body, "cancel", "b4/")
			if out.exitCode != 0 || len(out.stderr) != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
			}
			text := string(out.stdout)
			var want []madmin.PoolStatus
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if len(want) == 0 {
				if strings.TrimSpace(text) != "No pools are currently being decommissioned." {
					t.Errorf("empty list = %q", text)
				}
			} else {
				if strings.Count(text, "Draining") != len(want) || !strings.Contains(text, "2nd") ||
					!strings.Contains(text, "pool-b") || !strings.Contains(text, "3.0 KiB (used) / 4.0 KiB (total)") {
					t.Errorf("incorrect draining pools: %s", text)
				}
				if len(want) == 2 && (!strings.Contains(text, "pool-g") || !strings.Contains(text, "N/A")) {
					t.Errorf("invalid capacity: %s", text)
				}
				for _, absent := range []string{"pool-a", "missing", "null", "done", "canceled", "failed", "EiB"} {
					if strings.Contains(text, absent) {
						t.Errorf("unexpected %q in %s", absent, text)
					}
				}
			}

			out = runPoolCLI(t, listPoolsRequest, http.StatusOK, tc.body, "cancel", "--json", "b4")
			var got []madmin.PoolStatus
			if err := json.Unmarshal(out.stdout, &got); err != nil || out.exitCode != 0 || len(out.stderr) != 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("want %s, exit=%d stdout=%s stderr=%s err=%v", tc.want, out.exitCode, out.stdout, out.stderr, err)
			}
		})
	}
}

func TestAdminDecommissionCancelPool(t *testing.T) {
	const pool = "http://server{5...8}/disk{1...4}"
	request := "POST /minio/admin/v3/pools/cancel?pool=" + url.QueryEscape(pool)
	out := runPoolCLI(t, request, http.StatusOK, "", "cancel", "b4", pool)
	if out.exitCode != 0 || len(out.stderr) != 0 || !bytes.Contains(out.stdout, []byte(pool)) || !bytes.Contains(out.stdout, []byte("canceled")) {
		t.Errorf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
	}
	out = runPoolCLI(t, request, http.StatusOK, "", "cancel", "--json", "b4", pool)
	var result struct{ Status, Pool string }
	if err := json.Unmarshal(out.stdout, &result); err != nil || result.Status != "success" || result.Pool != pool || out.exitCode != 0 || len(out.stderr) != 0 {
		t.Errorf("exit=%d stdout=%s stderr=%s err=%v", out.exitCode, out.stdout, out.stderr, err)
	}
}

func TestAdminDecommissionCancelErrors(t *testing.T) {
	const denied = `{"Code":"AccessDenied","Message":"Access Denied."}`
	for _, tc := range []struct {
		request string
		args    []string
	}{
		{listPoolsRequest, []string{"b4"}},
		{"POST /minio/admin/v3/pools/cancel?pool=pool-b", []string{"b4", "pool-b"}},
	} {
		out := runPoolCLI(t, tc.request, http.StatusForbidden, denied, append([]string{"cancel"}, tc.args...)...)
		if out.exitCode != 1 || len(out.stdout) != 0 || !bytes.Contains(out.stderr, []byte("Access Denied")) {
			t.Errorf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
		}
		out = runPoolCLI(t, tc.request, http.StatusForbidden, denied, append([]string{"cancel", "--json"}, tc.args...)...)
		var result struct{ Status string }
		if err := json.Unmarshal(out.stdout, &result); err != nil || result.Status != "error" || out.exitCode != 1 ||
			!bytes.Contains(out.stdout, []byte("Access Denied")) || len(bytes.TrimSpace(out.stderr)) != 0 {
			t.Errorf("exit=%d stdout=%s stderr=%s err=%v", out.exitCode, out.stdout, out.stderr, err)
		}
	}
}

func TestAdminDecommissionCancelHelp(t *testing.T) {
	out := runCLI(t, "", nil, "admin", "decommission", "cancel", "--help")
	text := string(out.stdout)
	if out.exitCode != 0 || !strings.Contains(text, "ALIAS [POOL]") || !strings.Contains(text, "without canceling") ||
		strings.Contains(text, "Cancel all") {
		t.Errorf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
	}
}

func TestAdminDecommissionCancelInvalidArguments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid invocation sent %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	for _, args := range [][]string{nil, {"b4", ""}, {"b4", " "}, {"b4", "pool-a", "pool-b"}} {
		out := runCLI(t, srv.URL, nil, append([]string{"--json", "admin", "decommission", "cancel"}, args...)...)
		var result struct{ Status string }
		if err := json.Unmarshal(out.stdout, &result); err != nil || result.Status != "error" || out.exitCode != 1 ||
			!bytes.Contains(out.stdout, []byte("Invalid command usage")) {
			t.Errorf("args=%v exit=%d stdout=%s stderr=%s err=%v", args, out.exitCode, out.stdout, out.stderr, err)
		}
	}
}
