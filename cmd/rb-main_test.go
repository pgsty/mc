// Copyright (c) 2026 PGSTY
//
// This file is part of PGSTY SILO mcli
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
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRbWithoutForceOnlyDeletesEmptyBucket(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		response string
		exit     int
	}{
		{"empty", http.StatusNoContent, "", 0},
		{"contains versions", http.StatusConflict, "BucketNotEmpty", 1},
		{"denied", http.StatusForbidden, "AccessDenied", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
					// The CLI validates the target before deleting it.
				case r.Method == http.MethodDelete && r.URL.Path == "/bucket/" && len(r.URL.Query()) == 0 && r.Header.Get("X-Minio-Force-Delete") == "":
					calls.Add(1)
					w.WriteHeader(tc.code)
					if tc.response != "" {
						_, _ = io.WriteString(w, "<Error><Code>"+tc.response+"</Code><Message>"+tc.response+"</Message></Error>")
					}
				default:
					t.Errorf("unexpected S3 operation: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer server.Close()
			result := runChecksumVerifyCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "rb", "b4/bucket")
			if result.exitCode != tc.exit || calls.Load() != 1 {
				t.Fatalf("exit=%d bucket deletion requests=%d, stdout=%s", result.exitCode, calls.Load(), result.stdout)
			}
		})
	}
}
