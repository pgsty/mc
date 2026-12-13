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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func checkMirrorOverlapError(t *testing.T, r cliResult) {
	t.Helper()
	if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("must not overlap")) {
		t.Errorf("expected overlap error, got exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestMirrorRejectsSourceInsideTarget(t *testing.T) {
	dst := t.TempDir()
	src := filepath.Join(dst, "sub")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	old, newer := filepath.Join(src, "key"), filepath.Join(dst, "key")
	if err := os.WriteFile(old, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newer, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Copying sub/sub/z up one level would write sub/z into the source.
	if err := os.Mkdir(filepath.Join(src, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "z"), []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{nil, {"--dry-run"}, {"--remove", "--overwrite"}} {
		args := append([]string{"--json", "mirror"}, flags...)
		checkMirrorOverlapError(t, runCLI(t, "", nil, append(args, src+"/", dst+"/")...))
	}
	if _, err := os.Stat(filepath.Join(src, "z")); !os.IsNotExist(err) {
		t.Fatalf("mirror wrote back into the source: %v", err)
	}
	for name, want := range map[string]string{old: "old", newer: "new"} {
		if got, err := os.ReadFile(name); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestMirrorLocalRootOverlap(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "data")
	child := filepath.Join(src, "existing")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "key"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{src + "/existing/..", child, filepath.Join(src, "missing", "nested")} {
		checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", "--remove", src, target))
	}
	alt := filepath.Join(dir, "DATA")
	if _, err := os.Stat(alt); err == nil {
		checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", "--remove", src, filepath.Join(alt, "missing")))
	}
	if _, err := os.Stat(filepath.Join(src, "missing")); !os.IsNotExist(err) {
		t.Fatalf("created nested destination: %v", err)
	}
	sibling := src + "-copy"
	r := runCLI(t, "", nil, "--json", "mirror", "--remove", src, sibling)
	if got, err := os.ReadFile(filepath.Join(sibling, "key")); r.exitCode != 0 || err != nil || string(got) != "source" {
		t.Fatalf("sibling copy: %q, %v, exit=%d %s %s", got, err, r.exitCode, r.stdout, r.stderr)
	}
}

func TestMirrorRelativeRoots(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "archive")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(archive)

	// Exercise the helper directly as fsNew makes CLI roots absolute.
	for _, tc := range []struct {
		src, dst, prefix string
		within           bool
	}{
		{".", ".", "", true},
		{"..", "..", "", true},
		{"..", ".", "archive/", true},
		{root, ".", "archive/", true},
		{"..", archive, "archive/", true},
		{"..", "./sub", "archive/sub/", true},
		{".", "..", "", false},
		{archive, "..", "", false},
	} {
		prefix, within, err := mirrorDirPrefix(tc.src, tc.dst)
		if err != nil || within != tc.within || prefix != tc.prefix {
			t.Errorf("mirrorDirPrefix(%q, %q) = %q, %t, %v; want %q, %t", tc.src, tc.dst, prefix, within, err, tc.prefix, tc.within)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "key"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{".", "./"},
		{"..", "../archive/.."},
		{"--remove", "..", "sub"},
		{"--overwrite", root, "sub"},
		{"--remove", ".", ".."},
	} {
		checkMirrorOverlapError(t, runCLI(t, "", nil, append([]string{"--json", "mirror"}, args...)...))
	}
	if _, err := os.Stat("sub"); !os.IsNotExist(err) {
		t.Fatalf("destructive mirror created its target: %v", err)
	}

	for _, src := range []string{"..", root, ".."} {
		r := runCLI(t, "", nil, "--json", "mirror", src, ".")
		if r.exitCode != 0 {
			t.Fatalf("mirror %s .: exit=%d %s %s", src, r.exitCode, r.stdout, r.stderr)
		}
		if data, err := os.ReadFile("key"); err != nil || string(data) != "source" {
			t.Fatalf("nested copy = %q, %v", data, err)
		}
		if _, err := os.Stat("archive"); !os.IsNotExist(err) {
			t.Fatalf("nested target copied into itself: %v", err)
		}
	}
}

func TestMirrorSymlinkedRootOverlap(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Neither the link nor its lexical parents name the other root.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "nested"), link); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	sub := filepath.Join(link, "sub")
	checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", sub, root))
	checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", "--remove", sub, root))
	checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", "--overwrite", root, sub))
	checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", "--remove", root, filepath.Join(sub, "new", "deep")))
	if _, err := os.Stat(filepath.Join(sub, "new")); !os.IsNotExist(err) {
		t.Fatalf("created nested destination through symlink: %v", err)
	}
}

func TestMirrorAliasRootOverlap(t *testing.T) {
	server := mirrorObjectServer(t, []string{"sub/key", "key"})
	env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(server.URL, "http://")}
	for _, args := range [][]string{
		{"b4/bucket/sub/", "peer/bucket/"},
		{"--dry-run", "b4/bucket/sub/", "peer/bucket/"},
		{"--remove", "--overwrite", "b4/bucket/sub/", "peer/bucket/"},
		{"--remove", "b4/bucket", "peer/bucket/sub"},
		{"--remove", "b4", "peer/bucket"},
		{"--remove", "b4//", "peer/bucket"},
		{"--watch", "b4/bucket", "peer//"},
		{"--remove", "--exclude", "sub/*", "b4/bucket", "peer/bucket/sub"},
		{"--overwrite", "--dry-run", "--exclude", "sub/*", "b4/bucket", "peer/bucket/sub"},
		{"--watch", "b4/bucket/sub", "peer/bucket/sub/"},
		{"--active-active", "b4/bucket", "peer/"},
		{"--multi-master", "b4/", "peer"},
	} {
		checkMirrorOverlapError(t, runCLI(t, server.URL, env, append([]string{"--json", "mirror"}, args...)...))
	}
	r := runCLI(t, server.URL, env, "--json", "mirror", "--remove", "b4/bucket", "peer/bucket-2")
	if r.exitCode != 0 {
		t.Fatalf("disjoint buckets: exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestMirrorS3RootBoundaries(t *testing.T) {
	for _, tc := range []struct {
		src, dst string
		overlap  bool
	}{
		{"https://STORE:443/bucket/a", "https://store/bucket/a/b", true},
		{"http://store/bucket/a", "http://store:80/bucket/a/", true},
		{"https://store//", "https://store/bucket/a", true},
		{"https://store/bucket", "http://store/bucket", false},
		{"https://store/bucket", "https://store:9000/bucket", false},
		{"https://store/bucket", "https://other/bucket", false},
		{"https://store/bucket", "https://store/bucket-2", false},
		{"https://store/bucket/a", "https://store/bucket/ab", false},
		{"https://store/bucket/a", "https://store/bucket/A", false},
		{"https://store/bucket/a//", "https://store/bucket/a/b", false},
		{"https://store/bucket/a/../b", "https://store/bucket/b", false},
		{"https://store/bucket/a/./b", "https://store/bucket/a/b", false},
		{"https://store/bucket/a%2Fb", "https://store/bucket/a/b", false},
		{"https://store/bucket/a//", "https://store/bucket/a//b", true},
	} {
		_, got, err := mirrorRootOverlap(*newClientURL(tc.src), *newClientURL(tc.dst))
		if err != nil || got != tc.overlap {
			t.Errorf("overlap(%q, %q) = %v, %v; want %v", tc.src, tc.dst, got, err, tc.overlap)
		}
	}
}

func TestMirrorRejectsSameRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := mirrorObjectServer(t, []string{"key"})
	env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(server.URL, "http://")}
	for _, pair := range [][2]string{{dir, dir + "/"}, {"b4/bucket", "peer/bucket/"}} {
		for _, flags := range [][]string{nil, {"--attr", "Cache-Control=private"}, {"--dry-run", "--attr", "Cache-Control=private"}} {
			args := append([]string{"--json", "mirror"}, flags...)
			checkMirrorOverlapError(t, runCLI(t, server.URL, env, append(args, pair[:]...)...))
		}
	}
}

func TestMirrorNestedLocalTarget(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		flags        []string
	}{
		{"ordinary", "archive", nil},
		{"explicit exclusion", "archive", []string{"--exclude", "archive/*"}},
		{"deep", "saved/archive", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			dst := filepath.Join(src, tc.target)
			sibling := tc.target + "-other"
			if err := os.MkdirAll(filepath.Join(src, sibling), 0o700); err != nil {
				t.Fatal(err)
			}
			files := []string{"file", filepath.Join(sibling, "keep")}
			for _, key := range files {
				if err := os.WriteFile(filepath.Join(src, key), []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"--json", "mirror"}, tc.flags...)
			for range 3 {
				r := runCLI(t, "", nil, append(args, src, dst)...)
				if r.exitCode != 0 {
					t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
				}
				for _, key := range files {
					if data, err := os.ReadFile(filepath.Join(dst, key)); err != nil || string(data) != "data" {
						t.Fatalf("%s: copied %q, %v", key, data, err)
					}
				}
				if _, err := os.Stat(filepath.Join(dst, tc.target)); !os.IsNotExist(err) {
					t.Fatalf("nested target copied into itself: %v", err)
				}
			}
		})
	}
}

func TestMirrorNestedTargetAliases(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(src, "saved", "Archive")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "existing"), []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "file"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(alias string) {
		t.Helper()
		r := runCLI(t, "", nil, "--json", "mirror", "--dry-run", src, alias)
		lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
		var msg mirrorMessage
		if r.exitCode != 0 || len(lines) != 2 || json.Unmarshal(lines[0], &msg) != nil || msg.Action != "copy" || msg.Size != 3 {
			t.Errorf("expected only the new file: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
		}
	}
	t.Run("case", func(t *testing.T) {
		alias := filepath.Join(src, "SAVED", "archive")
		if _, err := os.Stat(alias); os.IsNotExist(err) {
			t.Skip("requires a case-insensitive volume")
		}
		check(alias)
	})
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dst, link); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		check(link)
		checkMirrorOverlapError(t, runCLI(t, "", nil, "--json", "mirror", dst, link))
	})
}

func TestMirrorNestedS3Target(t *testing.T) {
	// A literal '?' in the target prefix must not become an exclusion glob.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
		case r.Method == http.MethodHead && (r.URL.Path == "/bucket/a//b?/a//bx/sibling" || r.URL.Path == "/bucket/a//b?/a/b?/other"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			switch r.URL.Query().Get("prefix") {
			case "":
				_, _ = io.WriteString(w, `<ListBucketResult>
					<Contents><Key>a//b?/</Key><Size>0</Size></Contents>
					<Contents><Key>a//b?/saved</Key><Size>1</Size></Contents>
					<Contents><Key>a//bx/sibling</Key><Size>2</Size></Contents>
					<Contents><Key>a/b?/other</Key><Size>3</Size></Contents>
				</ListBucketResult>`)
			case "a//b?/":
				_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>a//b?/saved</Key><Size>1</Size></Contents></ListBucketResult>")
			default:
				t.Errorf("unexpected prefix: %s", r.URL)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(server.URL, "http://")}
	r := runCLI(t, server.URL, env, "--json", "mirror", "--dry-run", "b4/bucket/", "peer/bucket/a//b?/")
	lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
	var stat accountStat
	if r.exitCode != 0 || len(lines) != 3 || json.Unmarshal(lines[2], &stat) != nil || stat.Total != 5 ||
		!bytes.Contains(r.stdout, []byte("a//b?/a//bx/sibling")) || !bytes.Contains(r.stdout, []byte("a//b?/a/b?/other")) {
		t.Fatalf("unexpected nested preview: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestMirrorNestedBucketAtAliasRoot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/archive/archive-2/doc":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, `<ListAllMyBucketsResult><Buckets>
				<Bucket><Name>archive</Name></Bucket><Bucket><Name>archive-2</Name></Bucket>
			</Buckets></ListAllMyBucketsResult>`)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>doc</Key><Size>3</Size></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, src := range []string{"b4/", "b4//"} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--dry-run", src, "b4/archive/")
		lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
		var msg mirrorMessage
		if r.exitCode != 0 || len(lines) != 2 || json.Unmarshal(lines[0], &msg) != nil || msg.Target != "b4/archive/archive-2/doc" {
			t.Errorf("unexpected %s preview: exit=%d stdout=%s stderr=%s", src, r.exitCode, r.stdout, r.stderr)
		}
	}
}

// An empty bucket with a nonempty key is invalid, even when the key
// consists solely of slashes. Never interpret it as the whole endpoint.
func TestMirrorInvalidAliasRoot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	for _, args := range [][]string{
		{"b4///", "b4/archive/"},
		{"b4/", "b4///"},
		{"--remove", "b4///", "b4/"},
		{"--watch", "b4/", "b4///"},
		{"b4//archive", "b4/"},
	} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "mirror"}, args...)...)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("Bucket name cannot be empty")) {
			t.Errorf("%v: exit=%d stdout=%s stderr=%s", args, r.exitCode, r.stdout, r.stderr)
		}
	}
}

func TestMirrorAcrossAliasRoots(t *testing.T) {
	endpoint := func(contents string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodHead && contents == "" && r.URL.Path == "/bucket/a//doc":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/":
				_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>bucket</Name></Bucket></Buckets></ListAllMyBucketsResult>")
			case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && r.URL.Query().Has("list-type"):
				_, _ = io.WriteString(w, "<ListBucketResult>"+contents+"</ListBucketResult>")
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	src := endpoint("<Contents><Key>a//doc</Key><Size>3</Size></Contents>")
	dst := endpoint("")
	env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(dst.URL, "http://")}
	for _, pair := range [][2]string{{"b4", "peer/"}, {"b4/", "peer//"}, {"b4//", "peer"}, {"b4//", "peer//"}} {
		r := runCLI(t, src.URL, env, "--json", "mirror", "--dry-run", pair[0], pair[1])
		lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
		var msg mirrorMessage
		if r.exitCode != 0 || len(lines) != 2 || json.Unmarshal(lines[0], &msg) != nil ||
			msg.Source != "b4/bucket/a//doc" || msg.Target != "peer/bucket/a//doc" {
			t.Errorf("unexpected %v plan: exit=%d stdout=%s stderr=%s", pair, r.exitCode, r.stdout, r.stderr)
		}
	}
}

func TestMirrorBucketRequiresTargetBucket(t *testing.T) {
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/bucket/":
		case r.Method == http.MethodGet && r.URL.Path == "/bucket/" && r.URL.Query().Get("prefix") == "prefix/":
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>prefix/doc</Key><Size>3</Size></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected source request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer src.Close()
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected target request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer dst.Close()
	env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://other:password@" + strings.TrimPrefix(dst.URL, "http://")}
	for _, args := range [][]string{
		{"b4/bucket/", "peer"},
		{"--dry-run", "b4/bucket", "peer//"},
		{"--remove", "b4/bucket/", "peer/"},
		{"--remove", "--dry-run", "b4/bucket/prefix/", "peer/"},
		{"--watch", "b4/bucket/prefix/", "peer//"},
		{"--active-active", "b4/bucket/", "peer"},
		{"--multi-master", "b4/bucket", "peer/"},
	} {
		r := runCLI(t, src.URL, env, append([]string{"--json", "mirror"}, args...)...)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("target bucket")) {
			t.Errorf("%v: exit=%d stdout=%s stderr=%s", args, r.exitCode, r.stdout, r.stderr)
		}
	}
}
