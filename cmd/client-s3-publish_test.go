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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7/pkg/encrypt"
)

// Exercise the actual SDK request path. Looking at PutObjectOptions.Header
// alone misses options discarded by CompleteMultipartUpload.
func TestPublishWriteHeaders(t *testing.T) {
	t.Setenv("MC_REGION", "us-east-1")
	customer, err := encrypt.NewSSEC(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		copy, multi, create bool
		sse                 encrypt.ServerSide
	}{
		{"regular PUT", false, false, false, nil},
		{"create PUT", false, false, true, nil},
		{"create multipart", false, true, true, nil},
		{"create encrypted multipart", false, true, true, customer},
		{"regular copy", true, false, false, nil},
		{"create copy", true, false, true, nil},
		{"create multipart copy", true, true, true, nil},
		{"create encrypted multipart copy", true, true, true, customer},
		{"conflicting multipart copy", true, true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conflict := tc.name == "conflicting multipart copy"
			var starts, parts, publishes, aborts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method == http.MethodDelete {
					if !conflict || r.URL.Path != "/archive/dst" || q.Get("uploadId") != "mine" {
						t.Errorf("unexpected abort of %s", r.URL)
					}
					aborts.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method == http.MethodHead {
					w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
					w.Header().Set("Content-Length", "67108864")
					w.Header().Set("ETag", "\"source\"")
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				part := q.Has("partNumber")
				condition := tc.create && !part
				if (r.Header.Get("If-None-Match") == "*") != condition ||
					strings.Contains(r.Header.Get("Authorization"), ";if-none-match;") != condition {
					t.Errorf("%s %s: wrong signed creation condition", r.Method, r.URL)
				}
				if (r.Header.Get("X-Amz-Server-Side-Encryption-Customer-Algorithm") == "AES256") != (tc.sse != nil) {
					t.Errorf("%s %s: wrong encryption headers", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set("ETag", "\"etag\"")
				switch {
				case q.Has("uploads"):
					starts.Add(1)
					fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>mine</UploadId></InitiateMultipartUploadResult>")
				case part:
					parts.Add(1)
					if tc.copy {
						fmt.Fprint(w, "<CopyPartResult><ETag>part</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyPartResult>")
					}
				case r.Method == http.MethodPost && q.Get("uploadId") == "mine":
					publishes.Add(1)
					if conflict {
						w.WriteHeader(http.StatusPreconditionFailed)
						fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					fmt.Fprint(w, "<CompleteMultipartUploadResult><Bucket>archive</Bucket><Key>dst</Key><ETag>done</ETag></CompleteMultipartUploadResult>")
				case r.Method == http.MethodPut:
					publishes.Add(1)
					if tc.copy {
						fmt.Fprint(w, "<CopyObjectResult><ETag>done</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>")
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
			}))
			defer srv.Close()
			c, perr := newFactory()(&Config{HostURL: srv.URL + "/archive/dst", AccessKey: "access", SecretKey: "secret"})
			if perr != nil {
				t.Fatal(perr)
			}
			if tc.copy {
				size := int64(32)
				if tc.multi {
					size = 64 << 20
				}
				perr = c.Copy(t.Context(), "/source/src", CopyOptions{ifNotExists: tc.create, size: size, tgtSSE: tc.sse}, nil)
			} else {
				size := 32
				if tc.multi {
					size = 5<<20 + 1
				}
				body := bytes.NewReader(make([]byte, size))
				_, perr = c.Put(t.Context(), body, int64(size), nil, PutOptions{ifNotExists: tc.create, sse: tc.sse, multipartSize: 5 << 20})
			}
			if (perr != nil) != conflict || (aborts.Load() == 1) != conflict {
				t.Fatalf("got error %v and %d aborts, conflict %t", perr, aborts.Load(), conflict)
			}
			if publishes.Load() != 1 || (starts.Load() == 1) != tc.multi || (parts.Load() > 0) != tc.multi {
				t.Errorf("starts %d, parts %d, publishes %d", starts.Load(), parts.Load(), publishes.Load())
			}
		})
	}
}

// ComposeObject may switch from multipart to an ordinary COPY after its
// internal HEAD sees an empty source. Never send that unplanned write.
func TestMultipartCopySourceShrankToZero(t *testing.T) {
	t.Setenv("MC_REGION", "us-east-1")
	var heads, writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/source/src" {
			heads.Add(1)
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("Content-Length", "0")
			w.Header().Set("ETag", "\"empty\"")
			return
		}
		writes.Add(1)
		fmt.Fprint(w, "<CopyObjectResult><ETag>empty</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>")
	}))
	defer srv.Close()
	c, err := newFactory()(&Config{HostURL: srv.URL + "/archive/dst", AccessKey: "access", SecretKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Copy(t.Context(), "/source/src", CopyOptions{ifNotExists: true, size: 64 << 20}, nil)
	if err == nil || !strings.Contains(err.ToGoError().Error(), "source changed") || heads.Load() != 1 || writes.Load() != 0 {
		t.Fatalf("got %v, %d source HEADs and %d unexpected writes", err, heads.Load(), writes.Load())
	}
}
