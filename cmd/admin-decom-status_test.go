// Copyright (c) 2026 PGSTY
// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAdminDecommissionActivePool(t *testing.T) {
	for _, data := range []string{`{"cmdline":"pool-a","decommissionInfo":{"totalSize":1024,"currentSize":512}}`, `{"cmdline":"pool-a"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/minio/admin/v3/pools/status":
				fmt.Fprint(w, data)
			case "/minio/admin/v3/pools/list":
				fmt.Fprintf(w, "[%s]", data)
			default:
				t.Errorf("unexpected path %q", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		for _, pool := range [][]string{{"pool-a"}, nil} {
			args := append([]string{"admin", "decommission", "status", "b4"}, pool...)
			out := runCLI(t, srv.URL, nil, args...)
			if out.exitCode != 0 || !bytes.Contains(out.stdout, []byte("pool-a")) || !bytes.Contains(out.stdout, []byte("Active")) || len(out.stderr) != 0 {
				t.Errorf("args=%v, exit=%d, stdout=%q stderr=%q", args, out.exitCode, out.stdout, out.stderr)
			}
		}
		srv.Close()
	}
}
