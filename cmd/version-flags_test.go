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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// An explicit empty selector is not a request for the current version.
func TestEmptyVersionSelectors(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	const src = "b4/bucket/key"
	for _, tc := range []struct {
		flag string
		args []string
	}{
		{"--version-id", []string{"rm", "--vid", "", src}},
		{"--version-id", []string{"rm", "--version-id=", src}},
		{"--rewind", []string{"cp", "--rewind=", src, "b4/dst/key"}},
		{"--version-id", []string{"get", "--vid=", src, t.TempDir()}},
		{"--version-id", []string{"head", "--version-id=", src}},
		{"--rewind", []string{"cat", "--rewind=", src}},
		{"--version-id", []string{"stat", "--vid=", src}},
		{"--rewind", []string{"stat", "--rewind=", src}},
		{"--rewind", []string{"ls", "--rewind=", "b4/bucket/"}},
		{"--rewind", []string{"du", "--rewind=", "b4/bucket/"}},
		{"--rewind", []string{"tree", "--rewind=", "b4/bucket/"}},
		{"--version-id", []string{"ilm", "restore", "--vid=", src}},
	} {
		args := append([]string{"--json"}, tc.args...)
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, args...)
		if seen := requests.Swap(0); r.exitCode != 1 || !bytes.Contains(r.stdout, []byte(tc.flag)) || seen != 0 {
			t.Errorf("%q exit=%d requests=%d stdout=%s stderr=%s", tc.args, r.exitCode, seen, r.stdout, r.stderr)
		}
	}
}

func TestVersionSourcePreflight(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	root := t.TempDir()
	file := filepath.Join(root, "current")
	if err := os.WriteFile(file, []byte("current data"), 0o600); err != nil {
		t.Fatal(err)
	}
	const remote = "b4/bucket/key"
	for _, args := range [][]string{
		{"cp", "--vid=null", file, remote},
		{"cp", "--rewind=1h", remote, file, "b4/dst/"},
		{"cat", "--version-id=v1", file},
		{"cat", "--rewind=1h", remote, "-"},
		{"cat", "--rewind=1h"},
		{"head", "--vid=v1", file},
		{"head", "--rewind=1h"},
		{"stat", "--vid=v1", file},
		{"stat", "--versions", remote, file},
		{"ls", "--versions", "b4/bucket/", root},
		{"ls", "--rewind=1h"},
		{"find", "--versions", root},
		{"du", "--versions", root},
		{"tree", "--rewind=1h", root},
		{"stat", "--vid=v1", "b4/bucket/"},
		{"stat", "--vid=v1", "b4"},
		{"cp", "--vid=v1", "b4/bucket", root},
	} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json"}, args...)...)
		if n := requests.Swap(0); r.exitCode != 1 || n != 0 || !bytes.Contains(r.stdout, []byte("--")) ||
			bytes.Contains(r.stdout, []byte("current data")) || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
			t.Errorf("%q exit=%d requests=%d stdout=%s stderr=%s", args, r.exitCode, n, r.stdout, r.stderr)
		}
	}
}

// Some compatible stores accept literal empty segments in object names.
func TestVersionDisplayTrailingSeparators(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{"/bucket/sub/entry//", "entry//"},
		{"/bucket//", "/"},
		{"/bucket///", "//"},
		{"/bucket//entry//", "entry//"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			key := tc.key
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("object-lock") {
					_, _ = w.Write([]byte("<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"))
					return
				}
				if r.URL.Path != key || !r.URL.Query().Has("legal-hold") || r.URL.Query().Get("versionId") != "chosen" {
					t.Errorf("unexpected object request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte("<LegalHold><Status>ON</Status></LegalHold>"))
			}))
			defer server.Close()
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "legalhold", "info", "--vid", "chosen", "b4"+key)
			if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(`"key":"`+tc.want+`"`)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
	if got := versionDisplayKey("/bucket/sub/", "/bucket/sub/file"); got != "file" {
		t.Fatalf("child: %q", got)
	}
}
