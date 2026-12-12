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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIncompleteLocalTraversal(t *testing.T) {
	root := t.TempDir()
	denied := filepath.Join(root, "denied")
	healthy := filepath.Join(root, "readable")
	for _, dir := range []string{denied, healthy} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("value"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	requireUnreadableMirrorDir(t, denied, filepath.Join(denied, "file"), 0)
	for _, args := range [][]string{
		{"du"},
		{"du", "--depth=2"},
		{"du", "-r"},
		{"find"},
		{"find", "--maxdepth=2"},
		{"stat", "-r"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := append([]string{"--json"}, args...)
			r := runCLI(t, "", nil, append(cmd, root+string(filepath.Separator))...)
			if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("denied")) || !bytes.Contains(r.stdout, []byte(`"status":"error"`)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			if args[0] != "du" {
				if !bytes.Contains(r.stdout, []byte("readable/file")) {
					t.Errorf("lost readable sibling: %s", r.stdout)
				}
				return
			}
			rows, err := parseDUJSONOutput(string(r.stdout))
			if err != nil {
				t.Fatal(err)
			}
			want := []duMessage{{Status: "error"}}
			if len(args) > 1 {
				want = append(want, duMessage{Prefix: strings.Trim(denied, "/"), Status: "partial"},
					duMessage{Prefix: strings.Trim(healthy, "/"), Status: "success", Size: 5, Objects: 1})
			}
			want = append(want, duMessage{Prefix: strings.Trim(root, "/"), Size: 5, Objects: 1, Status: "partial"})
			if !slices.Equal(rows, want) {
				t.Errorf("got %+v want %+v", rows, want)
			}
		})
	}
	txt := runCLI(t, "", nil, "du", root)
	if txt.exitCode != 1 || !bytes.Contains(txt.stdout, []byte("partial")) {
		t.Fatalf("incomplete text summary: exit=%d stdout=%s stderr=%s", txt.exitCode, txt.stdout, txt.stderr)
	}
}

func TestDuIncompleteS3Subtree(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodHead {
			return
		}
		switch r.URL.Query().Get("prefix") {
		case "":
			_, _ = io.WriteString(w, "<ListBucketResult><CommonPrefixes><Prefix>denied/</Prefix></CommonPrefixes><CommonPrefixes><Prefix>later/</Prefix></CommonPrefixes></ListBucketResult>")
		case "denied/":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>listing denied</Message></Error>")
		case "later/":
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>later/ok</Key><Size>5</Size></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "du", "--depth=2", "b4/files/")
	got, err := parseDUJSONOutput(string(r.stdout))
	want := []duMessage{
		{Status: "error"},
		{Prefix: "files/denied", Status: "partial"},
		{Prefix: "files/later", Status: "success", Size: 5, Objects: 1},
		{Prefix: "files", Status: "partial", Size: 5, Objects: 1},
	}
	if r.exitCode != 1 || err != nil || !slices.Equal(got, want) {
		t.Fatalf("exit=%d err=%v got %+v want %+v, stdout=%s stderr=%s", r.exitCode, err, got, want, r.stdout, r.stderr)
	}
}
