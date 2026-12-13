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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func checkDuDisplay(t *testing.T, endpoint, target, prefix string) {
	t.Helper()
	r := runCLI(t, endpoint, []string{"MC_REGION=us-east-1"}, "--json", "du", target)
	if r.exitCode != 0 {
		t.Fatalf("du %q exited %d: %s%s", target, r.exitCode, r.stdout, r.stderr)
	}
	var got duMessage
	if err := json.Unmarshal(r.stdout, &got); err != nil {
		t.Fatalf("invalid du summary %q: %v", r.stdout, err)
	}
	want := duMessage{Prefix: prefix, Size: 2, Objects: 1, Status: "success"}
	if got != want {
		t.Fatalf("du %q: got %#v, want %#v", target, got, want)
	}
}

func TestDuDisplayLocal(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, name := range []string{
		"88%", "literal%20dir", "%2F", "fragment#tail", "query?tail",
		filepath.FromSlash("./parent/child"), filepath.Join(root, "absolute%20dir"),
	} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(name, "?") {
				t.Skip("Windows filenames cannot contain ?")
			}
			if err := os.MkdirAll(name, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(name, "file"), []byte("ab"), 0o600); err != nil {
				t.Fatal(err)
			}
			checkDuDisplay(t, "", name+"/", strings.Trim(name, "/"))
		})
	}
}

func TestDuDisplayS3(t *testing.T) {
	const prefix = "dir//literal%20dir%2F#tail?query"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("prefix") != prefix+"/" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `<ListBucketResult><Contents><Key>%s/file</Key><Size>2</Size></Contents></ListBucketResult>`, prefix)
	}))
	defer server.Close()

	checkDuDisplay(t, server.URL, "b4/bucket/"+prefix+"/", "bucket/"+prefix)
}

func TestDuDisplayVolumeRoot(t *testing.T) {
	roots := []string{"/"}
	suffixes := []string{"", "/", "//"}
	if runtime.GOOS == "windows" {
		roots = append(roots, `\`, `C:\`, "C:/", `\\server\share\`, "//server/share/", `\\?\C:\`, `\\?\UNC\server\share\`)
		suffixes = append(suffixes, `\`, `\/\`)
	}
	for _, root := range roots {
		for _, suffix := range suffixes {
			name := root + suffix
			if got := duLocalPrefix(name); got != root {
				t.Errorf("du prefix %q displayed as %q, want %q", name, got, root)
			}
		}
	}
	for name, want := range map[string]string{"": "", "relative///": "relative", "/dir//child/": "dir//child", "./": "."} {
		if got := duLocalPrefix(name); got != want {
			t.Errorf("du prefix %q displayed as %q, want %q", name, got, want)
		}
	}
}
