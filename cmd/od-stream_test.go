// Copyright (c) 2026 PGSTY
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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/minio/mc/pkg/probe"
)

func TestODCopySizesCLI(t *testing.T) {
	for _, tc := range []struct {
		name, source, target, want string
		extra                      []string
		wantExit                   int
		partSize                   uint64
		parts, skip                int
	}{
		{name: "empty_default", target: "old", parts: 1},
		{name: "empty_explicit_parts", target: "old", extra: []string{"parts=3"}, parts: 3},
		{name: "explicit_zero", source: "data", target: "keep", extra: []string{"size=0"}, want: "keep", wantExit: 1},
		{name: "explicit_zero_bytes", source: "data", target: "keep", extra: []string{"size=0B"}, want: "keep", wantExit: 1},
		{name: "explicit_zero_empty_source", target: "keep", extra: []string{"size=0"}, want: "keep", wantExit: 1},
		{name: "normal", source: "0123456789", target: "old", want: "0123456789", partSize: 10, parts: 1},
		{name: "parts_skip", source: "0123456789", extra: []string{"size=2", "parts=2", "skip=1"}, want: "2345", partSize: 2, parts: 2, skip: 1},
		{name: "size_skip_auto_parts", source: "0123456789", extra: []string{"size=2", "skip=1"}, want: "23456789", partSize: 2, parts: 4, skip: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
			if err := os.WriteFile(source, []byte(tc.source), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte(tc.target), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--json", "od", "if=" + source, "of=" + target}, tc.extra...)
			result := runCLI(t, "http://127.0.0.1:1", nil, args...)
			if result.exitCode != tc.wantExit {
				t.Fatalf("exit=%d, want %d; stdout=%s stderr=%s", result.exitCode, tc.wantExit, result.stdout, result.stderr)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != tc.want {
				t.Fatalf("target=%q, error=%v, want %q", data, err, tc.want)
			}
			if tc.wantExit != 0 {
				if !strings.Contains(string(result.stdout)+string(result.stderr), "size must be greater than zero") {
					t.Fatalf("missing size diagnostic: stdout=%s stderr=%s", result.stdout, result.stderr)
				}
				return
			}
			var message odMessage
			if err := json.Unmarshal(result.stdout, &message); err != nil {
				t.Fatal(err)
			}
			if message.Status != "success" || message.TotalSize != int64(len(tc.want)) ||
				message.PartSize != tc.partSize || message.Parts != tc.parts || message.Skip != tc.skip {
				t.Errorf("unexpected copy summary: %+v", message)
			}
		})
	}
}

func TestODRejectsMalformedOperand(t *testing.T) {
	result := runCLI(t, "http://127.0.0.1:1", nil, "--json", "od", "badoperand")
	if result.exitCode != 1 {
		t.Fatalf("exit=%d, want 1; stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
	}
	var message struct {
		Status string       `json:"status"`
		Error  errorMessage `json:"error"`
	}
	if err := json.Unmarshal(result.stdout, &message); err != nil {
		t.Fatalf("expected JSON error: %v; stdout=%q stderr=%q", err, result.stdout, result.stderr)
	}
	if message.Status != "error" || message.Error.Type != "fatal" ||
		!strings.Contains(message.Error.Message, "Invalid od operand") ||
		!strings.Contains(message.Error.Cause.Message, "Invalid arguments provided") {
		t.Fatalf("unexpected malformed operand error: %+v", message)
	}
	if len(result.stderr) != 0 {
		t.Fatalf("unexpected stderr: %q", result.stderr)
	}
}

func TestODRejectsInvalidNumericArguments(t *testing.T) {
	partsOverflow, skipOverflow := "parts and size exceed", "skip and size exceed"
	if strconv.IntSize == 32 {
		// These counts are rejected by Atoi before transfer-size arithmetic.
		partsOverflow, skipOverflow = "value out of range", "value out of range"
	}
	for _, tc := range []struct {
		name, extra, wantError string
	}{
		{name: "negative_parts", extra: "parts=-1", wantError: "parts must be non-negative"},
		{name: "negative_skip", extra: "skip=-1", wantError: "skip must be non-negative"},
		{name: "parts_overflow", extra: "parts=9223372036854775807", wantError: partsOverflow},
		{name: "skip_overflow", extra: "skip=9223372036854775807", wantError: skipOverflow},
		{name: "skip_beyond_source", extra: "skip=6", wantError: "skip exceeds source size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
			if err := os.WriteFile(source, []byte("0123456789"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			args := []string{"--json", "od", "if=" + source, "of=" + target, "size=2", tc.extra}
			result := runCLI(t, "http://127.0.0.1:1", nil, args...)
			if result.exitCode != 1 {
				t.Fatalf("exit=%d, want 1; stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			var message struct {
				Status string       `json:"status"`
				Error  errorMessage `json:"error"`
			}
			if err := json.Unmarshal(result.stdout, &message); err != nil {
				t.Fatalf("expected JSON error: %v; stdout=%q stderr=%q", err, result.stdout, result.stderr)
			}
			if message.Status != "error" || !strings.Contains(message.Error.Cause.Message, tc.wantError) {
				t.Fatalf("error cause=%q, want %q", message.Error.Cause.Message, tc.wantError)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "keep" {
				t.Fatalf("target=%q, error=%v, want keep", got, err)
			}
		})
	}
}

type trackingPart struct {
	*bytes.Reader
	closed bool
}

func (r *trackingPart) Close() error {
	r.closed = true
	return nil
}

func TestMultiPartReaderPreservesOrderAndClosesParts(t *testing.T) {
	first := &trackingPart{Reader: bytes.NewReader([]byte("first"))}
	second := &trackingPart{Reader: bytes.NewReader([]byte("second"))}
	reader := &multiPartReader{
		readers: []io.ReadCloser{first, second},
		reader:  io.MultiReader(first, second),
	}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "firstsecond" {
		t.Fatalf("read=%q error=%v", data, err)
	}
	if err := reader.Close(); err != nil || !first.closed || !second.closed {
		t.Fatalf("close error=%v first=%v second=%v", err, first.closed, second.closed)
	}
}

type partDownloadClient struct {
	Client
	requested []int
	opened    []*trackingPart
	failPart  int
}

func (c *partDownloadClient) GetPart(_ context.Context, part int) (io.ReadCloser, *probe.Error) {
	c.requested = append(c.requested, part)
	if part == c.failPart {
		return nil, probe.NewError(errors.New("part unavailable"))
	}
	r := &trackingPart{Reader: bytes.NewReader([]byte(fmt.Sprintf("part%d", part)))}
	c.opened = append(c.opened, r)
	return r, nil
}

func TestMultiGetRequestsDistinctParts(t *testing.T) {
	for _, skip := range []int{0, 1} {
		c := &partDownloadClient{}
		r, err := multiGet(t.Context(), c, 3, skip)
		if err != nil {
			t.Fatal(err)
		}
		data, e := io.ReadAll(r)
		want := "part1part2part3"
		if skip == 1 {
			want = "part2part3"
		}
		if e != nil || string(data) != want {
			t.Fatalf("read=%q error=%v want=%q", data, e, want)
		}
		if e = r.Close(); e != nil {
			t.Fatal(e)
		}
		for _, r := range c.opened {
			if !r.closed {
				t.Fatal("part body was not closed")
			}
		}
	}
}

func TestMultiGetClosesPartsOnFailure(t *testing.T) {
	c := &partDownloadClient{failPart: 2}
	if _, err := multiGet(t.Context(), c, 3, 0); err == nil {
		t.Fatal("missing part error")
	}
	if len(c.opened) != 1 || !c.opened[0].closed {
		t.Fatal("part body leaked on later failure")
	}
}

func TestODMultipartDownloadContent(t *testing.T) {
	parts := []string{"first-part", "second-part"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		w.Header().Set("ETag", `"test-etag-2"`)
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprint(len(strings.Join(parts, ""))))
			return
		}
		part, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
		if err != nil || part < 1 || part > len(parts) {
			t.Errorf("unexpected part request: %s %s", r.Method, r.URL)
			http.Error(w, "bad part", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(parts[part-1])))
		_, _ = io.WriteString(w, parts[part-1])
	}))
	defer server.Close()
	for _, skip := range []int{0, 1} {
		target := filepath.Join(t.TempDir(), "download")
		result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "od", "if=b4/bucket/source", "of="+target, "parts=2", fmt.Sprintf("skip=%d", skip))
		want := strings.Join(parts[skip:], "")
		data, err := os.ReadFile(target)
		if result.exitCode != 0 || err != nil || string(data) != want {
			t.Fatalf("exit=%d data=%q error=%v stdout=%s stderr=%s", result.exitCode, data, err, result.stdout, result.stderr)
		}
	}
}
