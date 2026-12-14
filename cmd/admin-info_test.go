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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminInfoExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		json     bool
		denied   bool
		wantExit int
	}{
		{name: "json denied", json: true, denied: true, wantExit: 1},
		{name: "text denied", denied: true, wantExit: 1},
		{name: "json success", json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/minio/admin/v3/info" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.denied {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"Code":"AccessDenied","Message":"Access Denied."}`)
					return
				}
				_, _ = io.WriteString(w, `{"servers":[]}`)
			}))
			defer server.Close()

			args := []string{"admin", "info", "b4"}
			if tc.json {
				args = append([]string{"--json"}, args...)
			}
			result := runCLI(t, server.URL, nil, args...)
			if result.exitCode != tc.wantExit {
				t.Fatalf("exit=%d, want %d; stdout=%s stderr=%s", result.exitCode, tc.wantExit, result.stdout, result.stderr)
			}
			if tc.json {
				var record clusterStruct
				if err := json.Unmarshal(result.stdout, &record); err != nil {
					t.Fatalf("expected one JSON record: %v; stdout=%s", err, result.stdout)
				}
				wantStatus := "success"
				if tc.denied {
					wantStatus = "error"
					if record.Error != "Access Denied." {
						t.Fatalf("unexpected error: %q", record.Error)
					}
				}
				if record.Status != wantStatus || len(result.stderr) != 0 {
					t.Fatalf("status=%q stderr=%s", record.Status, result.stderr)
				}
			} else if !bytes.Contains(result.stderr, []byte("Access Denied")) {
				t.Fatalf("missing text error: %s", result.stderr)
			}
		})
	}
}

func TestAdminInfoPoolSummary(t *testing.T) {
	for _, tc := range []struct {
		name, backend, disks string
		want                 []string
	}{
		{
			"sparse pool IDs",
			`"totalSets":[1,2,3,4],"totalDrivesPerSet":[4,4,4,4]`,
			`{"pool_index":3,"totalspace":4096,"availspace":1024},{"pool_index":1,"totalspace":2048,"availspace":1024}`,
			[]string{"2nd", "50.0% (total: 2.0 KiB)", "4th", "75.0% (total: 4.0 KiB)"},
		},
		{
			"pool beyond drive metadata",
			`"totalSets":[1],"totalDrivesPerSet":[4]`,
			`{"pool_index":0,"totalspace":1024,"availspace":512},{"pool_index":2,"totalspace":1024}`,
			[]string{"1st", "50.0% (total: 1.0 KiB)", "3rd", "N/A"},
		},
		{
			"missing drive metadata",
			`"totalSets":[1]`,
			`{"pool_index":0}`,
			[]string{"node-a", "Pool: 1", "1st", "N/A", "N/A", "1"},
		},
		{
			"missing set count and unassigned disk",
			`"totalDrivesPerSet":[4]`,
			`{"pool_index":0,"disk_index":-1,"totalspace":1024},{"pool_index":0,"totalspace":2048,"availspace":512}`,
			[]string{"1st", "75.0% (total: 2.0 KiB)", "4", "N/A"},
		},
		{
			"excess free space",
			`"totalSets":[1],"totalDrivesPerSet":[4]`,
			`{"pool_index":0,"totalspace":1,"availspace":2}`,
			[]string{"1st", "N/A"},
		},
		{
			"overflowing drive totals",
			`"totalSets":[1],"totalDrivesPerSet":[4]`,
			`{"totalspace":18446744073709551615},{"disk_index":1,"totalspace":2}`,
			[]string{"1st", "N/A"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/minio/admin/v3/info" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, `{"backend":{"backendType":"Erasure",`+tc.backend+`},"servers":[{"endpoint":"node-a","state":"online","drives":[`+tc.disks+`]}]}`)
			}))
			defer server.Close()
			out := runCLI(t, server.URL, nil, "admin", "info", "b4")
			if out.exitCode != 0 || len(out.stderr) != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", out.exitCode, out.stdout, out.stderr)
			}
			rest := string(out.stdout)
			for _, want := range tc.want {
				var found bool
				_, rest, found = strings.Cut(rest, want)
				if !found {
					t.Fatalf("want %q in order, got %s", tc.want, out.stdout)
				}
			}
		})
	}
}
