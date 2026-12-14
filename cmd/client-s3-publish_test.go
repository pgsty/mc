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
	"time"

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
		replay              *mirrorWrite
	}{
		{"regular PUT", false, false, false, nil, nil},
		{"create PUT", false, false, true, nil, nil},
		{"create multipart", false, true, true, nil, nil},
		{"create encrypted multipart", false, true, true, customer, nil},
		{"regular copy", true, false, false, nil, nil},
		{"create copy", true, false, true, nil, nil},
		{"create multipart copy", true, true, true, nil, nil},
		{"create encrypted multipart copy", true, true, true, customer, nil},
		{"conflicting multipart copy", true, true, true, nil, nil},
		{"active create PUT", false, false, true, nil, &mirrorWrite{}},
		{"active create multipart", false, true, true, nil, &mirrorWrite{}},
		{"active create copy", true, false, true, nil, &mirrorWrite{}},
		{"active conflicting multipart copy", true, true, true, nil, &mirrorWrite{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conflict := strings.HasSuffix(tc.name, "conflicting multipart copy")
			var starts, parts, publishes, aborts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				// A one-sided active-active inventory entry requires both
				// the creation condition and the signed operation origin.
				replay := tc.replay != nil && (r.Method == http.MethodPut || r.Method == http.MethodPost) && !q.Has("partNumber")
				if (r.Header.Get(mirrorReplayHeader) == mirrorReplayActive) != replay ||
					strings.Contains(r.Header.Get("Authorization"), mirrorReplayHeader) != replay {
					t.Errorf("%s %s: wrong signed mirror origin", r.Method, r.URL)
				}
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
				perr = c.Copy(t.Context(), "/source/src", CopyOptions{mirrorReplay: tc.replay, ifNotExists: tc.create, size: size, tgtSSE: tc.sse}, nil)
			} else {
				size := 32
				if tc.multi {
					size = 5<<20 + 1
				}
				body := bytes.NewReader(make([]byte, size))
				_, perr = c.Put(t.Context(), body, int64(size), nil, PutOptions{mirrorReplay: tc.replay, ifNotExists: tc.create, sse: tc.sse, multipartSize: 5 << 20})
			}
			if (perr != nil) != conflict || (aborts.Load() == 1) != conflict {
				t.Fatalf("got error %v and %d aborts, conflict %t", perr, aborts.Load(), conflict)
			}
			if tc.replay != nil && !tc.replay.commitSent.Load() {
				t.Error("attempted commit must prevent unconditional retries")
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

// The destination must affirm support on the HEAD miss for this transfer.
// An unrecognized hint must not silently opt an older endpoint into COPY.
func TestMirrorCreateOnlyCopyCapability(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hint     []string
		wantCopy bool
	}{
		{"old", nil, false},
		{"supported", []string{"*"}, true},
		{"future", []string{"unknown"}, false},
		{"ambiguous", []string{"*", "*"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads, reads, writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead && (r.URL.Path == "/source/" || r.URL.Path == "/target/"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
					contents := ""
					if strings.HasPrefix(r.URL.Path, "/source") {
						contents = "<Contents><Key>doc</Key><LastModified>2026-01-01T00:00:00Z</LastModified><ETag>source</ETag><Size>4</Size></Contents>"
					}
					fmt.Fprintf(w, "<ListBucketResult>%s</ListBucketResult>", contents)
				case r.Method == http.MethodHead && r.URL.Path == "/target/doc":
					heads.Add(1)
					for _, v := range tc.hint {
						w.Header().Add("X-Silo-Copy-If-None-Match", v)
					}
					w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodGet && r.URL.Path == "/source/doc":
					reads.Add(1)
					http.ServeContent(w, r, "doc", time.Unix(100, 0), strings.NewReader("body"))
				case r.Method == http.MethodPut && r.URL.Path == "/target/doc":
					writes.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					copying := r.Header.Get("X-Amz-Copy-Source") != ""
					if copying != tc.wantCopy || r.Header.Get("If-None-Match") != "*" {
						t.Errorf("copy=%v, destination condition %q", copying, r.Header.Get("If-None-Match"))
					}
					w.Header().Set("ETag", "\"written\"")
					if copying {
						fmt.Fprint(w, "<CopyObjectResult><ETag>written</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>")
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			res := runCLI(t, srv.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "b4/source/", "b4/target/")
			if res.exitCode != 0 || heads.Load() != 1 || (reads.Load() == 0) != tc.wantCopy || writes.Load() != 1 {
				t.Fatalf("heads=%d reads=%d writes=%d exit=%d stdout=%s stderr=%s", heads.Load(), reads.Load(), writes.Load(), res.exitCode, res.stdout, res.stderr)
			}
		})
	}
}

// Only SSE-C has source-side copy headers. A source KMS or SSE-S3
// setting must never override the destination or reach UploadPartCopy.
func TestCopySourceEncryption(t *testing.T) {
	t.Setenv("MC_REGION", "us-east-1")
	kms, err := encrypt.NewSSEKMS("source-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := encrypt.NewSSEKMS("destination-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	customer, err := encrypt.NewSSEC(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		src, dst       encrypt.ServerSide
		algorithm, key string
	}{
		{"KMS to default", kms, nil, "", ""},
		{"KMS to S3", kms, encrypt.NewSSE(), "AES256", ""},
		{"S3 to KMS", encrypt.NewSSE(), dest, "aws:kms", "destination-key"},
		{"KMS to KMS", kms, dest, "aws:kms", "destination-key"},
		{"SSE-C to KMS", customer, dest, "aws:kms", "destination-key"},
	} {
		for _, multi := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/multipart=%t", tc.name, multi), func(t *testing.T) {
				var copies atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					h := r.Header
					q := r.URL.Query()
					if r.Method == http.MethodHead {
						w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
						w.Header().Set("Content-Length", "67108864")
						w.Header().Set("ETag", "\"source\"")
						return
					}
					_, _ = io.Copy(io.Discard, r.Body)
					algo, key := tc.algorithm, tc.key
					if q.Has("partNumber") {
						algo, key = "", ""
					}
					if h.Get("X-Amz-Server-Side-Encryption") != algo || h.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id") != key {
						t.Errorf("%s %s: unexpected destination encryption %q, key %q", r.Method, r.URL, h.Get("X-Amz-Server-Side-Encryption"), h.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"))
					}
					copyRequest := r.Method == http.MethodPut
					if (h.Get("X-Amz-Copy-Source-Server-Side-Encryption-Customer-Algorithm") == "AES256") != (copyRequest && tc.src.Type() == encrypt.SSEC) {
						t.Errorf("%s %s: unexpected SSE-C source headers", r.Method, r.URL)
					}
					w.Header().Set("Content-Type", "application/xml")
					switch {
					case q.Has("uploads"):
						fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>mine</UploadId></InitiateMultipartUploadResult>")
					case copyRequest:
						copies.Add(1)
						kind := "CopyObjectResult"
						if q.Has("partNumber") {
							kind = "CopyPartResult"
						}
						fmt.Fprintf(w, "<%s><ETag>part</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></%s>", kind, kind)
					case r.Method == http.MethodPost && q.Get("uploadId") == "mine":
						fmt.Fprint(w, "<CompleteMultipartUploadResult><Bucket>archive</Bucket><Key>dst</Key><ETag>done</ETag></CompleteMultipartUploadResult>")
					default:
						t.Errorf("unexpected %s %s", r.Method, r.URL)
					}
				}))
				defer srv.Close()
				c, perr := newFactory()(&Config{HostURL: srv.URL + "/archive/dst", AccessKey: "access", SecretKey: "secret"})
				if perr != nil {
					t.Fatal(perr)
				}
				size := int64(32)
				if multi {
					size = 64 << 20
				}
				if perr = c.Copy(t.Context(), "/source/src", CopyOptions{srcSSE: tc.src, tgtSSE: tc.dst, size: size, ifNotExists: true}, nil); perr != nil {
					t.Fatal(perr)
				}
				if copies.Load() == 0 {
					t.Fatal("missing copy request")
				}
			})
		}
	}
}
