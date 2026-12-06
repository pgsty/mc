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

func TestRbLocalDirectoryAndAliasRoot(t *testing.T) {
	dir := t.TempDir()
	for _, target := range []string{"./bare", "bare", "./b4", filepath.Join(dir, "bare")} {
		name := filepath.Base(target)
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		command := cliCommand(t, "http://127.0.0.1:1", nil, "rb", target)
		command.Dir = dir
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("rb %s: %v: %s", target, err, output)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("rb %s left directory: %v", target, err)
		}
	}
	nonempty := filepath.Join(dir, "nonempty")
	if err := os.Mkdir(nonempty, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonempty, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := cliCommand(t, "http://127.0.0.1:1", nil, "rb", "./nonempty")
	command.Dir = dir
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("rb ./nonempty succeeded: %s", output)
	}
	if data, err := os.ReadFile(filepath.Join(nonempty, "keep")); err != nil || string(data) != "keep" {
		t.Fatalf("nonempty contents lost: %q, %v", data, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "preflight"), 0o700); err != nil {
		t.Fatal(err)
	}
	command = cliCommand(t, "http://127.0.0.1:1", nil, "--json", "rb", "--force", "./preflight", "b4")
	command.Dir = dir
	if output, err := command.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("site-wide")) {
		t.Fatalf("rb --force ./preflight b4: err=%v %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(dir, "preflight")); err != nil {
		t.Fatalf("preflight removed local directory before rejecting alias root: %v", err)
	}
	r := runCLI(t, "http://127.0.0.1:1", []string{"MC_HOST_bad=%zz"}, "--json", "rb", "--force", nonempty, "bad")
	if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("Invalid target")) {
		t.Fatalf("rb --force nonempty bad: exit=%d %s", r.exitCode, r.stdout)
	}
	if data, err := os.ReadFile(filepath.Join(nonempty, "keep")); err != nil || string(data) != "keep" {
		t.Fatalf("invalid later target removed earlier directory: %q, %v", data, err)
	}
	for _, root := range []string{"b4", "b4/"} {
		r := runCLI(t, "http://127.0.0.1:1", nil, "--json", "rb", "--force", root)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("site-wide")) {
			t.Fatalf("rb --force %s: exit=%d %s", root, r.exitCode, r.stdout)
		}
	}
	// Malformed empty-bucket and parent-climbing S3 paths must never expand into
	// site-wide bucket deletion even when --force and --dangerous are both passed.
	var listBucketsCalls atomic.Int32
	guardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listBucketsCalls.Add(1)
		t.Errorf("unexpected server call on malformed target: %s %s", r.Method, r.URL)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer guardServer.Close()
	for _, invalid := range []string{"b4/.", "b4/bucket/prefix", "b4///bucket", "b4/bucket/..", "b4/..", "b4///", "b4/https://archive.invalid"} {
		for _, flags := range [][]string{{"--force"}, {"--force", "--dangerous"}} {
			if err := os.MkdirAll(filepath.Join(dir, "preflight-keep"), 0o700); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--json", "rb"}, flags...)
			args = append(args, filepath.Join(dir, "preflight-keep"), invalid)
			r := runCLI(t, guardServer.URL, []string{"MC_REGION=us-east-1"}, args...)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("Invalid target")) || listBucketsCalls.Load() != 0 {
				t.Fatalf("rb %v %s: exit=%d calls=%d %s", flags, invalid, r.exitCode, listBucketsCalls.Load(), r.stdout)
			}
			if _, err := os.Stat(filepath.Join(dir, "preflight-keep")); err != nil {
				t.Fatalf("malformed later target removed earlier directory: %v", err)
			}
		}
	}
	for _, cmdArgs := range [][]string{
		{"--json", "ls", "--versions", "b4///prefix"},
		{"--json", "ls", "b4///prefix"},
		{"--json", "ls", "--incomplete", "b4///prefix"},
		{"--json", "rm", "--recursive", "--force", "--versions", "b4///prefix"},
		{"--json", "rm", "--recursive", "--force", "--dangerous", "--versions", "b4///prefix"},
	} {
		r := runCLI(t, guardServer.URL, []string{"MC_REGION=us-east-1"}, cmdArgs...)
		if r.exitCode != 1 || bytes.Contains(r.stderr, []byte("panic:")) || listBucketsCalls.Load() != 0 {
			t.Fatalf("%v: exit=%d calls=%d stdout=%s stderr=%s", cmdArgs, r.exitCode, listBucketsCalls.Load(), r.stdout, r.stderr)
		}
	}
}

func TestRbLocalRootPreflight(t *testing.T) {
	// Exercise path resolution and the guard without giving a remover a real root.
	for _, raw := range []string{".", "..", "../..", "child/../../..", filepath.Join(t.TempDir(), "child") + string(filepath.Separator) + "..", string(filepath.Separator), strings.Repeat("../", 64)} {
		client, err := fsNew(raw)
		if err != nil {
			t.Fatal(err)
		}
		if site, invalid := classifyRbTarget(raw, "", client.GetURL()); site || !invalid {
			t.Errorf("local target %q: site=%v invalid=%v", raw, site, invalid)
		}
	}
	named := filepath.Join("..", "archive")
	client, err := fsNew(named)
	if err != nil {
		t.Fatal(err)
	}
	if site, invalid := classifyRbTarget(named, "", client.GetURL()); site || invalid {
		t.Fatalf("named local directory %q: site=%v invalid=%v", named, site, invalid)
	}
}

func TestS3RemovalScope(t *testing.T) {
	for _, tc := range []struct {
		target        string
		root, invalid bool
	}{
		{"b4", true, false},
		{"b4/", true, false},
		{"b4/.", false, true},
		{"b4/tenant:archive", false, false},
		{"b4/bucket", false, false},
		{"b4/bucket//one/./two", false, false},
		{"b4/bucket/https://archive.invalid", false, false},
		{"b4//bucket", false, true},
		{"b4///", false, true},
		{"b4/bucket/..", false, true},
		{"b4/https://archive.invalid/bucket", false, true},
	} {
		_, suffix := url2Alias(tc.target)
		u := newClientURL(appendURLKey("https://example.invalid", filepath.ToSlash(suffix)))
		if u.Type != objectStorage {
			t.Fatalf("%q did not resolve to object storage", tc.target)
		}
		if root, invalid := classifyS3Removal(tc.target, "https://example.invalid", *u); root != tc.root || invalid != tc.invalid {
			t.Errorf("%q resolved to %q: root=%v invalid=%v", tc.target, u.Path, root, invalid)
		}
		if !tc.root && !tc.invalid && u.Path != "/"+filepath.ToSlash(suffix) {
			t.Errorf("%q: object path changed to %q", tc.target, u.Path)
		}
	}

	const bucketURL = "https://example.invalid/mybucket"
	const prefixURL = bucketURL + "/archive/"
	for _, tc := range []struct {
		base, target, wantPath string
		invalid                bool
	}{
		{bucketURL, "logs", "/mybucket/", false},
		{bucketURL, "logs/2026/report.txt", "/mybucket/2026/report.txt", false},
		{bucketURL, "logs/..", "", true},
		{bucketURL, "logs///report.txt", "", true},
		{bucketURL, "logs/https://archive.invalid", "", true},
		{prefixURL, "logs", "/mybucket/archive/", false},
		{prefixURL, "logs/2026//https://archive.invalid", "/mybucket/archive/2026//https://archive.invalid", false},
		{prefixURL, "logs/https://archive.invalid", "", true},
	} {
		_, suffix := url2Alias(tc.target)
		u := newClientURL(appendURLKey(tc.base, filepath.ToSlash(suffix)))
		if root, invalid := classifyS3Removal(tc.target, tc.base, *u); root || invalid != tc.invalid {
			t.Errorf("%s: %q resolved to %q: root=%v invalid=%v", tc.base, tc.target, u.Path, root, invalid)
		}
		if !tc.invalid && u.Path != tc.wantPath {
			t.Errorf("%s: %q resolved to %q, want %q", tc.base, tc.target, u.Path, tc.wantPath)
		}
	}

	for _, tc := range []struct {
		raw           string
		root, invalid bool
	}{
		{"https://example.invalid", true, false},
		{"https://example.invalid/", true, false},
		{"https://example.invalid/bucket", false, false},
		{"https://example.invalid/bucket/key", false, false},
		{"https://example.invalid///bucket", false, true},
		{"https://example.invalid/bucket/..", false, true},
	} {
		u := newClientURL(tc.raw)
		if root, invalid := classifyS3Removal(tc.raw, "", *u); root != tc.root || invalid != tc.invalid {
			t.Errorf("direct URL %q resolved to %q: root=%v invalid=%v", tc.raw, u.Path, root, invalid)
		}
	}
}

func TestRbRejectsPrefixDuringAllTargetPreflight(t *testing.T) {
	for _, suffix := range []string{"/reports", "/reports/"} {
		dir := t.TempDir()
		result := runCLI(t, "http://127.0.0.1:1", nil, "--json", "rb", "--force", dir, "b4/bucket"+suffix)
		if result.exitCode == 0 {
			t.Fatal("accepted a bucket prefix")
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("earlier directory changed: %v", err)
		}
	}
}
