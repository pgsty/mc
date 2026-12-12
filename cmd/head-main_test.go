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
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestHeadLongLines(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lines")
	for _, tc := range []struct {
		name  string
		data  string
		count string
		want  string
	}{
		{"long", strings.Repeat("x", 8000) + "\nend\n", "1", strings.Repeat("x", 8000) + "\n"},
		{"boundary", strings.Repeat("a", 4096) + "\nend\n", "2", strings.Repeat("a", 4096) + "\nend\n"},
		{"exact EOF", strings.Repeat("b", 8192), "3", strings.Repeat("b", 8192) + "\n"},
		{"split CRLF", strings.Repeat("a", 4095) + "\r\n\nend", "2", strings.Repeat("a", 4095) + "\n\n"},
		{"UTF-8", strings.Repeat("水", 70000) + "\r\nend", "2", strings.Repeat("水", 70000) + "\nend\n"},
		{"empty", "", "1", ""},
		{"zero", "a\n", "0", ""},
		{"default", strings.Repeat("f\n", 11), "-1", strings.Repeat("f\n", 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			got := runCLI(t, "", nil, "head", "-n", tc.count, file)
			if got.exitCode != 0 || !bytes.Equal(got.stdout, []byte(tc.want)) {
				t.Fatalf("exit=%d got %d bytes, want %d, stderr=%s", got.exitCode, len(got.stdout), len(tc.want), got.stderr)
			}
		})
	}
}

func TestHeadTerminalFragments(t *testing.T) {
	for _, r := range []string{"é", "水", "🌏"} {
		for i := 1; i < len(r); i++ {
			prefix := strings.Repeat("x", 4096-i)
			src := prefix + r + "\x00\r\nend\n"
			var dst bytes.Buffer
			if err := writeHeadLines(newPrettyStdout(&dst), strings.NewReader(src), 1); err != nil {
				t.Fatal(err)
			}
			if dst.String() != prefix+r+"^?\n" {
				t.Fatalf("corrupted %q across a fragment boundary at %d", r, i)
			}
		}
	}
}

type headWriterFunc func([]byte) (int, error)

func (f headWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestHeadTerminalInvalidTail(t *testing.T) {
	// A valid rune followed by stray continuation bytes must render
	// the same way whether or not the input spans a buffer boundary.
	input := strings.Repeat("a", 4091) + "水\x80\x80\n"
	var got, want bytes.Buffer
	if _, err := newPrettyStdout(&want).Write([]byte(input)); err != nil {
		t.Fatal(err)
	}
	if err := writeHeadLines(newPrettyStdout(&got), strings.NewReader(input), 1); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Errorf("unexpected fragment tail %q, want %q", got.String()[4091:], want.String()[4091:])
	}
}

func TestHeadStreamErrors(t *testing.T) {
	failed := errors.New("stream failed")
	var dst bytes.Buffer
	if err := writeHeadLines(&dst, io.MultiReader(strings.NewReader(strings.Repeat("x", 5000)), iotest.ErrReader(failed)), 1); !errors.Is(err, failed) {
		t.Fatalf("read: got %v", err)
	}
	if bytes.Contains(dst.Bytes(), []byte("\n")) {
		t.Fatal("failed read produced a complete line")
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  error
	}{
		{"prefix", 0, failed},
		{"newline", 5000, failed},
		{"short", 5000, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remaining := tc.limit
			out := headWriterFunc(func(p []byte) (int, error) {
				if remaining == 0 {
					if tc.want == io.ErrShortWrite {
						return 0, nil
					}
					return 0, failed
				}
				remaining -= len(p)
				return len(p), nil
			})
			if err := writeHeadLines(out, strings.NewReader(strings.Repeat("a", 5000)+"\n"), 1); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}
