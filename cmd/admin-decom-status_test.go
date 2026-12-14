// Copyright (c) 2026 PGSTY
// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/minio/madmin-go/v3"
)

func TestAdminDecommissionActivePool(t *testing.T) {
	for _, data := range []string{`{"cmdline":"pool-a","decommissionInfo":{"totalSize":1024,"currentSize":512}}`, `{"cmdline":"pool-a"}`} {
		for _, out := range []cliResult{
			runPoolCLI(t, "GET /minio/admin/v3/pools/status?pool=pool-a", http.StatusOK, data, "status", "b4", "pool-a"),
			runPoolCLI(t, listPoolsRequest, http.StatusOK, "["+data+"]", "status", "b4"),
		} {
			if out.exitCode != 0 || !bytes.Contains(out.stdout, []byte("pool-a")) || !bytes.Contains(out.stdout, []byte("Active")) || len(out.stderr) != 0 {
				t.Errorf("response=%s exit=%d stdout=%q stderr=%q", data, out.exitCode, out.stdout, out.stderr)
			}
		}
	}
}

func TestAdminDecommissionCapacity(t *testing.T) {
	const pool = `{"cmdline":"pool-b","decommissionInfo":{"startTime":"2024-01-01T00:00:00Z","totalSize":%d,"currentSize":%d,"startSize":%d}}`
	for _, tc := range []struct {
		name                  string
		total, current, start int64
		list, single          string
	}{
		{"normal", 4096, 1024, 512, "75.0% (total: 4.0 KiB)", "[3.0 KiB/4.0 KiB]"},
		{"zero", 0, 0, 0, "0% (total: 0B)", "starting"},
		{"excess free space", 1, 2, 0, "N/A", "unavailable"},
		{"negative total", -1, 0, 0, "N/A", "unavailable"},
		{"negative free space", 4096, -1 << 63, 0, "N/A", "unavailable"},
		{"negative initial free space", 4096, 1024, -1 << 63, "75.0% (total: 4.0 KiB)", "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(pool, tc.total, tc.current, tc.start)
			check := func(out cliResult, want string) {
				t.Helper()
				if out.exitCode != 0 || len(out.stderr) != 0 || !bytes.Contains(out.stdout, []byte(want)) || bytes.Contains(out.stdout, []byte("EiB")) {
					t.Errorf("want %q, exit=%d stdout=%s stderr=%s", want, out.exitCode, out.stdout, out.stderr)
				}
			}
			check(runPoolCLI(t, listPoolsRequest, http.StatusOK, "["+body+"]", "status", "b4"), tc.list)
			check(runPoolCLI(t, "GET /minio/admin/v3/pools/status?pool=pool-b", http.StatusOK, body, "status", "b4", "pool-b"), tc.single)
		})
	}
}

func TestAdminDecommissionStatusJSON(t *testing.T) {
	const pool = `{"cmdline":"pool-b","decommissionInfo":{"totalSize":1,"currentSize":2}}`
	out := runPoolCLI(t, listPoolsRequest, http.StatusOK, `[{"cmdline":"active"},`+pool+`]`, "status", "--json", "b4")
	var pools []madmin.PoolStatus
	if err := json.Unmarshal(out.stdout, &pools); err != nil || out.exitCode != 0 || len(out.stderr) != 0 ||
		len(pools) != 2 || pools[0].Decommission != nil || pools[1].Decommission == nil || pools[1].Decommission.CurrentSize != 2 {
		t.Errorf("exit=%d stdout=%s stderr=%s err=%v", out.exitCode, out.stdout, out.stderr, err)
	}
	out = runPoolCLI(t, "GET /minio/admin/v3/pools/status?pool=pool-b", http.StatusOK, pool, "status", "--json", "b4", "pool-b")
	var single madmin.PoolStatus
	if err := json.Unmarshal(out.stdout, &single); err != nil || out.exitCode != 0 || len(out.stderr) != 0 ||
		single.Decommission == nil || single.Decommission.CurrentSize != 2 || single.Decommission.TotalSize != 1 {
		t.Errorf("exit=%d stdout=%s stderr=%s err=%v", out.exitCode, out.stdout, out.stderr, err)
	}
}
