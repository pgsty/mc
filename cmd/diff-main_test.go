// Copyright (c) 2026 PGSTY
//
// This file is part of PGSTY SILO mcli
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDiffUnreadableDirectoryCLI(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("requires an unprivileged POSIX user")
	}
	root, other := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "denied")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "file")
	if err := os.WriteFile(child, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	requireUnreadableMirrorDir(t, dir, child, 0)

	for _, tc := range []struct{ name, source, target string }{
		{"source", root, other},
		{"target", other, root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCLI(t, "", nil, "--json", "diff", tc.source, tc.target)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("Unable to calculate objects difference.")) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestDiffS3ErrorsCLI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		if r.Method != http.MethodGet || !r.URL.Query().Has("list-type") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/denied/":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>listing denied</Message></Error>")
		case "/invalid/":
			// Invalid UTF-8 keys produce errors without ending the comparison.
			io.WriteString(w, `<ListBucketResult><EncodingType>url</EncodingType>
				<Contents><Key>a%FF</Key></Contents>
				<Contents><Key>b%FF</Key></Contents>
				<Contents><Key>later</Key></Contents>
			</ListBucketResult>`)
		default:
			io.WriteString(w, "<ListBucketResult><Contents><Key>z</Key></Contents></ListBucketResult>")
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name, source, target string
		wantErrors           int
		wantOutput           string
	}{
		{"source", "b4/denied", "b4/normal", 1, "listing denied"},
		{"target", "b4/normal", "b4/denied", 1, "listing denied"},
		{"continue after error", "b4/invalid", "b4/normal", 2, "/invalid/later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "diff", tc.source, tc.target)
			errors := bytes.Count(r.stdout, []byte("Unable to calculate objects difference."))
			if r.exitCode != 1 || errors != tc.wantErrors || !bytes.Contains(r.stdout, []byte(tc.wantOutput)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestDiffOrdinaryDifferenceCLI(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "only-in-source"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, "", nil, "--json", "diff", source, target)
	if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(`"status":"success"`)) || !bytes.Contains(r.stdout, []byte("only-in-source")) {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}
