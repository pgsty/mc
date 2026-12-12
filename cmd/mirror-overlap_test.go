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

	r := runCLI(t, "", nil, "--json", "mirror", "--remove", "--overwrite", src+"/", dst+"/")
	checkMirrorOverlapError(t, r)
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
		{"--remove", "--overwrite", "b4/bucket/sub/", "peer/bucket/"},
		{"--remove", "b4/bucket", "peer/bucket/sub"},
		{"--remove", "b4", "peer/bucket"},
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
		got, err := mirrorRootsOverlap(*newClientURL(tc.src), *newClientURL(tc.dst))
		if err != nil || got != tc.overlap {
			t.Errorf("overlap(%q, %q) = %v, %v; want %v", tc.src, tc.dst, got, err, tc.overlap)
		}
	}
}
