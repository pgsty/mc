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
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "rb", "b4/bucket")
			if result.exitCode != tc.exit || calls.Load() != 1 {
				t.Fatalf("exit=%d bucket deletion requests=%d, stdout=%s", result.exitCode, calls.Load(), result.stdout)
			}
			if tc.response != "" && !bytes.Contains(result.stdout, []byte(tc.response)) {
				t.Fatalf("missing server error %s in %s", tc.response, result.stdout)
			}
			if tc.exit != 0 {
				var doc struct{ Error errorMessage }
				if err := json.Unmarshal(result.stdout, &doc); err != nil || !strings.Contains(doc.Error.Message, "b4/bucket") {
					t.Fatalf("missing failed target: %s (%v)", result.stdout, err)
				}
			}
		})
	}
}

func TestRbLocalDirectoryChangesAfterStat(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "bucket")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		clnt, perr := fsNew(dir)
		if perr != nil {
			t.Fatal(perr)
		}
		if _, perr := clnt.Stat(t.Context(), StatOptions{}); perr != nil {
			t.Fatal(perr)
		}
		file := filepath.Join(dir, "new-object")
		if replacement {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			file = dir
		}
		if err := os.WriteFile(file, []byte("new data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := clnt.RemoveBucket(t.Context(), false); err == nil {
			t.Fatalf("removed changed directory %s", dir)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "new data" {
			t.Fatalf("concurrent write lost: %q, %v", data, err)
		}
	}
}
