// Copyright (c) 2015-2022 MinIO, Inc.
//
// This file is part of MinIO Object Storage stack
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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFindInvalidRegexCLI(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "match.txt")
	if err := os.WriteFile(file, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target, regex string
		wantExit            int
		want                string
	}{
		{"invalid", dir, "[", 1, "Invalid regular expression"},
		{"missing target checked first", filepath.Join(dir, "missing"), "[", 1, "Unable to stat"},
		{"valid", dir, `.*match\.txt$`, 0, "match.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runCLI(t, "http://localhost", nil, "--json", "find", tc.target, "--regex", tc.regex)
			if result.exitCode != tc.wantExit || !bytes.Contains(result.stdout, []byte(tc.want)) || bytes.Contains(result.stderr, []byte("panic")) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
		})
	}
}

// Tests match find function with all supported inputs on
// file pattern, size and time.
func TestMatchFind(t *testing.T) {
	// List of various contexts used in each tests,
	// tests are run in the same order as this list.
	listFindContexts := []*findContext{
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			ignorePattern: "*.go",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			namePattern: "console",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			pathPattern: "*console*",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			regexPattern: regexp.MustCompile(`^(\d+\.){3}\d+$`),
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			olderThan: "1d",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			newerThan: "32000d",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			largerSize: new(uint64(1024 * 1024)),
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			smallerSize: new(uint64(1024)),
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
			ignorePattern: "*.txt",
		},
		{
			clnt: &S3Client{
				targetURL: &ClientURL{},
			},
		},
	}

	testCases := []struct {
		content       contentMessage
		expectedMatch bool
	}{
		// Matches ignore pattern, so match will be false - Test 1.
		{
			content: contentMessage{
				Key: "pkg/console/console.go",
			},
			expectedMatch: false,
		},
		// Matches name pattern - Test 2.
		{
			content: contentMessage{
				Key: "pkg/console/console.go",
			},
			expectedMatch: true,
		},
		// Matches path pattern - Test 3.
		{
			content: contentMessage{
				Key: "pkg/console/console.go",
			},
			expectedMatch: true,
		},
		// Matches regex pattern - Test 4.
		{
			content: contentMessage{
				Key: "192.168.1.1",
			},
			expectedMatch: true,
		},
		// Matches older than time - Test 5.
		{
			content: contentMessage{
				Time: time.Unix(11999, 0).UTC(),
			},
			expectedMatch: true,
		},
		// Matches newer than time - Test 6.
		{
			content: contentMessage{
				Time: time.Unix(12001, 0).UTC(),
			},
			expectedMatch: true,
		},
		// Matches size larger - Test 7.
		{
			content: contentMessage{
				Size: 1024 * 1024 * 2,
			},
			expectedMatch: true,
		},
		// Matches size smaller - Test 8.
		{
			content: contentMessage{
				Size: 1023,
			},
			expectedMatch: true,
		},
		// Does not match ignore pattern, so match will be true - Test 9.
		{
			content: contentMessage{
				Key: "pkg/console/console.go",
			},
			expectedMatch: true,
		},
		// No matching inputs were provided, so nothing to match return value is true - Test 10.
		{
			content:       contentMessage{},
			expectedMatch: true,
		},
	}

	// Runs all the test cases and validate the expected conditions.
	for i, testCase := range testCases {
		gotMatch := matchFind(listFindContexts[i], testCase.content, false)
		if testCase.expectedMatch != gotMatch {
			t.Errorf("Test: %d, expected match %t, got %t", i+1, testCase.expectedMatch, gotMatch)
		}
	}
}

// Tests suffix strings trimmed off correctly at maxdepth.
func TestSuffixTrimmingAtMaxDepth(t *testing.T) {
	testCases := []struct {
		startPrefix     string
		path            string
		separator       string
		maxDepth        uint
		expectedNewPath string
	}{
		// Tests at max depth 0.
		{
			startPrefix:     "./",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        0,
			expectedNewPath: ".git/refs/remotes",
		},
		// Tests at max depth 1.
		{
			startPrefix:     "./",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        1,
			expectedNewPath: "./.git/",
		},
		// Tests at max depth 2.
		{
			startPrefix:     "./",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        2,
			expectedNewPath: "./.git/refs/",
		},
		// Tests at max depth 3.
		{
			startPrefix:     "./",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        3,
			expectedNewPath: "./.git/refs/remotes",
		},
		// Tests with startPrefix empty.
		{
			startPrefix:     "",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        2,
			expectedNewPath: ".git/refs/",
		},
		// Tests with separator empty.
		{
			startPrefix:     "",
			path:            ".git/refs/remotes",
			separator:       "",
			maxDepth:        2,
			expectedNewPath: ".g",
		},
		// Tests with nested startPrefix paths - 1.
		{
			startPrefix:     ".git/refs/",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        1,
			expectedNewPath: ".git/refs/remotes",
		},
		// Tests with nested startPrefix paths - 2.
		{
			startPrefix:     ".git/refs",
			path:            ".git/refs/remotes",
			separator:       "/",
			maxDepth:        1,
			expectedNewPath: ".git/refs/",
		},
	}

	// Run all the test cases and validate for returned new path.
	for i, testCase := range testCases {
		gotNewPath := trimSuffixAtMaxDepth(testCase.startPrefix, testCase.path, testCase.separator, testCase.maxDepth)
		if testCase.expectedNewPath != gotNewPath {
			t.Errorf("Test: %d, expected path %s, got %s", i+1, testCase.expectedNewPath, gotNewPath)
		}
	}
}

// Tests matching functions for name, path and regex.
func TestFindMatch(t *testing.T) {
	// testFind is the structure used to contain params pertinent to find related tests
	type testFind struct {
		pattern, filePath, flagName string
		match                       bool
	}

	basicTests := []testFind{
		// Name match tests - success cases.
		{"*.jpg", "carter.jpg", "name", true},
		{"console", "pkg/console/console.go", "name", true},
		{"console.go", "pkg/console/console.go", "name", true},
		{"*XA==", "I/enjoy/morning/walks/XA==", "name ", true},
		{"*parser", "/This/might/mess up./the/parser", "name", true},
		{"*LTIxNDc0ODM2NDgvLTE=", "What/A/Naughty/String/LTIxNDc0ODM2NDgvLTE=", "name", true},
		{"*", "/bla/bla/bla/ ", "name", true},

		// Name match tests - failure cases.
		{"*.jpg", "carter.jpeg", "name", false},
		{"*/test/*", "/test/bob/likes/cake", "name", false},
		{"*test/*", "bob/test/likes/cake", "name", false},
		{"*test/*", "bob/likes/test/cake", "name", false},
		{"*/test/*", "bob/likes/cake/test", "name", false},
		{"*.jpg", ".jpg/elves/are/evil", "name", false},
		{
			"wq3YgNiB2ILYg9iE2IXYnNud3I/hoI7igIvigIzigI3igI7igI/igKrigKvigKzigK3igK7igaDi",
			"An/Even/Bigger/String/wq3YgNiB2ILYg9iE2IXYnNud3I/hoI7igIvigIzigI3igI7igI/igKrigKvigKzigK3igK7igaDi", "name", false,
		},
		{"𝕿𝖍𝖊", "well/this/isAN/odd/font/THE", "name", false},
		{"𝕿𝖍𝖊", "well/this/isAN/odd/font/The", "name", false},
		{"𝕿𝖍𝖊", "well/this/isAN/odd/font/𝓣𝓱𝓮", "name", false},
		{"𝕿𝖍𝖊", "what/a/strange/turn/of/events/𝓣he", "name", false},
		{"𝕿𝖍𝖊", "well/this/isAN/odd/font/𝕿𝖍𝖊", "name", true},

		// Path match tests - success cases.
		{"*/test/*", "bob/test/likes/cake", "path", true},
		{"*/test/*", "/test/bob/likes/cake", "path", true},

		// Path match tests - failure cases.
		{"*.jpg", ".jpg/elves/are/evil", "path", false},
		{"*/test/*", "test1/test2/test3/test", "path", false},
		{"*/ test /*", "test/test1/test2/test3/test", "path", false},
		{"*/test/*", " test /I/have/Really/Long/hair", "path", false},
		{"*XA==", "XA==/Height/is/a/social/construct", "path", false},
		{"*W", "/Word//this/is a/trickyTest", "path", false},
		{"LTIxNDc0ODM2NDgvLTE=", "LTIxNDc0ODM2NDgvLTE=/I/Am/One/Baaaaad/String", "path", false},
		{"/", "funky/path/name", "path", false},
	}

	for _, test := range basicTests {
		switch test.flagName {
		case "name":
			testMatch := nameMatch(test.pattern, test.filePath)
			if testMatch != test.match {
				t.Fatalf("Unexpected result %t, with pattern %s, flag %s  and filepath %s \n",
					!test.match, test.pattern, test.flagName, test.filePath)
			}
		case "path":
			testMatch := pathMatch(test.pattern, test.filePath)
			if testMatch != test.match {
				t.Fatalf("Unexpected result %t, with pattern %s, flag %s and filepath %s \n",
					!test.match, test.pattern, test.flagName, test.filePath)
			}
		}
	}
}

// Tests string substitution function.
func TestStringReplace(t *testing.T) {
	testCases := []struct {
		str         string
		expectedStr string
		content     contentMessage
	}{
		// Tests string replace {} without quotes.
		{
			str:         "{}",
			expectedStr: "path/1",
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {} with quotes.
		{
			str:         `{""}`,
			expectedStr: `"path/1"`,
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {base}
		{
			str:         "{base}",
			expectedStr: "1",
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {"base"} with quotes.
		{
			str:         `{"base"}`,
			expectedStr: `"1"`,
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {dir}
		{
			str:         `{dir}`,
			expectedStr: `path`,
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {"dir"} with quotes.
		{
			str:         `{"dir"}`,
			expectedStr: `"path"`,
			content:     contentMessage{Key: "path/1"},
		},
		// Tests string replace {"size"} with quotes.
		{
			str:         `{"size"}`,
			expectedStr: `"0 B"`,
			content:     contentMessage{Size: 0},
		},
		// Tests string replace {"time"} with quotes.
		{
			str:         `{"time"}`,
			expectedStr: `"2038-01-19 03:14:07 UTC"`,
			content: contentMessage{
				Time: time.Unix(2147483647, 0).UTC(),
			},
		},
		// Tests string replace {size}
		{
			str:         `{size}`,
			expectedStr: `1.0 MiB`,
			content:     contentMessage{Size: 1024 * 1024},
		},
		// Tests string replace {time}
		{
			str:         `{time}`,
			expectedStr: `2038-01-19 03:14:07 UTC`,
			content: contentMessage{
				Time: time.Unix(2147483647, 0).UTC(),
			},
		},
	}
	for i, testCase := range testCases {
		gotStr := stringsReplace(context.Background(), testCase.str, testCase.content)
		if gotStr != testCase.expectedStr {
			t.Errorf("Test %d: Expected %s, got %s", i+1, testCase.expectedStr, gotStr)
		}
	}
}

// Tests exit status, getExitStatus() function
func TestGetExitStatus(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping on non-linux")
		return
	}
	testCases := []struct {
		name               string
		command            []string
		expectedExitStatus int
	}{
		// Explicit shell exit codes do not depend on GNU or BusyBox utilities.
		{
			name:               "success",
			command:            []string{"/bin/sh", "-c", "exit 0"},
			expectedExitStatus: 0,
		},
		{
			name:               "exit two",
			command:            []string{"/bin/sh", "-c", "exit 2"},
			expectedExitStatus: 2,
		},
		{
			name:               "exit one",
			command:            []string{"/bin/sh", "-c", "exit 1"},
			expectedExitStatus: 1,
		},
		// A process that cannot start has no exit status; the fallback is 1.
		{
			name:               "command not found",
			command:            []string{filepath.Join(t.TempDir(), "missing-command")},
			expectedExitStatus: 1,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cmd := exec.Command(testCase.command[0], testCase.command[1:]...)
			if exitStatus := getExitStatus(cmd.Run()); exitStatus != testCase.expectedExitStatus {
				t.Errorf("Expected exit status %d for %q, got %d", testCase.expectedExitStatus, testCase.command, exitStatus)
			}
		})
	}
}

func TestFindRelativePatterns(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join("files", "nested")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs("files")
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(abs, "nested", "name")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/files/" {
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/files/" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>nested/name</Key><Size>3</Size></Contents></ListBucketResult>")
	}))
	defer server.Close()
	localDirs := []string{abs, filepath.Join(abs, "nested")}
	for _, tc := range []struct {
		target, key, relative, sep string
		dirs                       []string
	}{
		{"b4/files", "b4/files/nested/name", "nested/name", "/", nil},
		{"files", local, filepath.Join("nested", "name"), string(filepath.Separator), localDirs},
		{abs, local, filepath.Join("nested", "name"), string(filepath.Separator), localDirs},
	} {
		for _, target := range []string{tc.target, tc.target + tc.sep} {
			for _, filter := range []struct {
				flag, pattern string
				want          []string
			}{
				{"--path", tc.relative, []string{tc.key}},
				{"--regex", "^" + regexp.QuoteMeta(tc.relative) + "$", []string{tc.key}},
				{"--ignore", "nested" + tc.sep + "*", tc.dirs},
				{"--path", "*" + tc.sep + "*", []string{tc.key}},
				{"--regex", regexp.QuoteMeta(tc.sep), []string{tc.key}},
				{"--name", "files", nil},
				{"--name", filepath.Base(filepath.Dir(abs)), nil},
				{"--ignore", "*" + tc.sep + "*", tc.dirs},
			} {
				r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "find", target, filter.flag, filter.pattern)
				rows, err := parseFindJSONOutput(string(r.stdout))
				var keys []string
				for _, row := range rows {
					keys = append(keys, row.Key)
				}
				if r.exitCode != 0 || err != nil || !slices.Equal(keys, filter.want) {
					t.Errorf("find %q %s %q: exit=%d err=%v got %q want %q, stderr=%s", target, filter.flag, filter.pattern, r.exitCode, err, keys, filter.want, r.stderr)
				}
			}
		}
	}
}

func TestFindMaxDepth(t *testing.T) {
	const (
		name     = "<Contents><Key>name</Key><Size>3</Size></Contents><Contents><Key>name/child</Key><Size>7</Size></Contents>"
		nested   = "<Contents><Key>nested/a</Key><Size>4</Size></Contents><Contents><Key>nested/b</Key><Size>6</Size></Contents>"
		marker   = "<Contents><Key>other/</Key><Size>0</Size></Contents><Contents><Key>other/dir/key</Key><Size>7</Size></Contents>"
		versions = "<Version><Key>name</Key><VersionId>v2</VersionId><Size>3</Size></Version><Version><Key>name</Key><VersionId>v1</VersionId><Size>2</Size></Version><Version><Key>nested/a</Key><VersionId>hidden</VersionId><Size>4</Size></Version>"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/files/":
		case r.Method == http.MethodGet && r.URL.Path == "/files/" && r.URL.Query().Has("versions"):
			_, _ = io.WriteString(w, "<ListVersionsResult>"+versions+"</ListVersionsResult>")
		case r.Method == http.MethodGet && r.URL.Path == "/files/":
			_, _ = io.WriteString(w, "<ListBucketResult>"+name+nested+marker+"</ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, root := range []string{"b4/files", "b4/files/"} {
		for _, tc := range []struct {
			flags []string
			want  []string
		}{
			{[]string{"--maxdepth=1"}, []string{"name", "name/", "nested/", "other/"}},
			{[]string{"--maxdepth=2"}, []string{"name", "name/child", "nested/a", "nested/b", "other/", "other/dir/"}},
			{[]string{"--maxdepth=1", "--versions"}, []string{"name:v2", "name:v1", "nested/"}},
			{[]string{"--maxdepth=1", "--regex=^nested/$"}, []string{"nested/"}},
			// Only the projected prefixes lack attributes. The listed name
			// has a zero timestamp and the explicit marker is zero bytes.
			{[]string{"--maxdepth=1", "--older-than=7d"}, []string{"name"}},
			{[]string{"--maxdepth=1", "--newer-than=1d"}, []string{"other/"}},
			{[]string{"--maxdepth=1", "--smaller=1"}, []string{"other/"}},
			{[]string{"--maxdepth=1", "--larger=1"}, []string{"name"}},
			{[]string{"--maxdepth=1", "--larger=0"}, []string{"name"}},
			{[]string{"--maxdepth=1", "--smaller=0"}, nil},
			{[]string{"--maxdepth=1", "--metadata=missing="}, []string{"name", "other/"}},
			{[]string{"--maxdepth=1", "--tags=missing="}, []string{"name", "other/"}},
			{[]string{"--maxdepth=1", "--versions", "--smaller=10"}, []string{"name:v2", "name:v1"}},
			{[]string{"--maxdepth=0"}, []string{"name", "name/child", "nested/a", "nested/b", "other/", "other/dir/key"}},
		} {
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "find", root}, tc.flags...)...)
			rows, err := parseFindJSONOutput(string(r.stdout))
			if r.exitCode != 0 || err != nil {
				t.Fatalf("exit=%d err=%v %s %s", r.exitCode, err, r.stdout, r.stderr)
			}
			var keys []string
			for _, row := range rows {
				key := strings.TrimPrefix(row.Key, "b4/files/")
				if key == "name/" || key == "nested/" || key == "other/dir/" {
					if row.Filetype != "folder" || row.Size != 0 || row.VersionID != "" || !row.Time.IsZero() {
						t.Errorf("prefix has child metadata: %s", row.JSON())
					}
				}
				if row.VersionID != "" {
					key += ":" + row.VersionID
				}
				keys = append(keys, key)
			}
			if !slices.Equal(keys, tc.want) {
				t.Errorf("find %s %v got %q want %q", root, tc.flags, keys, tc.want)
			}
		}
	}
}

func TestFindMaxDepthLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join("files", "nested")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join("files", "top")} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	abs, err := filepath.Abs("files")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{abs, filepath.Join(abs, "nested"), filepath.Join(abs, "top")}
	for _, target := range []string{"files", "files" + string(filepath.Separator), abs, abs + string(filepath.Separator)} {
		r := runCLI(t, "", nil, "--json", "find", target, "--maxdepth=1")
		rows, err := parseFindJSONOutput(string(r.stdout))
		var keys []string
		for _, row := range rows {
			keys = append(keys, row.Key)
		}
		if r.exitCode != 0 || err != nil || !slices.Equal(keys, want) {
			t.Errorf("target %q exit=%d err=%v keys=%q want %q", target, r.exitCode, err, keys, want)
		}
	}
}

func TestFindDepthBoundary(t *testing.T) {
	ctx := &findContext{matchPrefix: "lab/bucket/dir/", clnt: &S3Client{targetURL: newClientURL("https://example.org/bucket/dir")}}
	for _, tc := range []struct{ key, want, shallow string }{
		{"dir", "dir", "dir"},
		{"dir/", "dir/", "dir/"},
		{"dir/file", "dir/file", "dir/file"},
		{"dir//file", "dir//file", "dir//"},
		{"dir/inner/file", "dir/inner/file", "dir/inner/"},
		{"dir2", "", ""},
		{"dir-sibling/child/file", "", ""},
	} {
		for depth, want := range []string{tc.want, tc.shallow} {
			ctx.maxDepth = uint(depth)
			item := contentMessage{Key: "lab/bucket/" + tc.key}
			if !ctx.limitDepth(&item) {
				item.Key = ""
			}
			if want != "" {
				want = "lab/bucket/" + want
			}
			if item.Key != want {
				t.Errorf("depth %d, key %q: got %q want %q", depth, tc.key, item.Key, want)
			}
		}
	}
	if got := trimSuffixAtMaxDepth("dir/", "dir/a/b", "/", ^uint(0)); got != "dir/a/b" {
		t.Errorf("large maxdepth changed path to %q", got)
	}
}

// A URL without an alias must keep its authority when formatting a find
// result. Only local watch events may have extra leading path components.
func TestFindUnaliasedPath(t *testing.T) {
	const root = "http://example.test/files/"
	ctx := &findContext{
		clnt:        &S3Client{targetURL: newClientURL(strings.TrimSuffix(root, "/"))},
		matchPrefix: root,
	}
	for _, depth := range []uint{0, 1} {
		ctx.maxDepth = depth
		item := contentMessage{Key: getAliasedPath(ctx, root+"top")}
		if !ctx.limitDepth(&item) || item.Key != root+"top" {
			t.Errorf("depth %d: got %q, want %q", depth, item.Key, root+"top")
		}
	}
}

func TestFindLocalRootAttributes(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{root, root + string(filepath.Separator)} {
		for _, tc := range []struct {
			filter string
			want   bool
		}{
			{"--older-than=7d", false},
			{"--newer-than=1d", true},
			{"--smaller=1", info.Size() < 1},
		} {
			r := runCLI(t, "", nil, "--json", "find", "--maxdepth=1", "--regex=^$", tc.filter, target)
			rows, err := parseFindJSONOutput(string(r.stdout))
			if r.exitCode != 0 || err != nil || tc.want && (len(rows) != 1 || rows[0].Key != root || rows[0].Size != info.Size() || !rows[0].Time.Equal(info.ModTime())) ||
				!tc.want && len(rows) != 0 {
				t.Errorf("find %s %q: exit=%d err=%v stdout=%s stderr=%s", tc.filter, target, r.exitCode, err, r.stdout, r.stderr)
			}
		}
	}
}

// Exercise the recursive walker used by find and du on a synthetic empty volume.
type findRootListing struct {
	*fsClient
	child os.FileInfo
}

func (c findRootListing) List(_ context.Context, opts ListOptions) <-chan *ClientContent {
	ch := make(chan *ClientContent)
	go c.listDirOpt(ch, opts.Incomplete, opts.ShowDir, func(name string) ([]os.FileInfo, error) {
		if name != c.PathURL.Path {
			return nil, os.ErrNotExist
		}
		return []os.FileInfo{c.child}, nil
	})
	return ch
}

func TestFindVolumeRoot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "child")
	if err := os.WriteFile(file, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	child, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{"/"}
	if runtime.GOOS == "windows" {
		roots = []string{`C:\`, `\\server\share\`}
	}
	for _, root := range roots {
		dir := &ClientContent{URL: *newClientURL(root), Type: os.ModeDir, Time: time.Unix(123, 0), Size: 42}
		ctx := &findContext{
			clnt: findRootListing{&fsClient{PathURL: &dir.URL}, child}, localRoot: dir, matchPrefix: root,
			regexPattern: regexp.MustCompile("^(child)?$"), maxDepth: 1,
		}
		out := captureCommandJSON(t, func() {
			if err := doFind(t.Context(), ctx); err != nil {
				t.Fatal(err)
			}
		})
		rows, err := parseFindJSONOutput(out)
		if err != nil || len(rows) != 2 || rows[0].Key != root || rows[0].Size != dir.Size || !rows[0].Time.Equal(dir.Time) ||
			rows[1].Key != filepath.Join(root, "child") || rows[1].Size != child.Size() {
			t.Errorf("find %q lost the root attributes or child: %s (%v)", root, out, err)
		}
		if ctx.limitDepth(&contentMessage{Key: strings.TrimSuffix(root, string(filepath.Separator))}) {
			t.Errorf("find %q accepted a path stripped of its root separator", root)
		}
	}
}

func TestFindDirectSiteRequiresAlias(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("direct URL reached the server: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	defer server.Close()
	for _, suffix := range []string{"", "/", "//"} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "find", server.URL+suffix)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("alias set")) {
			t.Errorf("direct root %q: exit=%d stdout=%s stderr=%s", suffix, r.exitCode, r.stdout, r.stderr)
		}
	}
}

func TestFindAliasRootSlashes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>files</Name></Bucket></Buckets></ListAllMyBucketsResult>")
		case r.Method == http.MethodGet && r.URL.Path == "/files/":
			contents := "<Contents><Key>/dir//item</Key><Size>3</Size></Contents>"
			switch prefix := r.URL.Query().Get("prefix"); prefix {
			case "":
				contents += "<Contents><Key>dir/item</Key><Size>4</Size></Contents>"
			case "/dir//":
			default:
				t.Errorf("unexpected prefix: %q", prefix)
			}
			_, _ = io.WriteString(w, "<ListBucketResult>"+contents+"</ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	env := []string{"MC_REGION=us-east-1"}
	const key = "b4/files//dir//item"
	site := []string{"b4/files", key, "b4/files/dir/item"}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"b4"}, site},
		{[]string{"b4/"}, site},
		{[]string{"b4//"}, site},
		{[]string{"b4//", "--maxdepth=1"}, []string{"b4/files"}},
		{[]string{"b4//", "--regex=^files//dir//item$"}, []string{key}},
		{[]string{"b4/files//dir//", "--regex=^item$"}, []string{key}},
	} {
		r := runCLI(t, server.URL, env, append([]string{"--json", "find"}, tc.args...)...)
		rows, err := parseFindJSONOutput(string(r.stdout))
		var keys []string
		for _, row := range rows {
			keys = append(keys, row.Key)
		}
		if r.exitCode != 0 || err != nil || !slices.Equal(keys, tc.want) {
			t.Errorf("find %q: exit=%d err=%v got %q want %q", tc.args, r.exitCode, err, keys, tc.want)
		}
	}
	if r := runCLI(t, server.URL, env, "--json", "find", "b4///"); r.exitCode == 0 {
		t.Errorf("invalid site root listed: %s", r.stdout)
	}
}

func TestFindS3RootBoundary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/files/node":
			w.Header().Set("Last-Modified", "Sun, 05 Jan 2025 16:00:00 GMT")
			w.Header().Set("Content-Length", "1")
		case r.Method == http.MethodGet && r.URL.Path == "/files/" && r.URL.Query().Get("prefix") == "node":
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>node</Key></Contents>"+
				"<Contents><Key>node.txt</Key></Contents><Contents><Key>node/a</Key></Contents>"+
				"<Contents><Key>node2/file</Key></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, flags := range [][]string{nil, {"--maxdepth=0"}, {"--maxdepth=2"}} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append([]string{"--json", "find", "b4/files/node"}, flags...)...)
		rows, err := parseFindJSONOutput(string(r.stdout))
		if r.exitCode != 0 || err != nil || len(rows) != 2 || rows[0].Key != "b4/files/node" || rows[1].Key != "b4/files/node/a" {
			t.Errorf("find %v exit=%d err=%v stdout=%s stderr=%s", flags, r.exitCode, err, r.stdout, r.stderr)
		}
	}
}
