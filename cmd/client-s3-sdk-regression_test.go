// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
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
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func newSDKRegressionClient(t *testing.T, server *httptest.Server) *S3Client {
	t.Helper()
	api, err := minio.New(server.Listener.Addr().String(), &minio.Options{
		Creds:     credentials.NewStaticV4("access", "secret", ""),
		Region:    "us-east-1",
		Transport: server.Client().Transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &S3Client{api: api, targetURL: newClientURL(server.URL + "/bucket/object")}
}

// Exercise mcli's Put wrapper: a truncated source must never become a
// successfully completed object, and the outstanding upload must be aborted.
func TestS3PutStreamLength(t *testing.T) {
	const partSize = 5 << 20
	const size = 7 << 20
	for _, parallel := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			declared  int64
			available int
			wantErr   bool
		}{
			{"exact", size, size, false},
			{"short part", size, size - 1, true},
			{"short at part boundary", size, partSize, true},
			{"empty source", size, 0, true},
			{"unknown length", -1, size, false},
		} {
			t.Run("parallel="+strconv.FormatBool(parallel)+"/"+tc.name, func(t *testing.T) {
				var puts, shortParts, aborts, completes atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					switch {
					case r.Method == http.MethodPost && q.Has("uploads"):
						_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>test</UploadId></InitiateMultipartUploadResult>`)
					case r.Method == http.MethodPut && q.Get("uploadId") == "test":
						puts.Add(1)
						part, _ := strconv.Atoi(q.Get("partNumber"))
						if tc.wantErr && part > tc.available/partSize {
							shortParts.Add(1)
						}
						_, _ = io.Copy(io.Discard, r.Body)
						w.Header().Set("ETag", `"part-etag"`)
					case r.Method == http.MethodPost && q.Get("uploadId") == "test":
						completes.Add(1)
						_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>object</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
					case r.Method == http.MethodDelete && q.Get("uploadId") == "test":
						aborts.Add(1)
						w.WriteHeader(http.StatusNoContent)
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
				defer server.Close()
				client := newSDKRegressionClient(t, server)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				// Hide ReadAt to model a streamed source rather than a local file.
				reader := struct{ io.Reader }{bytes.NewReader(make([]byte, tc.available))}
				written, err := client.Put(ctx, reader, tc.declared, nil, PutOptions{
					multipartSize: partSize, multipartThreads: 2, concurrentStream: parallel,
				})
				if tc.wantErr {
					if err == nil {
						t.Fatal("truncated input reported success")
					}
					if _, ok := err.ToGoError().(UnexpectedEOF); !ok {
						t.Errorf("error = %v, want mcli UnexpectedEOF", err)
					}
					if shortParts.Load() != 0 || completes.Load() != 0 || aborts.Load() != 1 {
						t.Errorf("short parts=%d, completes=%d, aborts=%d; want 0, 0, 1", shortParts.Load(), completes.Load(), aborts.Load())
					}
					return
				}
				if err != nil || written != int64(tc.available) {
					t.Fatalf("written=%d, error=%v; want %d bytes", written, err, tc.available)
				}
				if puts.Load() != 2 || completes.Load() != 1 || aborts.Load() != 0 {
					t.Errorf("puts=%d, completes=%d, aborts=%d; want 2, 1, 0", puts.Load(), completes.Load(), aborts.Load())
				}
			})
		}
	}
}

// Keys containing XML control characters use the SDK's single-delete fallback.
// mcli must receive exactly one failed result for each rejected object.
func TestS3RemoveReportsFailureOnce(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/bucket/bad\x01key" || r.URL.Query().Get("versionId") != "held" ||
			r.Header.Get("X-Amz-Bypass-Governance-Retention") != "true" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		deletes.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied.</Message></Error>`)
	}))
	defer server.Close()
	client := newSDKRegressionClient(t, server)
	contents := make(chan *ClientContent, 1)
	contents <- &ClientContent{URL: ClientURL{Path: "/bucket/bad\x01key"}, VersionID: "held"}
	close(contents)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var results []RemoveResult
	for result := range client.Remove(ctx, false, false, true, false, contents) {
		results = append(results, result)
	}
	if len(results) != 1 || deletes.Load() != 1 {
		t.Fatalf("results=%d, DELETE requests=%d; want 1 each", len(results), deletes.Load())
	}
	if results[0].Err == nil || !strings.Contains(results[0].Err.ToGoError().Error(), "Access Denied") {
		t.Fatalf("result error = %v, want Access Denied", results[0].Err)
	}
	if results[0].ObjectName != "bad\x01key" || results[0].ObjectVersionID != "held" || !results[0].isObjectRejection() {
		t.Fatalf("lost individual DELETE identity: %+v", results[0])
	}
}

// Close a fully populated input before reading any result. Without a request
// boundary the SDK can commit the tail independently of the error consumer.
func TestS3RemoveRequestBoundaries(t *testing.T) {
	for _, mode := range []string{"decode-tail", "next-bucket", "caller-continues"} {
		t.Run(mode, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/xml")
				if posts.Add(1) == 1 {
					if mode == "decode-tail" {
						io.WriteString(w, "<DeleteResult><Deleted>")
					} else {
						w.WriteHeader(http.StatusForbidden)
						io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>batch refused</Message></Error>")
					}
					return
				}
				io.WriteString(w, "<DeleteResult><Deleted><Key>tail</Key></Deleted></DeleteResult>")
			}))
			defer server.Close()
			c := newSDKRegressionClient(t, server)
			count, tail := 1, "/second/tail"
			if mode == "decode-tail" {
				count, tail = 1000, "/bucket/tail"
			}
			input := make(chan *ClientContent, count+1)
			for i := range count {
				input <- &ClientContent{URL: ClientURL{Path: fmt.Sprintf("/bucket/k%d", i)}}
			}
			input <- &ClientContent{URL: ClientURL{Path: tail}}
			close(input)
			var results <-chan RemoveResult
			wantTail := mode == "caller-continues"
			if wantTail {
				// undo consumes the public stream and handles each error itself.
				results = c.Remove(t.Context(), false, false, false, false, input)
			} else {
				results = c.remove(t.Context(), s3RemoveOptions{stopOnRequestError: true}, input)
			}
			var failures, successes int
			for res := range results {
				if res.Err != nil {
					failures++
				} else if res.BucketName == "second" && res.ObjectName == "tail" {
					successes++
				} else {
					t.Errorf("unexpected success %+v", res)
				}
			}
			if failures != 1 || posts.Load() != int32(1+successes) || (successes == 1) != wantTail {
				t.Errorf("posts=%d successes=%d errors=%d", posts.Load(), successes, failures)
			}
		})
	}
}

func TestS3CancelFullVersionList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := cacheFuncTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || !r.URL.Query().Has("versions") {
				return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
			}
			var page strings.Builder
			page.WriteString("<ListVersionsResult>")
			for i := range 5 {
				fmt.Fprintf(&page, "<Version><Key>k%d</Key><VersionId>v1</VersionId></Version>", i)
			}
			page.WriteString("</ListVersionsResult>")
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(page.String())), Request: r}, nil
		})
		api, err := minio.New("localhost", &minio.Options{Region: "us-east-1", Transport: transport, Creds: credentials.NewStaticV4("access", "secret", "")})
		if err != nil {
			t.Fatal(err)
		}
		c := &S3Client{api: api}
		ctx, cancel := context.WithCancel(t.Context())
		versions := c.listVersions(ctx, "bucket", "", ListOptions{WithOlderVersions: true})
		first := <-versions
		if first.Key != "k0" || first.Err != nil {
			t.Fatalf("first listed version: %+v", first)
		}
		synctest.Wait() // The SDK has buffered a version and the consumer stopped reading.
		cancel()
		synctest.Wait()
		if _, open := <-versions; open {
			t.Fatal("version listing remained open after cancellation")
		}
		// synctest also requires the SDK's producer to exit.
	})
}
