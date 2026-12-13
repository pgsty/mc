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
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/cli"
	"github.com/minio/mc/pkg/probe"
)

func TestParseMetaData(t *testing.T) {
	metaDataCases := []struct {
		input  string
		output map[string]string
		err    error
		status bool
	}{
		// success scenario using ; as delimiter
		{"key1=value1;key2=value2", map[string]string{"Key1": "value1", "Key2": "value2"}, nil, true},
		// success scenario using ; as delimiter
		{"key1=m1=m2,m3=m4;key2=value2", map[string]string{"Key1": "m1=m2,m3=m4", "Key2": "value2"}, nil, true},
		// success scenario using = more than once
		{"Cache-Control=max-age=90000,min-fresh=9000;key1=value1;key2=value2", map[string]string{"Cache-Control": "max-age=90000,min-fresh=9000", "Key1": "value1", "Key2": "value2"}, nil, true},
		// using different delimiter, other than '=' between key value
		{"key1:value1;key2:value2", nil, ErrInvalidMetadata, false},
		// using no delimiter
		{"key1:value1:key2:value2", nil, ErrInvalidMetadata, false},
		// success: use value in quotes
		{"Content-Disposition='form-data; name=\"description\"'", map[string]string{"Content-Disposition": "form-data; name=\"description\""}, nil, true},
		// success: use value in double quotes
		{"Content-Disposition=\"form-data; name='description'\"", map[string]string{"Content-Disposition": "form-data; name='description'"}, nil, true},
		// fail: unterminated quote
		{"Content-Disposition='form-data; name=\"description\"", nil, ErrInvalidMetadata, false},
		// fail: unterminated double quote
		{"Content-Disposition=\"form-data; name='description'", nil, ErrInvalidMetadata, false},
		// success: use value and key in quotes
		{"\"Content-Disposition\"='form-data; name=\"description\"'", map[string]string{"Content-Disposition": "form-data; name=\"description\""}, nil, true},
		// success: use value and key in quotes
		{"\"Content=Disposition;Other key part=this is also key data\"='form-data; name=\"description\"'", map[string]string{"Content=Disposition;Other key part=this is also key data": "form-data; name=\"description\""}, nil, true},
		// success: empty entries, such as a trailing separator, are ignored
		{"key1=value1;", map[string]string{"Key1": "value1"}, nil, true},
		{"key1=value1; ", map[string]string{"Key1": "value1"}, nil, true},
		{"key1=value1;;key2=value2", map[string]string{"Key1": "value1", "Key2": "value2"}, nil, true},
		// fail: no entry at all
		{";", nil, ErrInvalidMetadata, false},
		// fail: a key without a value, with or without a trailing separator
		{"key1=value1;key2", nil, ErrInvalidMetadata, false},
		{"key1=value1;key2;", nil, ErrInvalidMetadata, false},
	}

	for idx, testCase := range metaDataCases {
		metaDatamap, errMeta := getMetaDataEntry(testCase.input)
		if testCase.status == true {
			if errMeta != nil {
				t.Fatalf("Test %d: generated error not matching, expected = `%s`, found = `%s`", idx+1, testCase.err, errMeta)
			}
			if !reflect.DeepEqual(metaDatamap, testCase.output) {
				t.Fatalf("Test %d: generated Map not matching, expected = `%s`, found = `%s`", idx+1, testCase.input, metaDatamap)
			}
		}

		if testCase.status == false {
			if !reflect.DeepEqual(metaDatamap, testCase.output) {
				t.Fatalf("Test %d: generated Map not matching, expected = `%s`, found = `%s`", idx+1, testCase.input, metaDatamap)
			}
			if errMeta.Cause.Error() != testCase.err.Error() {
				t.Fatalf("Test %d: generated error not matching, expected = `%s`, found = `%s`", idx+1, testCase.err, errMeta)
			}
		}
	}
}

// Exercise the CLI through signed HTTP requests: server-side copy must use
// tagging replacement, and stream copy must give explicit tags precedence
// over preserved source tags. An explicit empty value clears tags.
func TestCopyMoveTags(t *testing.T) {
	for _, command := range []string{"cp", "mv"} {
		for _, stream := range []bool{false, true} {
			for _, preserve := range []bool{false, true} {
				for _, tagCase := range []string{"unset", "replace", "clear", "invalid"} {
					t.Run(fmt.Sprintf("%s/stream=%v/preserve=%v/%s", command, stream, preserve, tagCase), func(t *testing.T) {
						if preserve && runtime.GOOS == "windows" {
							t.Skip("--preserve is not supported on Windows")
						}
						const payload = "source bytes"
						var mu sync.Mutex
						var headers http.Header
						var copied string
						var deleted bool
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							mu.Lock()
							defer mu.Unlock()
							w.Header().Set("Content-Type", "application/xml")
							w.Header().Set("ETag", `"etag"`)
							w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
							switch {
							case r.URL.Query().Has("location"):
								_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
							case r.URL.Query().Has("object-lock"):
								_, _ = io.WriteString(w, `<ObjectLockConfiguration/>`)
							case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
								_, _ = io.WriteString(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
							case r.Method == http.MethodHead || r.Method == http.MethodGet:
								switch r.URL.Path {
								case "/bucket/source":
									w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
									if r.Header.Get("X-Amz-Tagging-Directive") == "ACCESS" {
										w.Header().Set("X-Amz-Tagging", "owner=source")
									}
									if r.Method == http.MethodGet {
										_, _ = io.WriteString(w, payload)
									}
								case "/bucket/target":
									w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
									w.WriteHeader(http.StatusNotFound)
								}
							case r.Method == http.MethodPut && r.URL.Path == "/bucket/target":
								headers = r.Header.Clone()
								if r.Header.Get("X-Amz-Copy-Source") != "" {
									copied = payload
									_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>`)
								} else {
									var body io.Reader = r.Body
									if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
										body = httputil.NewChunkedReader(body)
									}
									data, err := io.ReadAll(body)
									if err != nil {
										t.Error(err)
									}
									copied = string(data)
								}
							case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
								deleted = true
								_, _ = io.Copy(io.Discard, r.Body)
								_, _ = io.WriteString(w, `<DeleteResult><Deleted><Key>source</Key></Deleted></DeleteResult>`)
							default:
								t.Errorf("unexpected request: %s %s", r.Method, r.URL)
								w.WriteHeader(http.StatusBadRequest)
							}
						}))
						defer server.Close()
						args := []string{"--json", command}
						if preserve {
							args = append(args, "--preserve")
						}
						switch tagCase {
						case "replace":
							args = append(args, "--tags", "owner=target&note=hello+world")
						case "clear":
							args = append(args, "--tags=")
						case "invalid":
							args = append(args, "--tags", "=invalid")
						}
						target := "b4/bucket/target"
						if stream {
							target = "peer/bucket/target"
						}
						args = append(args, "b4/bucket/source", target)
						env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://access:secret@" + strings.TrimPrefix(server.URL, "http://")}
						result := runCLI(t, server.URL, env, args...)
						mu.Lock()
						defer mu.Unlock()
						if tagCase == "invalid" {
							if result.exitCode != 1 || headers != nil || deleted {
								t.Fatalf("invalid tags: exit=%d headers=%v deleted=%v output=%s %s", result.exitCode, headers, deleted, result.stdout, result.stderr)
							}
							return
						}
						if result.exitCode != 0 || copied != payload || deleted != (command == "mv") {
							t.Fatalf("exit=%d copied=%q deleted=%v output=%s %s", result.exitCode, copied, deleted, result.stdout, result.stderr)
						}
						wantTags, wantDirective := "", ""
						if tagCase == "replace" {
							wantTags = "note=hello+world&owner=target"
						} else if tagCase == "unset" && stream && preserve {
							wantTags = "owner=source"
						}
						if !stream && tagCase != "unset" {
							wantDirective = "REPLACE"
						}
						gotTags, err := url.ParseQuery(headers.Get("X-Amz-Tagging"))
						if err != nil || gotTags.Encode() != wantTags || headers.Get("X-Amz-Tagging-Directive") != wantDirective {
							t.Errorf("tagging headers=%v, want tags=%q directive=%q (parse error=%v)", headers, wantTags, wantDirective, err)
						}
						if headers.Get("X-Amz-Meta-X-Amz-Tagging") != "" {
							t.Error("tags leaked into user metadata")
						}
					})
				}
			}
		}
	}
}

func TestCopyMoveRejectInvalidAttributesBeforeTransfer(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	for _, command := range []string{"cp", "mv"} {
		for _, jsonOutput := range []bool{false, true} {
			for _, attr := range []string{"owner=alice;malformed", "owner=alice;malformed;", "owner='unterminated", ";"} {
				t.Run(fmt.Sprintf("%s/json=%v/%s", command, jsonOutput, attr), func(t *testing.T) {
					source := filepath.Join(t.TempDir(), "source")
					if err := os.WriteFile(source, []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
					args := []string{command, "--attr", attr, source, "b4/bucket/target"}
					if jsonOutput {
						args = append([]string{"--json"}, args...)
					}
					result := runCLI(t, server.URL, nil, args...)
					if result.exitCode != 1 || !strings.Contains(string(result.stdout)+string(result.stderr), "Unable to parse --attr") {
						t.Fatalf("exit=%d output=%s %s", result.exitCode, result.stdout, result.stderr)
					}
					if data, err := os.ReadFile(source); err != nil || string(data) != "keep" {
						t.Fatalf("invalid attributes changed source: %q %v", data, err)
					}
					if requests.Load() != 0 {
						t.Fatalf("invalid attributes reached the server: %d requests", requests.Load())
					}
				})
			}
		}
	}
}

func TestCopyMoveValidAttributes(t *testing.T) {
	for _, test := range []struct{ command, attr string }{
		{"cp", "owner=alice;note='a;b=c';Content-Type=text/plain"},
		{"mv", "owner=alice;note='a;b=c';Content-Type=text/plain"},
		// Empty entries, such as a trailing separator, are ignored.
		{"cp", "owner=alice;;note='a;b=c';Content-Type=text/plain;"},
		{"mv", "owner=alice;;note='a;b=c';Content-Type=text/plain;"},
	} {
		command := test.command
		t.Run(command+"/"+test.attr, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source")
			if err := os.WriteFile(source, []byte("payload"), 0o600); err != nil {
				t.Fatal(err)
			}
			var uploads atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.URL.Query().Has("object-lock"):
					_, _ = io.WriteString(w, `<ObjectLockConfiguration/>`)
				case r.Method == http.MethodHead:
					w.Header().Set("Content-Length", "0")
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
				case r.Method == http.MethodPut:
					_, _ = io.Copy(io.Discard, r.Body)
					uploads.Add(1)
					for key, want := range map[string]string{"X-Amz-Meta-Owner": "alice", "X-Amz-Meta-Note": "a;b=c", "Content-Type": "text/plain"} {
						if got := r.Header.Get(key); got != want {
							t.Errorf("%s=%q, want %q", key, got, want)
						}
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", command,
				"--attr", test.attr, source, "b4/bucket/target")
			if result.exitCode != 0 || uploads.Load() != 1 {
				t.Fatalf("exit=%d uploads=%d output=%s %s", result.exitCode, uploads.Load(), result.stdout, result.stderr)
			}
			_, err := os.Stat(source)
			if (err == nil) != (command == "cp") {
				t.Fatalf("unexpected source state after %s: %v", command, err)
			}
		})
	}
}

func TestCopyIntoLiteralObjectPrefix(t *testing.T) {
	cc := copyURLsContent{
		sourceContent: &ClientContent{URL: *newClientURL("https://example.org/source/dir/item")},
		targetURL:     "https://example.org/target/sub//",
	}
	if got := makeCopyContentTypeB(cc).TargetContent.URL.Path; got != "/target/sub//item" {
		t.Fatalf("changed literal destination prefix: %q", got)
	}
}

// This fixture keeps different source bytes at identical keys on two endpoints.
// Checking copied bytes and surviving sources detects both wrong reads and
// wrong delete routing, even when every HTTP request succeeds.
func TestCopyMoveMultipleAliases(t *testing.T) {
	for _, command := range []string{"cp", "mv"} {
		t.Run(command, func(t *testing.T) {
			var mu sync.Mutex
			objects := []map[string]string{
				{
					"/source/first": "A-first", "/source/second": "A-decoy",
					"/source/first.old": "A-sibling", "/target/first.old": "backup",
				},
				{"/source/second": "B-correct", "/source/second.old": "B-sibling"},
			}
			newServer := func(index int) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					w.Header().Set("Content-Type", "application/xml")
					w.Header().Set("ETag", `"etag"`)
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					switch {
					case r.URL.Query().Has("location"):
						_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
					case r.URL.Query().Has("object-lock"):
						_, _ = io.WriteString(w, `<ObjectLockConfiguration/>`)
					case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
						_, _ = fmt.Fprint(w, `<ListBucketResult><Name>source</Name><IsTruncated>false</IsTruncated>`)
						prefix := strings.TrimSuffix(r.URL.Path, "/") + "/" + r.URL.Query().Get("prefix")
						for key, value := range objects[index] {
							if strings.HasPrefix(key, prefix) {
								_, _ = fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size><ETag>"etag"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>`, strings.TrimPrefix(key, strings.TrimSuffix(r.URL.Path, "/")+"/"), len(value))
							}
						}
						_, _ = fmt.Fprint(w, `</ListBucketResult>`)
					case r.Method == http.MethodHead:
						if value, ok := objects[index][r.URL.Path]; ok {
							w.Header().Set("Content-Length", fmt.Sprint(len(value)))
						} else if strings.Count(r.URL.Path, "/") > 1 {
							w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
							w.WriteHeader(http.StatusNotFound)
						}
					case r.Method == http.MethodGet:
						value, ok := objects[index][r.URL.Path]
						if !ok {
							http.NotFound(w, r)
							return
						}
						w.Header().Set("Content-Length", fmt.Sprint(len(value)))
						_, _ = io.WriteString(w, value)
					case r.Method == http.MethodPut:
						if source := r.Header.Get("X-Amz-Copy-Source"); source != "" {
							source, _ = url.PathUnescape(source)
							objects[index][r.URL.Path] = objects[index]["/"+strings.TrimPrefix(source, "/")]
							_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>`)
						} else {
							var body io.Reader = r.Body
							if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
								body = httputil.NewChunkedReader(body)
							}
							data, err := io.ReadAll(body)
							if err != nil {
								t.Error(err)
							}
							objects[index][r.URL.Path] = string(data)
						}
					case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
						var deletion struct {
							Objects []struct{ Key string } `xml:"Object"`
						}
						if err := xml.NewDecoder(r.Body).Decode(&deletion); err != nil {
							t.Error(err)
						}
						_, _ = io.WriteString(w, `<DeleteResult>`)
						for _, object := range deletion.Objects {
							delete(objects[index], strings.TrimSuffix(r.URL.Path, "/")+"/"+object.Key)
							_, _ = fmt.Fprintf(w, `<Deleted><Key>%s</Key></Deleted>`, object.Key)
						}
						_, _ = io.WriteString(w, `</DeleteResult>`)
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
			}
			first, second := newServer(0), newServer(1)
			defer first.Close()
			defer second.Close()
			env := []string{"MC_REGION=us-east-1", "MC_HOST_peer=http://access2:secret2@" + strings.TrimPrefix(second.URL, "http://")}
			result := runCLI(t, first.URL, env, "--json", command, "b4/source/first", "peer/source/second", "b4/target/")
			if result.exitCode != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			mu.Lock()
			defer mu.Unlock()
			if objects[0]["/target/first"] != "A-first" || objects[0]["/target/second"] != "B-correct" {
				t.Fatalf("wrong copied content: %+v; stdout=%s stderr=%s", objects, result.stdout, result.stderr)
			}
			if objects[0]["/source/first.old"] != "A-sibling" || objects[0]["/target/first.old"] != "backup" ||
				objects[1]["/source/second.old"] != "B-sibling" {
				t.Fatalf("unrequested prefix match changed: %+v", objects)
			}
			if _, copied := objects[0]["/target/second.old"]; copied {
				t.Fatal("copied an unrequested prefix match")
			}
			_, firstExists := objects[0]["/source/first"]
			_, secondExists := objects[1]["/source/second"]
			if firstExists != (command == "cp") || secondExists != (command == "cp") || objects[0]["/source/second"] != "A-decoy" {
				t.Fatalf("wrong sources removed: %+v", objects)
			}
		})
	}
}

func TestCopyMovePreparationFailures(t *testing.T) {
	for _, command := range []string{"cp", "mv"} {
		for _, missingFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing-first=%v", command, missingFirst), func(t *testing.T) {
				dir := t.TempDir()
				good, missing, target := filepath.Join(dir, "good"), filepath.Join(dir, "missing"), filepath.Join(dir, "target")
				if err := os.WriteFile(good, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				sources := []string{good, missing}
				if missingFirst {
					sources[0], sources[1] = sources[1], sources[0]
				}
				args := append([]string{"--json", command}, sources...)
				args = append(args, target)
				result := runCLI(t, "http://127.0.0.1:1", nil, args...)
				if result.exitCode != 1 || !strings.Contains(string(result.stdout), "Unable to prepare") {
					t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
				}
				if data, err := os.ReadFile(filepath.Join(target, "good")); err != nil || string(data) != "keep" {
					t.Fatalf("valid source not copied: %q %v", data, err)
				}
				_, err := os.Stat(good)
				if (err == nil) != (command == "cp") {
					t.Fatalf("unexpected source state after %s: %v", command, err)
				}
			})
		}
	}
}

func TestCopyStreamingTotals(t *testing.T) {
	const count = 200
	source := t.TempDir()
	var expectedBytes int64
	for i := range count {
		size := 13 + (i%7)*257
		expectedBytes += int64(size)
		if err := os.WriteFile(filepath.Join(source, fmt.Sprintf("%03d", i)), bytes.Repeat([]byte("a"), size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, workers := range []int{1, 4, 32} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			result := runCLI(t, "http://127.0.0.1:1", nil, "--json", "cp", "--recursive", "--max-workers", fmt.Sprint(workers), source+string(filepath.Separator), t.TempDir())
			if result.exitCode != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", result.exitCode, result.stdout, result.stderr)
			}
			decoder := json.NewDecoder(bytes.NewReader(result.stdout))
			var seen, preparedBytes, total, transferred int64
			for {
				var record struct {
					Source      string
					Size        int64
					TotalCount  int64
					TotalSize   int64
					Total       int64
					Transferred int64
				}
				if err := decoder.Decode(&record); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if record.Source != "" {
					seen++
					preparedBytes += record.Size
					if record.TotalCount != seen || record.TotalSize != preparedBytes {
						t.Fatalf("bad cumulative totals: record=%+v want count=%d size=%d", record, seen, preparedBytes)
					}
				} else {
					total, transferred = record.Total, record.Transferred
				}
			}
			if seen != count || total != expectedBytes || transferred != expectedBytes {
				t.Fatalf("objects=%d total=%d transferred=%d, expected %d objects and %d bytes", seen, total, transferred, count, expectedBytes)
			}
		})
	}
}

func TestCopyCancellationDrainsWorkers(t *testing.T) {
	oldLoad := loadMcConfig
	defer func() { loadMcConfig = oldLoad }()
	loadMcConfig = func() (*configV10, *probe.Error) { return &configV10{}, nil }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, released := make(chan struct{}), make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("location"):
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "7")
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("ETag", `"etag"`)
		case r.Method == http.MethodGet:
			once.Do(func() { close(started) })
			<-r.Context().Done()
			close(released)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
	}))
	defer server.Close()
	t.Setenv("MC_HOST_cancelcopy", "http://access:secret@"+strings.TrimPrefix(server.URL, "http://"))
	target := filepath.Join(t.TempDir(), "target")
	flags := flag.NewFlagSet("cp", flag.ContinueOnError)
	for _, f := range cpFlags {
		f.Apply(flags)
	}
	if err := flags.Parse([]string{"cancelcopy/bucket/source", target}); err != nil {
		t.Fatal(err)
	}
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	captureCommandJSON(t, func() {
		err := doCopySession(ctx, cancel, cli.NewContext(cli.NewApp(), flags, nil), nil, false)
		var exit cli.ExitCoder
		if !errors.As(err, &exit) || exit.ExitCode() != globalCancelExitStatus {
			t.Errorf("canceled copy returned %v", err)
		}
	})
	if ctx.Err() != context.Canceled {
		t.Fatal("copy did not cancel during the transfer")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("request was not released")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("canceled copy left destination: %v", err)
	}
}

func TestCopyRejectsConflictingVersionSelectors(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	for _, flags := range [][]string{
		{"--version-id", "old", "--recursive"},
		{"-r", "--vid", "old"},
		{"--version-id", "old", "--rewind", "1d"},
		{"--version-id="},
		{"--vid="},
	} {
		args := append([]string{"--json", "cp"}, flags...)
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/key", "b4/target/")...)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("--version-id")) || requests.Load() != 0 {
			t.Errorf("flags=%v exit=%d requests=%d stdout=%s stderr=%s", flags, r.exitCode, requests.Load(), r.stdout, r.stderr)
		}
	}
}

func TestCopyPreserveSelectedVersion(t *testing.T) {
	for _, tc := range []struct{ attr, class, want string }{
		{"", "", "v1"},
		{"note=added", "", "v1"},
		{"", "STANDARD", "v1"},
		{"rev=override", "", "override"},
		{"X-Amz-Meta-Rev=override", "", "override"},
		{"rev=short;X-Amz-Meta-Rev=explicit", "", "explicit"},
	} {
		t.Run("attr="+tc.attr+"/class="+tc.class, func(t *testing.T) {
			rewind := tc.attr == "note=added" || tc.class != ""
			if !rewind && runtime.GOOS == "windows" {
				t.Skip("--preserve is not supported on Windows")
			}
			var copies atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case r.URL.Query().Has("object-lock"):
					_, _ = io.WriteString(w, "<ObjectLockConfiguration/>")
				case r.URL.Query().Has("versions"):
					_, _ = io.WriteString(w, `<ListVersionsResult>
						<Version><Key>source</Key><VersionId>new</VersionId><LastModified>2026-01-05T00:00:00Z</LastModified><Size>7</Size></Version>
						<Version><Key>source</Key><VersionId>old</VersionId><LastModified>2026-01-01T00:00:00Z</LastModified><Size>5</Size></Version>
					</ListVersionsResult>`)
				case r.URL.Query().Has("list-type"):
					_, _ = io.WriteString(w, "<ListBucketResult/>")
				case r.Method == http.MethodHead && r.URL.Path == "/bucket/source":
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "5")
					w.Header().Set("ETag", `"etag"`)
					w.Header().Set("X-Amz-Meta-Rev", "v1")
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set(AmzObjectLockLegalHold, "ON")
					if r.URL.Query().Get("versionId") != "old" {
						t.Errorf("metadata lookup lost version ID: %s", r.URL)
						w.Header().Set("X-Amz-Meta-Rev", "v2")
						w.Header().Set("X-Amz-Meta-Onlynew", "yes")
					}
				case r.Method == http.MethodHead && r.URL.Path == "/bucket/target":
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPut && r.URL.Path == "/bucket/target":
					copies.Add(1)
					checkCopyLock(t, r.Header, nil)
					if rewind && (r.Header.Get("Content-Type") != "image/png" ||
						r.Header.Get("X-Amz-Storage-Class") != tc.class ||
						tc.attr != "" && r.Header.Get("X-Amz-Meta-Note") != "added") {
						t.Error("as-of copy did not merge the selected version's headers")
					}
					src := r.Header.Get("X-Amz-Copy-Source")
					if !strings.HasSuffix(src, "bucket/source?versionId=old") || r.Header.Get("X-Amz-Meta-Rev") != tc.want || r.Header.Get("X-Amz-Meta-Onlynew") != "" {
						t.Errorf("copy source=%q rev=%q onlynew=%q", src, r.Header.Get("X-Amz-Meta-Rev"), r.Header.Get("X-Amz-Meta-Onlynew"))
					}
					_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"etag"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			args := []string{"--json", "cp", "-a", "--version-id", "old"}
			if rewind {
				args = []string{"--json", "cp", "--rewind=2026-01-04T00:00:00Z"}
			}
			if tc.attr != "" {
				args = append(args, "--attr", tc.attr)
			}
			if tc.class != "" {
				args = append(args, "--storage-class", tc.class)
			}
			r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, append(args, "b4/bucket/source", "b4/bucket/target")...)
			if r.exitCode != 0 || copies.Load() != 1 {
				t.Fatalf("exit=%d copies=%d stdout=%s stderr=%s", r.exitCode, copies.Load(), r.stdout, r.stderr)
			}
		})
	}
}

func TestCopyMoveSourceCollisions(t *testing.T) {
	for _, cmd := range []string{"cp", "mv"} {
		for _, tc := range []string{"collision", "repeated", "age filter", "recursive"} {
			t.Run(cmd+"/"+tc, func(t *testing.T) {
				root := t.TempDir()
				a, b, dst := filepath.Join(root, "first-input"), filepath.Join(root, "second-input"), filepath.Join(root, "output-dir")
				for _, d := range []string{a, b, dst} {
					if err := os.Mkdir(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				first, second := filepath.Join(a, "same"), filepath.Join(b, "same")
				for name, data := range map[string]string{first: "one", second: "two"} {
					if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				args := []string{"--json", cmd}
				src1, src2 := first, second
				want := "one"
				switch tc {
				case "repeated":
					src2 = first
				case "age filter":
					before := time.Now().Add(-48 * time.Hour)
					if err := os.Chtimes(first, before, before); err != nil {
						t.Fatal(err)
					}
					args = append(args, "--newer-than", "1d")
					want = "two"
				case "recursive":
					args = append(args, "--recursive")
					src1, src2 = a+string(filepath.Separator), b+string(filepath.Separator)
				}
				r := runCLI(t, "http://127.0.0.1:1", nil, append(args, src1, src2, dst)...)
				target := filepath.Join(dst, "same")
				if tc == "collision" || tc == "recursive" {
					if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("same destination")) {
						t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
					}
					for _, name := range []string{a, b, dst} {
						if !bytes.Contains(r.stdout, []byte(filepath.Base(name))) {
							t.Fatalf("missing path %q in %s", name, r.stdout)
						}
					}
					if tc == "collision" {
						for _, name := range []string{first, second} {
							if _, err := os.Stat(name); err != nil {
								t.Fatal(err)
							}
						}
						if _, err := os.Stat(target); !os.IsNotExist(err) {
							t.Fatalf("target unexpectedly created: %v", err)
						}
						return
					}
					if data, err := os.ReadFile(second); err != nil || string(data) != "two" {
						t.Fatalf("second input changed: %q, %v", data, err)
					}
				} else if r.exitCode != 0 || bytes.Count(r.stdout, []byte(`"source":`)) != 1 {
					t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
				}
				if data, err := os.ReadFile(target); err != nil || string(data) != want {
					t.Fatalf("target=%q want %q err=%v", data, want, err)
				}
			})
		}
	}
}

func TestCopyMoveReportsAllConflicts(t *testing.T) {
	for _, cmd := range []string{"cp", "mv"} {
		t.Run(cmd, func(t *testing.T) {
			dst := t.TempDir()
			var src []string
			for _, dir := range []string{"first-input", "second-input", "third-input"} {
				p := filepath.Join(t.TempDir(), dir)
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(p, "same")
				if err := os.WriteFile(name, []byte(dir), 0o600); err != nil {
					t.Fatal(err)
				}
				src = append(src, name)
			}
			r := runCLI(t, "", nil, "--json", cmd, src[0], src[1], src[2], src[1], src[0], dst)
			if r.exitCode != 1 || bytes.Count(r.stdout, []byte("same destination")) != 2 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			for _, name := range src {
				want := filepath.Base(filepath.Dir(name))
				data, err := os.ReadFile(name)
				if err != nil || string(data) != want || !bytes.Contains(r.stdout, []byte(want)) {
					t.Errorf("source %s changed or not reported: %q %v, stdout=%s", name, data, err, r.stdout)
				}
			}
			if files, err := os.ReadDir(dst); err != nil || len(files) != 0 {
				t.Errorf("destination contains %v, err=%v", files, err)
			}
		})
	}
}

// A failed spelling comparison must not forget a conflict already reported.
func TestCopyConflictAfterProbeFailure(t *testing.T) {
	dst := t.TempDir()
	// Exceed the filesystem component limit only when probing the pair.
	name := strings.Repeat("x", 300)
	var d copyDestinations
	add := func(src, name string) (bool, error) {
		return d.add(*newClientURL(filepath.Join(dst, src, name)), *newClientURL(filepath.Join(dst, name)))
	}
	if ok, err := add("a", name); !ok || err != nil {
		t.Fatalf("first input: %t, %v", ok, err)
	}
	if ok, err := add("b", name); ok || err == nil {
		t.Fatalf("missing first conflict: %t, %v", ok, err)
	}
	if ok, err := add("c", strings.ToUpper(name)); ok || err == nil || !strings.Contains(err.Error(), "cannot compare destinations") {
		t.Fatalf("missing comparison failure: %t, %v", ok, err)
	}
	if ok, err := add("b", name); ok || err != nil {
		t.Fatalf("repeated conflict: %t, %v", ok, err)
	}
}
