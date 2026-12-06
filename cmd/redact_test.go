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
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minio/colorjson"
	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
)

const (
	testSSECKey       = "MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE="
	testSourceSSECKey = "c291cmNlMzJieXRlc2xvbmdzZWNyZXRrZXlnaXZlbjE="
	testSessionToken  = "FQoGZXIvYXdzEBYaDG9wYXF1ZXRva2VuZXhhbXBsZQ"
)

func newTraceProbeRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://silo.example.com/bucket/object", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// dumpRedacted renders the request the way the tracers do, so the assertions
// cover what actually reaches --debug output rather than the header map alone.
func dumpRedacted(t *testing.T, req *http.Request) string {
	t.Helper()
	dump, err := httputil.DumpRequestOut(redactRequestForTrace(req), false)
	if err != nil {
		t.Fatal(err)
	}
	return string(dump)
}

func TestRedactRequestForTraceHidesLowercaseAccessKey(t *testing.T) {
	// A SILO or MinIO deployment's default key is lowercase; the previous
	// [A-Z0-9]+ pattern let it through verbatim. A key may also contain a
	// slash - this client only checks a key's length, and minio-go builds
	// Credential by concatenating the raw key with the scope - so a redactor
	// that stops at the first "/" would leak the rest of it.
	for _, accessKey := range []string{
		"minioadmin", "AKIAJNACEGBGMXBHLEZA", "siloAdmin1", "key-with.symbols", "team/alice", "a/b/c/d",
	} {
		req := newTraceProbeRequest(t)
		req.Header.Set("Authorization",
			"AWS4-HMAC-SHA256 Credential="+accessKey+"/20260830/us-east-1/s3/aws4_request, "+
				"SignedHeaders=host;x-amz-date, Signature=bbfaa693c626021bcb5f911cd898a1a30206c1fad6bad1e0eb89e282173bd24c")

		dump := dumpRedacted(t, req)
		if strings.Contains(dump, accessKey) {
			t.Errorf("access key %q leaked into trace: %s", accessKey, dump)
		}
		if strings.Contains(dump, "bbfaa693c626021bcb5f911cd898a1a30206c1fad6bad1e0eb89e282173bd24c") {
			t.Errorf("signature leaked into trace: %s", dump)
		}
		if !strings.Contains(dump, "Authorization: AWS4-HMAC-SHA256 "+redactedMarker) {
			t.Errorf("only the scheme should survive redaction: %s", dump)
		}
	}
}

func TestRedactRequestForTraceHidesSignatureV2Authorization(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.Header.Set("Authorization", "AWS minioadmin:Y10YHUZ0DTUterAUI6w3XKX7Iqk=")

	dump := dumpRedacted(t, req)
	if strings.Contains(dump, "minioadmin") || strings.Contains(dump, "Y10YHUZ0DTUterAUI6w3XKX7Iqk=") {
		t.Fatalf("signature v2 credentials leaked into trace: %s", dump)
	}
	if !strings.Contains(dump, "Authorization: AWS "+redactedMarker) {
		t.Fatalf("signature v2 header not redacted: %s", dump)
	}
}

func TestRedactRequestForTraceHidesSecretHeaders(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.Header.Set("X-Amz-Security-Token", testSessionToken)
	req.Header.Set("X-Amz-Server-Side-Encryption-Customer-Key", testSSECKey)
	req.Header.Set("X-Amz-Copy-Source-Server-Side-Encryption-Customer-Key", testSourceSSECKey)

	dump := dumpRedacted(t, req)
	for name, secret := range map[string]string{
		"security token":  testSessionToken,
		"SSE-C key":       testSSECKey,
		"copy-source key": testSourceSSECKey,
	} {
		if strings.Contains(dump, secret) {
			t.Errorf("%s leaked into trace: %s", name, dump)
		}
	}
}

func TestRedactRequestForTraceHidesPresignedQueryCredentials(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.URL.RawQuery = url.Values{
		"X-Amz-Credential":     []string{"minioadmin/20260830/us-east-1/s3/aws4_request"},
		"X-Amz-Signature":      []string{"bbfaa693c626021bcb5f911cd898a1a3"},
		"X-Amz-SecurityToken":  []string{"unrelated"},
		"X-Amz-Security-Token": []string{testSessionToken},
		"versionId":            []string{"keep-me"},
	}.Encode()

	dump := dumpRedacted(t, req)
	for _, secret := range []string{"minioadmin", "bbfaa693c626021bcb5f911cd898a1a3", testSessionToken} {
		if strings.Contains(dump, secret) {
			t.Errorf("presigned credential %q leaked into trace: %s", secret, dump)
		}
	}
	if !strings.Contains(dump, "versionId=keep-me") {
		t.Errorf("non-secret query parameters must survive: %s", dump)
	}
}

// The tracer runs inside an http.RoundTripper, which must not modify the
// request it was handed. Redacting in place also risked sending "**REDACTED**"
// as the SSE-C key if the request were retried.
func TestRedactRequestForTraceLeavesCallerRequestIntact(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=minioadmin/20260830/us-east-1/s3/aws4_request, Signature=abc123")
	req.Header.Set("X-Amz-Server-Side-Encryption-Customer-Key", testSSECKey)
	req.Header.Set("X-Amz-Security-Token", testSessionToken)
	originalQuery := "versionId=keep-me&X-Amz-Signature=abc123"
	req.URL.RawQuery = originalQuery
	originalURL := req.URL

	dumpRedacted(t, req)

	if got := req.Header.Get("X-Amz-Server-Side-Encryption-Customer-Key"); got != testSSECKey {
		t.Errorf("SSE-C key was mutated on the caller's request: %q", got)
	}
	if got := req.Header.Get("X-Amz-Security-Token"); got != testSessionToken {
		t.Errorf("security token was mutated on the caller's request: %q", got)
	}
	if !strings.Contains(req.Header.Get("Authorization"), "minioadmin") {
		t.Errorf("Authorization was mutated on the caller's request: %q", req.Header.Get("Authorization"))
	}
	if req.URL != originalURL || req.URL.RawQuery != originalQuery {
		t.Errorf("URL was mutated on the caller's request: %q", req.URL.RawQuery)
	}
}

func TestRedactRequestForTraceHandlesRequestWithoutCredentials(t *testing.T) {
	req := newTraceProbeRequest(t)
	dump := dumpRedacted(t, req)
	if !strings.Contains(dump, "GET /bucket/object HTTP/1.1") {
		t.Fatalf("unauthenticated request should still render: %s", dump)
	}
}

func TestRedactRequestForTraceHidesUnparseableCredential(t *testing.T) {
	// No 8-digit scope date to anchor on: give up the scope rather than the key.
	req := newTraceProbeRequest(t)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=minioadmin/not-a-scope, Signature=abc123")

	dump := dumpRedacted(t, req)
	if strings.Contains(dump, "minioadmin") {
		t.Fatalf("access key leaked when the scope did not parse: %s", dump)
	}
}

// --custom-header lets a caller attach any Authorization value, and a proxy in
// front of the endpoint may want Basic or Bearer credentials.
func TestRedactRequestForTraceHidesNonS3AuthorizationSchemes(t *testing.T) {
	for name, value := range map[string]string{
		"basic":   "Basic dXNlcjpodW50ZXIy",
		"bearer":  "Bearer eyJhbGciOiJIUzI1NiJ9.payload.signature",
		"opaque":  "some-opaque-token-value",
		"negotia": "Negotiate YIIFm",
	} {
		t.Run(name, func(t *testing.T) {
			req := newTraceProbeRequest(t)
			req.Header.Set("Authorization", value)

			dump := dumpRedacted(t, req)
			secret := value
			if scheme, rest, ok := strings.Cut(value, " "); ok {
				secret = rest
				if !strings.Contains(dump, scheme) {
					t.Errorf("scheme %q should stay visible: %s", scheme, dump)
				}
			}
			if strings.Contains(dump, secret) {
				t.Fatalf("credential leaked for %s: %s", name, dump)
			}
		})
	}
}

// minio-go sends this instead of X-Amz-Security-Token for S3 Express buckets.
func TestRedactRequestForTraceHidesS3ExpressSessionToken(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.Header.Set("X-Amz-S3session-Token", testSessionToken)

	if dump := dumpRedacted(t, req); strings.Contains(dump, testSessionToken) {
		t.Fatalf("S3 Express session token leaked into trace: %s", dump)
	}
}

func TestRedactRequestForTraceHidesSignatureV2QueryCredentials(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.URL.RawQuery = url.Values{
		"AWSAccessKeyId": []string{"minioadmin"},
		"Signature":      []string{"Y10YHUZ0DTUterAUI6w3XKX7Iqk="},
		"Expires":        []string{"1787765892"},
	}.Encode()

	dump := dumpRedacted(t, req)
	for _, secret := range []string{"minioadmin", "Y10YHUZ0DTUterAUI6w3XKX7Iqk="} {
		if strings.Contains(dump, secret) {
			t.Errorf("signature v2 presign credential %q leaked: %s", secret, dump)
		}
	}
	if !strings.Contains(dump, "Expires=1787765892") {
		t.Errorf("non-secret query parameters must survive: %s", dump)
	}
}

// url.Values.Get returns the first value, so a repeated parameter whose first
// value is empty could hide a real one behind it.
func TestRedactRequestForTraceHidesRepeatedQueryCredential(t *testing.T) {
	req := newTraceProbeRequest(t)
	req.URL.RawQuery = "X-Amz-Signature=&X-Amz-Signature=bbfaa693c626021bcb5f911cd898a1a3"

	if dump := dumpRedacted(t, req); strings.Contains(dump, "bbfaa693c626021bcb5f911cd898a1a3") {
		t.Fatalf("repeated query credential leaked: %s", dump)
	}
}

func dumpResponse(t *testing.T, resp *http.Response) string {
	t.Helper()
	dump, err := dumpResponseForTrace(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(dump)
}

func newTraceProbeResponse(t *testing.T, status int, body string) *http.Response {
	t.Helper()
	req := newTraceProbeRequest(t)
	return &http.Response{
		Status:        http.StatusText(status),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

func TestDumpResponseForTraceHidesSecretResponseHeaders(t *testing.T) {
	resp := newTraceProbeResponse(t, http.StatusBadRequest, "<Error/>")
	resp.Header.Set("X-Amz-Security-Token", testSessionToken)
	resp.Header.Set("X-Amz-Server-Side-Encryption-Customer-Key", testSSECKey)
	resp.Header.Set("Location", "https://silo.example.com/b/o?X-Amz-Signature=abc123&versionId=keep")

	dump := dumpResponse(t, resp)
	for _, secret := range []string{testSessionToken, testSSECKey, "X-Amz-Signature=abc123"} {
		if strings.Contains(dump, secret) {
			t.Errorf("response secret %q leaked: %s", secret, dump)
		}
	}
	if !strings.Contains(dump, "versionId=keep") {
		t.Errorf("non-secret redirect parameters must survive: %s", dump)
	}
}

// A proxying or buggy endpoint can echo a request header into its error text.
func TestDumpResponseForTraceScrubsReflectedRequestSecrets(t *testing.T) {
	resp := newTraceProbeResponse(t, http.StatusBadRequest,
		"<Error><Message>bad key "+testSSECKey+" for token "+testSessionToken+"</Message></Error>")
	resp.Request.Header.Set("X-Amz-Server-Side-Encryption-Customer-Key", testSSECKey)
	resp.Request.Header.Set("X-Amz-Security-Token", testSessionToken)

	dump := dumpResponse(t, resp)
	for _, secret := range []string{testSSECKey, testSessionToken} {
		if strings.Contains(dump, secret) {
			t.Errorf("reflected request secret %q leaked through the error body: %s", secret, dump)
		}
	}
	if !strings.Contains(dump, "<Error><Message>bad key") {
		t.Errorf("the rest of the error body must survive: %s", dump)
	}
}

// httputil.DumpResponse restores the body on whatever value it is handed, so
// the drain has to happen on the caller's response, not on a copy.
func TestDumpResponseForTraceLeavesBodyReadable(t *testing.T) {
	const body = "<Error><Code>NoSuchKey</Code></Error>"
	resp := newTraceProbeResponse(t, http.StatusNotFound, body)

	if dump := dumpResponse(t, resp); !strings.Contains(dump, "NoSuchKey") {
		t.Fatalf("error body should be dumped: %s", dump)
	}
	remaining, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(remaining) != body {
		t.Fatalf("caller's response body was consumed: %q", string(remaining))
	}
}

// A 2xx body can be an object payload; only failures are worth dumping.
func TestDumpResponseForTraceOmitsSuccessBodies(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusPartialContent} {
		resp := newTraceProbeResponse(t, status, "SENSITIVE-OBJECT-PAYLOAD")
		if dump := dumpResponse(t, resp); strings.Contains(dump, "SENSITIVE-OBJECT-PAYLOAD") {
			t.Errorf("status %d should not dump its body: %s", status, dump)
		}
	}
}

// Adversarial cases for credential redaction. Each one is a shape that the
// first, pattern-matching redactor let through. The rule they enforce is
// fail-closed: a value the redactor cannot parse is withheld whole, never
// passed on in the hope that it holds nothing sensitive.

const adversarialSecret = "SUPERSECRETVALUE0123456789"

func adversarialResponse(t *testing.T, header http.Header, body string) *http.Response {
	t.Helper()
	req := newTraceProbeRequest(t)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=deadbeef")
	return &http.Response{
		Status: "400 Bad Request", StatusCode: http.StatusBadRequest,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: req,
	}
}

func TestAdversarialRequestRedaction(t *testing.T) {
	for name, build := range map[string]func(*http.Request){
		"duplicate Authorization, first value empty": func(r *http.Request) {
			r.Header.Add("Authorization", "")
			r.Header.Add("Authorization", "AWS4-HMAC-SHA256 Credential="+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, Signature=abc")
		},
		"duplicate Authorization, both real": func(r *http.Request) {
			r.Header.Add("Authorization", "Bearer "+adversarialSecret)
			r.Header.Add("Authorization", "AWS4-HMAC-SHA256 Credential="+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, Signature=abc")
		},
		"access key containing a space": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key "+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=abc")
		},
		"access key containing a comma": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key,"+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=abc")
		},
		"access key containing a date fragment": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=abc/20200101/"+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=abc")
		},
		"access key containing a fake scope": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=x/20200101/r/s/aws4_request/"+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, Signature=abc")
		},
		"malformed SigV4 without a scope": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key "+adversarialSecret)
		},
		"SigV2 with a colon in the key": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS a:"+adversarialSecret+":sig")
		},
		"Proxy-Authorization": func(r *http.Request) {
			r.Header.Set("Proxy-Authorization", "Basic "+adversarialSecret)
		},
		"Cookie": func(r *http.Request) {
			r.Header.Set("Cookie", "session="+adversarialSecret)
		},
		"custom token header": func(r *http.Request) {
			r.Header.Set("X-Auth-Token", adversarialSecret)
		},
		"custom password header": func(r *http.Request) {
			r.Header.Set("X-Proxy-Password", adversarialSecret)
		},
		"SSE-KMS context": func(r *http.Request) {
			r.Header.Set("X-Amz-Server-Side-Encryption-Context", adversarialSecret)
		},
		"userinfo in the request URL": func(r *http.Request) {
			r.URL.User = url.UserPassword("user", adversarialSecret)
		},
		"custom token query parameter": func(r *http.Request) {
			r.URL.RawQuery = "x-session-token=" + adversarialSecret
		},
		"valid scope, non-hex Signature": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature="+adversarialSecret)
		},
		"unknown trailing field": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=ab12, Extra="+adversarialSecret)
		},
		"unknown field whose name is the secret": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key/20260831/us-east-1/s3/aws4_request, "+adversarialSecret+"=1, Signature=ab12")
		},
		"secret smuggled in SignedHeaders": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=key/20260831/us-east-1/s3/aws4_request, SignedHeaders=host;"+adversarialSecret+", Signature=ab12")
		},
		"text before Credential=": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 "+adversarialSecret+" Credential=key/20260831/us-east-1/s3/aws4_request, Signature=ab12")
		},
		"X-Api-Key": func(r *http.Request) {
			r.Header.Set("X-Api-Key", adversarialSecret)
		},
		"api_key query parameter": func(r *http.Request) {
			r.URL.RawQuery = "api_key=" + adversarialSecret + "&versionId=keep"
		},
		"password query parameter": func(r *http.Request) {
			r.URL.RawQuery = "password=" + adversarialSecret
		},
		"request trailer": func(r *http.Request) {
			r.Trailer = http.Header{"X-Auth-Token": {adversarialSecret}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := newTraceProbeRequest(t)
			build(req)
			if dump := dumpRedacted(t, req); strings.Contains(dump, adversarialSecret) {
				t.Fatalf("secret leaked:\n%s", dump)
			}
		})
	}
}

func TestAdversarialResponseRedaction(t *testing.T) {
	for name, resp := range map[string]*http.Response{
		"server reflects Authorization into body": adversarialResponse(t, http.Header{},
			"<Error><Message>got Authorization: AWS4-HMAC-SHA256 Credential="+adversarialSecret+"/20260831/us-east-1/s3/aws4_request, Signature=deadbeef</Message></Error>"),
		"server reflects only the access key": adversarialResponse(t, http.Header{},
			"<Error><Message>unknown key "+adversarialSecret+"</Message></Error>"),
		"server reflects a SigV2 header": adversarialResponse(t, http.Header{},
			"<Error><Message>AWS "+adversarialSecret+":YXNkZmFzZGZhc2RmYXNkZmFzZGY=</Message></Error>"),
		"server reflects a presigned URL": adversarialResponse(t, http.Header{},
			"<Error><Message>https://h/b/o?X-Amz-Signature="+adversarialSecret+"&x=1</Message></Error>"),
		"Set-Cookie":                   adversarialResponse(t, http.Header{"Set-Cookie": {"sid=" + adversarialSecret}}, ""),
		"Location with userinfo":       adversarialResponse(t, http.Header{"Location": {"https://user:" + adversarialSecret + "@host/x"}}, ""),
		"Location that fails to parse": adversarialResponse(t, http.Header{"Location": {"http://[::1/x?X-Amz-Signature=" + adversarialSecret}}, ""),
		"Authorization echoed as a response header": adversarialResponse(t,
			http.Header{"Authorization": {"AWS4-HMAC-SHA256 Credential=" + adversarialSecret + "/20260831/us-east-1/s3/aws4_request"}}, ""),
		"server reflects a non-hex signature": adversarialResponse(t, http.Header{},
			"<Error><Message>Signature="+adversarialSecret+" was rejected</Message></Error>"),
		"server reflects a password query": adversarialResponse(t, http.Header{},
			"<Error><Message>see https://h/x?password="+adversarialSecret+"&api_key="+adversarialSecret+"</Message></Error>"),
		"server reflects only the Bearer payload": bearerReflectingResponse(t, "<Error><Message>bad token "+adversarialSecret+"</Message></Error>"),
		"server reflects the Basic password":      basicReflectingResponse(t, "<Error><Message>wrong password "+adversarialSecret+"</Message></Error>"),
		"response trailer":                        trailerResponse(t),
	} {
		t.Run(name, func(t *testing.T) {
			dump, err := dumpResponseForTrace(resp)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(dump), adversarialSecret) {
				t.Fatalf("secret leaked:\n%s", string(dump))
			}
		})
	}
}

// Nothing of a signed value survives except its scheme: every preserved field
// - a scope, a SignedHeaders list - is a place a secret can be put.
func TestRedactAuthorizationKeepsOnlyTheScheme(t *testing.T) {
	for value, want := range map[string]string{
		"AWS4-HMAC-SHA256 Credential=k/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=ab12":                                            "AWS4-HMAC-SHA256 " + redactedMarker,
		"AWS4-HMAC-SHA256 Credential=k/20260831/" + strings.ToLower(adversarialSecret) + "/s3/aws4_request, Signature=ab12":                               "AWS4-HMAC-SHA256 " + redactedMarker,
		"AWS4-HMAC-SHA256 Credential=k/20260831/us-east-1/s3/aws4_request, SignedHeaders=host;" + strings.ToLower(adversarialSecret) + ", Signature=ab12": "AWS4-HMAC-SHA256 " + redactedMarker,
		"AWS4-HMAC-SHA256 Credential=nope": "AWS4-HMAC-SHA256 " + redactedMarker,
		"AWS key:sig":                      "AWS " + redactedMarker,
		"Bearer " + adversarialSecret:      "Bearer " + redactedMarker,
		"Basic dXNlcjpwYXNz":               "Basic " + redactedMarker,
		"opaque":                           redactedMarker,
		"":                                 "",
	} {
		if got := redactAuthorization(value); got != want {
			t.Errorf("redactAuthorization(%q) = %q, want %q", value, got, want)
		}
	}
}

// A header the caller attached with --custom-header is a secret whatever it
// is called.
func TestArbitraryCustomHeaderIsRedacted(t *testing.T) {
	saved := globalCustomHeader
	globalCustomHeader = http.Header{}
	globalCustomHeader.Add("X-Whatever", adversarialSecret)
	t.Cleanup(func() { globalCustomHeader = saved })

	req := newTraceProbeRequest(t)
	req.Header.Set("X-Whatever", adversarialSecret)
	req.Header.Set("X-Request-Id", "keep-this")
	dump := dumpRedacted(t, req)
	if strings.Contains(dump, adversarialSecret) {
		t.Fatalf("custom header value leaked:\n%s", dump)
	}
	if !strings.Contains(dump, "X-Request-Id: keep-this") {
		t.Fatalf("a header the caller did not supply must stay visible:\n%s", dump)
	}

	resp := adversarialResponse(t, http.Header{}, "<Error><Message>bad "+adversarialSecret+"</Message></Error>")
	resp.Request.Header.Set("X-Whatever", adversarialSecret)
	out, err := dumpResponseForTrace(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), adversarialSecret) {
		t.Fatalf("reflected custom header value leaked:\n%s", out)
	}
}

// A --custom-header named Location is a caller-supplied secret too: the
// redirect-URL handling for Location must not replace full redaction, in the
// request or in the response.
func TestCustomLocationHeaderIsRedacted(t *testing.T) {
	saved := globalCustomHeader
	globalCustomHeader = http.Header{}
	globalCustomHeader.Add("Location", adversarialSecret)
	t.Cleanup(func() { globalCustomHeader = saved })

	req := newTraceProbeRequest(t)
	req.Header.Set("Location", adversarialSecret)
	dump := dumpRedacted(t, req)
	if strings.Contains(dump, adversarialSecret) {
		t.Fatalf("custom Location header value leaked:\n%s", dump)
	}
	if !strings.Contains(dump, "Location: "+redactedMarker) {
		t.Fatalf("custom Location header not fully redacted:\n%s", dump)
	}

	resp := adversarialResponse(t, http.Header{"Location": {"https://silo.example.com/next-page"}}, "")
	out, err := dumpResponseForTrace(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "next-page") || !strings.Contains(string(out), "Location: "+redactedMarker) {
		t.Fatalf("Location named by --custom-header not fully redacted in the response:\n%s", out)
	}
}

func TestScrubCredentialTextCoversEchoedShapes(t *testing.T) {
	text := "a Credential=" + adversarialSecret + "/20260831/us-east-1/s3/aws4_request b Signature=deadbeef01 c AWS " + adversarialSecret + ":YXNkZmFzZGZhc2RmYXNkZmFzZGY= d ?X-Amz-Security-Token=" + adversarialSecret + "&e=1"
	if got := scrubCredentialText(text); strings.Contains(got, adversarialSecret) || strings.Contains(got, "deadbeef01") {
		t.Fatalf("credential shape survived: %s", got)
	}
}

func bearerReflectingResponse(t *testing.T, body string) *http.Response {
	t.Helper()
	resp := adversarialResponse(t, http.Header{}, body)
	resp.Request.Header.Set("Authorization", "Bearer "+adversarialSecret)
	return resp
}

func basicReflectingResponse(t *testing.T, body string) *http.Response {
	t.Helper()
	resp := adversarialResponse(t, http.Header{}, body)
	resp.Request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("user:"+adversarialSecret)))
	return resp
}

func trailerResponse(t *testing.T) *http.Response {
	t.Helper()
	resp := adversarialResponse(t, http.Header{"Trailer": {"X-Auth-Token"}}, "chunk")
	resp.TransferEncoding = []string{"chunked"}
	resp.ContentLength = -1
	resp.Trailer = http.Header{"X-Auth-Token": {adversarialSecret}}
	return resp
}

func TestSecretRegistryScrubsRegisteredValues(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)

	registerSecret("longsecretvalue", "longsecretvalue-and-more", "", "short", "ab", redactedMarker)

	got := scrubKnownSecrets("a longsecretvalue-and-more b longsecretvalue c short d shortage ab")
	if strings.Contains(got, "longsecretvalue") {
		t.Fatalf("registered secret survived: %s", got)
	}
	// Longest first: the longer secret is replaced whole, not left as a
	// marker with "-and-more" dangling after it.
	if strings.Contains(got, "-and-more") {
		t.Fatalf("longer secret was not replaced whole: %s", got)
	}
	// A short value is scrubbed as a whole token only.
	if strings.Contains(got, " short ") || !strings.Contains(got, "shortage") {
		t.Fatalf("short value must be scrubbed as a token and nowhere else: %s", got)
	}
	// Two characters are never a secret.
	if !strings.HasSuffix(got, " ab") {
		t.Fatalf("two-character value must not be registered: %s", got)
	}
}

func TestScrubSecretsFromOutputCombinesShapesAndValues(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE=")

	text := "Unable to stat: server said Credential=minioadmin/20260831/us-east-1/s3/aws4_request " +
		"key MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE= Signature=0123abcd"
	got := scrubSecretsFromOutput(text)
	for _, leaked := range []string{"minioadmin", "MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE=", "0123abcd"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("%q survived output scrubbing: %s", leaked, got)
		}
	}
	if !strings.Contains(got, "Unable to stat: server said") {
		t.Fatalf("surrounding text must survive: %s", got)
	}
}

// Every credential the process reads must land in the registry, so the paths
// that read them are checked here rather than trusted.
func TestCredentialReadersRegisterSecrets(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)

	// MC_HOST_* style URL with a session token.
	if _, _, _, _, err := parseEnvURLStr("https://accesskey:envsecretkey123:envsessiontoken456@localhost:9000"); err != nil {
		t.Fatal(err)
	}
	// An SSE-C key spec, in the user's form and in the header's form.
	if _, _, _, err := parseSSEKey("mysilo/bucket=MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE", sseC); err != nil {
		t.Fatal(err)
	}

	for _, secret := range []string{
		"envsecretkey123", "envsessiontoken456",
		"MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE",
		"MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE=",
	} {
		if got := scrubKnownSecrets("[" + secret + "]"); got != "["+redactedMarker+"]" {
			t.Errorf("%q was not registered: %q", secret, got)
		}
	}
}

func TestRedactCredentialURLWithholdsAllUserinfo(t *testing.T) {
	for raw, want := range map[string]string{
		"https://key:secret@host:9000/bucket":      "https://" + redactedMarker + "@host:9000/bucket",
		"https://key:secret:token@host/bucket?x=1": "https://" + redactedMarker + "@host/bucket?x=1",
		"https://onlyuser@host":                    "https://" + redactedMarker + "@host",
		"key:secret@host/path":                     redactedMarker + "@host/path",
		"https://host/path":                        "https://host/path",
		// An "@" later in the URL is over-redacted on purpose: this text is
		// about to be printed, and a secret key may itself contain "/".
		"https://host/path?redirect=a@b":       "https://" + redactedMarker + "@b",
		"http://user:p a s s@ho st":            "http://" + redactedMarker + "@ho st",
		"https://user:pa/ss@host/x":            "https://" + redactedMarker + "@host/x",
		"https://user:p+a/s=s@host:9000/x?y=1": "https://" + redactedMarker + "@host:9000/x?y=1",
	} {
		if got := redactCredentialURL(raw); got != want {
			t.Errorf("redactCredentialURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

// Error paths that take a credential-bearing URL must not print it.
func TestEnvAliasErrorsDoNotEchoCredentials(t *testing.T) {
	const secret = "envsecretkey123"
	for name, raw := range map[string]string{
		"path in URL":        "https://key:" + secret + "@host/path",
		"query in URL":       "https://key:" + secret + "@host/?x=1",
		"unparseable host":   "https://key:" + secret + "@ho st",
		"unsupported scheme": "ftp://key:" + secret + "@host",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := expandAliasFromEnv(raw)
			if err == nil {
				t.Fatal("expected an error")
			}
			rendered := err.ToGoError().Error() + " " + err.String() + " " + renderProbeTraceEnv(err)
			if strings.Contains(rendered, secret) {
				t.Fatalf("secret leaked: %s", rendered)
			}
		})
	}

	err := errInvalidURL("https://key:" + secret + "@host/path")
	if strings.Contains(err.ToGoError().Error(), secret) {
		t.Fatalf("errInvalidURL echoed the secret: %s", err.ToGoError().Error())
	}
}

// A malformed URL with the three-part key:secret:token userinfo still
// parses the way it always did.
func TestParseEnvURLStrStillAcceptsTokenForm(t *testing.T) {
	u, ak, sk, token, err := parseEnvURLStr("https://ak:sk123456:tok123456@localhost:9000")
	if err != nil {
		t.Fatal(err)
	}
	if ak != "ak" || sk != "sk123456" || token != "tok123456" || u.Host != "localhost:9000" {
		t.Fatalf("unexpected parse: %s %s %s %s", ak, sk, token, u.Host)
	}
}

// A secret shorter than eight characters is still scrubbed, but only as a
// whole token, so a common substring is never mangled.
func TestSecretRegistryShortSecretsMatchWholeTokens(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("abc", "ab")

	got := scrubKnownSecrets("token=abc, abcdef, (abc) abc\n")
	if strings.Contains(got, "token=abc,") || strings.Contains(got, "(abc)") || !strings.HasSuffix(got, redactedMarker+"\n") {
		t.Fatalf("short secret not scrubbed as a token: %q", got)
	}
	if !strings.Contains(got, "abcdef") {
		t.Fatalf("short secret must not be scrubbed inside a longer word: %q", got)
	}
	if got := scrubKnownSecrets("ab cab"); strings.Contains(got, redactedMarker) {
		t.Fatalf("two-character values must not be treated as secrets: %q", got)
	}
}

// --json error output escapes quotes, backslashes and HTML characters, so the
// registry must match the escaped rendering too.
func TestSecretRegistryScrubsJSONEscapedForms(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	const secret = "tok<en>&\"quoted\"\\back"
	registerSecret(secret)

	encoded, err := json.Marshal(map[string]string{"message": "server said " + secret})
	if err != nil {
		t.Fatal(err)
	}
	got := scrubKnownSecrets(string(encoded))
	if strings.Contains(got, "quoted") || strings.Contains(got, "\\u003cen") || strings.Contains(got, "tok") {
		t.Fatalf("JSON-escaped secret survived: %s", got)
	}
}

// Exact values must be removed before the broad credential-shape sweep. If
// the sweep sees a quote first it can otherwise consume only a prefix and
// leave the rest of a registered secret behind.
func TestScrubSecretsFromOutputRemovesKnownValueBeforeShapeSweep(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)

	const secret = `json"secret-token`
	registerSecret(secret)
	text := `reflected: auth=[AWS4-HMAC-SHA256 Credential=x/20260831/r/s/aws4_request, Signature=abc] token=[` + secret + `]`
	got := scrubSecretsFromOutput(text)
	if strings.Contains(got, "secret-token") || strings.Contains(got, secret) {
		t.Fatalf("known secret was split by the shape sweep: %s", got)
	}
}

func TestAuthorizationSecretValuesCoverEchoableParts(t *testing.T) {
	values := authorizationSecretValues("Basic " + base64.StdEncoding.EncodeToString([]byte("user:hunter2pass")))
	joined := strings.Join(values, "|")
	for _, want := range []string{"user:hunter2pass", "hunter2pass", base64.StdEncoding.EncodeToString([]byte("user:hunter2pass"))} {
		if !strings.Contains(joined, want) {
			t.Errorf("%q missing from %v", want, values)
		}
	}
	values = authorizationSecretValues("AWS4-HMAC-SHA256 Credential=minioadmin/20260831/us-east-1/s3/aws4_request, Signature=deadbeef")
	joined = strings.Join(values, "|")
	for _, want := range []string{"|minioadmin|", "|deadbeef"} {
		if !strings.Contains(joined+"|", want) {
			t.Errorf("%q missing from %v", want, values)
		}
	}
}

func TestRegisterCredentialsJSON(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerCredentialsJSON([]byte(`{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nabcdef\n-----END PRIVATE KEY-----\n","client_email":"x@y"}`))
	if got := scrubKnownSecrets("key: -----BEGIN PRIVATE KEY-----\nabcdef\n-----END PRIVATE KEY-----\n end"); strings.Contains(got, "abcdef") {
		t.Fatalf("private key not registered: %q", got)
	}
}

func TestInvalidAPISignatureErrorDoesNotEchoCredentials(t *testing.T) {
	msg := errInvalidAPISignature("bad", "https://key:envsecretkey123@host").ToGoError().Error()
	if strings.Contains(msg, "envsecretkey123") {
		t.Fatalf("errInvalidAPISignature echoed the secret: %s", msg)
	}
}

// Adjacent repeats share one delimiter; both must go.
func TestSecretRegistryScrubsAdjacentRepeats(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("abc")
	if got := scrubKnownSecrets("abc abc"); got != redactedMarker+" "+redactedMarker {
		t.Fatalf("adjacent repeats: %q", got)
	}
	if got := scrubKnownSecrets("abc,abc;abc"); got != redactedMarker+","+redactedMarker+";"+redactedMarker {
		t.Fatalf("adjacent repeats with punctuation: %q", got)
	}
	registerSecret("longsecretvalue1")
	if got := scrubKnownSecrets("longsecretvalue1longsecretvalue1 x"); got != redactedMarker+" x" {
		t.Fatalf("overlapping long secrets must merge into one marker: %q", got)
	}
}

// Scrubbing JSON must never rewrite a key: a machine reading the document
// still needs its schema even when a secret happens to equal a key name.
func TestScrubJSONOutputKeepsKeys(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("status", "tok<en>&0123456789")

	got, err := scrubJSONOutput(map[string]any{
		"status": "error",
		"error": map[string]any{
			"message": "server said tok<en>&0123456789 and status",
			"list":    []any{"status", 1, true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `"status": "error"`) {
		t.Fatalf("key rewritten: %s", got)
	}
	if strings.Contains(got, "tok") || strings.Contains(got, "u003cen") {
		t.Fatalf("value not scrubbed: %s", got)
	}
	if !strings.Contains(got, `"`+redactedMarker+`",`) {
		t.Fatalf("string leaf inside a list not scrubbed: %s", got)
	}
	if strings.Contains(got, "and status\"") {
		t.Fatalf("whole-token short secret in a value not scrubbed: %s", got)
	}
}

type numericCauseError struct {
	Code   int64
	Ratio  float64
	OK     bool
	Detail string
}

func (numericCauseError) Error() string { return "numeric cause" }

// errorIf and fatal print the --json error document with colorjson, which
// does not recognize encoding/json.Number. Numbers in cause.error must stay
// JSON numbers, exactly, while string leaves are still scrubbed.
func TestScrubbedErrorMessageKeepsNumbers(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerSecret("numericsecret99")

	type causeFields struct {
		Error struct {
			Cause struct {
				Error map[string]any `json:"error"`
			} `json:"cause"`
		} `json:"error"`
	}
	render := func(t *testing.T, cause error) map[string]any {
		t.Helper()
		doc, err := colorjson.MarshalIndent(struct {
			Error errorMessage `json:"error"`
		}{scrubbedErrorMessage("msg", "error", probe.NewError(cause))}, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		var got causeFields
		decoder := json.NewDecoder(bytes.NewReader(doc))
		decoder.UseNumber()
		if err := decoder.Decode(&got); err != nil {
			t.Fatalf("%v:\n%s", err, doc)
		}
		return got.Error.Cause.Error
	}

	fields := render(t, numericCauseError{Code: 1<<53 + 1, Ratio: 0.5, OK: true, Detail: "token numericsecret99"})
	want := map[string]any{
		"Code":   json.Number("9007199254740993"),
		"Ratio":  json.Number("0.5"),
		"OK":     true,
		"Detail": "token " + redactedMarker,
	}
	for key, value := range want {
		if fields[key] != value {
			t.Fatalf("cause.error.%s = %v (%T), want %v (%T)", key, fields[key], fields[key], value, value)
		}
	}

	dial := &url.Error{Op: "Get", URL: "http://127.0.0.1:1/", Err: &net.OpError{
		Op: "dial", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
		Err:  os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}}
	opErr, _ := render(t, dial)["Err"].(map[string]any)
	addr, _ := opErr["Addr"].(map[string]any)
	if addr["Port"] != json.Number("1") {
		t.Fatalf("cause.error.Err.Addr.Port = %#v, want the number 1", addr["Port"])
	}
	errno, _ := opErr["Err"].(map[string]any)
	if _, ok := errno["Err"].(json.Number); !ok {
		t.Fatalf("cause.error.Err.Err.Err = %#v, want an errno number", errno["Err"])
	}
}

func TestRegisterKeyValueSecrets(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	redacted := registerKeyValueSecrets([]string{"server_addr=ldap:389", "lookup_bind_password=bindpass0123", `client_secret="quoted0123"`, "enable=on"})
	want := []string{"server_addr=ldap:389", "lookup_bind_password=" + redactedMarker, "client_secret=" + redactedMarker, "enable=on"}
	if strings.Join(redacted, "|") != strings.Join(want, "|") {
		t.Fatalf("redacted args = %v, want %v", redacted, want)
	}
	for _, secret := range []string{"bindpass0123", "quoted0123"} {
		if got := scrubKnownSecrets("[" + secret + "]"); got != "["+redactedMarker+"]" {
			t.Errorf("%q was not registered: %q", secret, got)
		}
	}
}

// The credential shapes are swept over every error message, so a shape that
// also matches prose would mangle messages this client composes itself.
func TestScrubCredentialTextKeepsProse(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	for _, text := range []string{
		"Invalid configuration for AWS S3 compatible remote tier",
		"cannot be combined with AWS role authentication",
		"access token not found in response",
		"The provided token has expired",
		"The security token included in the request is invalid",
		"Content-MD5 digest mismatch for part 3",
		"Basic auth is disabled",
		"AWS4-HMAC-SHA256 is required for this region",
		"Negotiate authentication is not supported",
		"Token expired",
		"TOKEN EXPIRED",
		"NTLM is deprecated",
		"Invalid endpoint for AWS https://s3.amazonaws.com",
		"AWS us-east-1:GetObject denied",
		"Content digest SHA256:0123abcd mismatch for part 3",
		"?list-type=2&max-keys=1000&prefix=foo&continuation-token=abc0123&key-marker=obj",
	} {
		if got := scrubSecretsFromOutput(text); got != text {
			t.Errorf("scrubSecretsFromOutput(%q) = %q, want it unchanged", text, got)
		}
	}
}

// Tightening the shapes must not let an echoed credential through.
func TestScrubCredentialTextStillRedactsCredentialShapes(t *testing.T) {
	for text, want := range map[string]string{
		"got Bearer eyJhbGciOiJIUzI1NiJ9.payload.signature back": "got Bearer " + redactedMarker + " back",
		"Basic dXNlcjpwYXNz":                                    "Basic " + redactedMarker,
		"Proxy-Authorization: Basic dXNlcjpodW50ZXIy":           "Proxy-Authorization: Basic " + redactedMarker,
		"AWS AKIAIOSFODNN7EXAMPLE:frJIUN8DYpKDtOLCwo//yllqDzg=": "AWS " + redactedMarker,
		"AWS a/b:frJIUN8DYpKDtOLCwo//yllqDzg=":                  "AWS " + redactedMarker,
		"Token 0123456789abcdef":                                "Token " + redactedMarker,
		"Negotiate YIIFmQYGKwYBBQUCoIIFjTCCBYmgJDAi":            "Negotiate " + redactedMarker,
		"invalid bearer eyJhbGciOiJIUzI1NiJ9.payload.sig":       "invalid bearer " + redactedMarker,
		"BASIC dXNlcjpwYXNz":                                    "BASIC " + redactedMarker,
		"AWS4-HMAC-SHA256 Credential=k/20260831/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=ab12": "AWS4-HMAC-SHA256 " + redactedMarker,
		"AWS4-HMAC-SHA256 SECRETVALUE0123 Credential=k/20260831/us-east-1/s3/aws4_request":                     "AWS4-HMAC-SHA256 " + redactedMarker,
		"scope Credential=k/20260831/us-east-1/s3/aws4_request only":                                           "scope Credential=" + redactedMarker + " only",
		"http://h/x?X-Amz-Security-Token=PROBE0123&y=1":                                                        "http://h/x?X-Amz-Security-Token=" + redactedMarker + "&y=1",
	} {
		if got := scrubCredentialText(text); got != want {
			t.Errorf("scrubCredentialText(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestLooksLikeCredentialPayload(t *testing.T) {
	for payload, want := range map[string]bool{
		"auth":                  false,
		"authentication":        false,
		"Authentication":        false,
		"expired":               false,
		"mismatch":              false,
		"dXNlcjpwYXNz":          true,
		"0123456789abcdef":      true,
		"eyJhbGciOiJIUzI1NiJ9.": true,
		"some-long-secret":      true,
		"ABCDEFGHIJKLMNOP":      true,
	} {
		if got := looksLikeCredentialPayload(payload); got != want {
			t.Errorf("looksLikeCredentialPayload(%q) = %v, want %v", payload, got, want)
		}
	}
}

// A trace's raw query has no leading "?", so a credential in the first
// parameter needs the anchor put back before the query shape can see it.
func TestRedactTraceQueryRedactsFirstParameter(t *testing.T) {
	for raw, want := range map[string]string{
		"": "",
		"X-Amz-Security-Token=PROBESESSIONTOKEN0123&X-Amz-Signature=SIG0123&versionId=keep": "X-Amz-Security-Token=" + redactedMarker + "&X-Amz-Signature=" + redactedMarker + "&versionId=keep",
		"token=abc0123&x=1":          "token=" + redactedMarker + "&x=1",
		"AWSAccessKeyId=AKIA0123":    "AWSAccessKeyId=" + redactedMarker,
		"versionId=keep&list-type=2": "versionId=keep&list-type=2",
		"max-keys=1000&key-marker=obj&continuation-token=abc0123&x-amz-security-token=tok0123": "max-keys=1000&key-marker=obj&continuation-token=abc0123&x-amz-security-token=" + redactedMarker,
	} {
		if got := redactTraceQuery(raw, nil); got != want {
			t.Errorf("redactTraceQuery(%q) = %q, want %q", raw, got, want)
		}
	}
}

func shortTraceProbeEvent(sentinel string) madmin.ServiceTraceInfo {
	return madmin.ServiceTraceInfo{
		Trace: madmin.TraceInfo{
			TraceType: madmin.TraceS3,
			NodeName:  "node1",
			FuncName:  "s3.GetObject",
			Time:      time.Unix(100, 0).UTC(),
			Path:      "/bucket/object",
			Error:     "denied for Bearer " + sentinel,
			Message:   "token=" + sentinel,
			Custom:    map[string]string{"note": "Authorization: Bearer " + sentinel},
			HTTP: &madmin.TraceHTTPStats{
				ReqInfo: madmin.TraceRequestInfo{
					Time:     time.Unix(100, 0).UTC(),
					Proto:    "HTTP/1.1",
					Method:   http.MethodGet,
					Path:     "/bucket/object",
					RawQuery: "X-Amz-Security-Token=" + sentinel + "&X-Amz-Signature=" + sentinel + "&versionId=keep-version",
					Headers:  map[string][]string{"X-Amz-Security-Token": {sentinel}, "User-Agent": {"keep-user-agent"}},
					Client:   "10.0.0.1",
				},
				RespInfo: madmin.TraceResponseInfo{
					Time:       time.Unix(101, 0).UTC(),
					StatusCode: http.StatusForbidden,
				},
			},
		},
	}
}

// The default (non-verbose) `admin trace` rendering prints the request's
// query string, error and annotations; it must withhold credentials exactly
// like the verbose rendering, and must not modify the shared event.
func TestShortTraceRedactsQueryErrorAndCustom(t *testing.T) {
	const sentinel = "SHORTTRACESENTINEL0123456789"
	event := shortTraceProbeEvent(sentinel)
	short := shortTrace(event)
	for name, out := range map[string]string{"text": short.String(), "json": short.JSON()} {
		if strings.Contains(out, sentinel) {
			t.Errorf("short trace %s output leaks the sentinel:\n%s", name, out)
		}
		if !strings.Contains(out, "versionId=keep-version") {
			t.Errorf("short trace %s output lost the harmless query parameter:\n%s", name, out)
		}
	}
	if short.Query != "X-Amz-Security-Token="+redactedMarker+"&X-Amz-Signature="+redactedMarker+"&versionId=keep-version" {
		t.Errorf("short trace query = %q", short.Query)
	}
	if !strings.Contains(event.Trace.HTTP.ReqInfo.RawQuery, sentinel) || !strings.Contains(event.Trace.Custom["note"], sentinel) || !strings.Contains(event.Trace.Error, sentinel) {
		t.Errorf("the shared event was modified: %+v", event.Trace)
	}
}

// The verbose rendering must catch a credential in the first query parameter
// and in the event's error, message and custom annotations.
func TestVerboseTraceRedactsLeadingQueryTokenAndAnnotations(t *testing.T) {
	const sentinel = "VERBOSETRACESENTINEL0123456789"
	msg := traceMessage{Status: "success", ServiceTraceInfo: shortTraceProbeEvent(sentinel)}
	msg.Trace.HTTP.ReqInfo.Body = []byte("LDAPPassword=form-field-sample&format=text")
	for name, out := range map[string]string{"text": msg.String(), "json": msg.JSON()} {
		if strings.Contains(out, sentinel) || strings.Contains(out, "form-field-sample") {
			t.Errorf("verbose trace %s output leaks the sentinel:\n%s", name, out)
		}
		if !strings.Contains(out, "versionId=keep-version") || !strings.Contains(out, "keep-user-agent") {
			t.Errorf("verbose trace %s output lost harmless content:\n%s", name, out)
		}
	}
	if !strings.Contains(msg.Trace.HTTP.ReqInfo.RawQuery, sentinel) || !strings.Contains(msg.Trace.Custom["note"], sentinel) {
		t.Errorf("the shared event was modified: %+v", msg.Trace)
	}
}

// "auth_token=off" and "client_secret=true" carry no secret; registering
// them would redact every later "off" and "true".
func TestRegisterSecretIgnoresPlaceholders(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	registerKeyValueSecrets([]string{"auth_token=off", "client_secret=true", `token="none"`, "password=Enabled"})
	registerSecret("default", "OFF", "unset")
	const text = "turn it off; is it true? none by default; OFF and unset stay; Enabled too"
	if got := scrubKnownSecrets(text); got != text {
		t.Errorf("placeholders were registered as secrets: %q", got)
	}
}

// admin config set values embed credentials the key name does not announce.
func TestRegisterKeyValueSecretsCoversEmbeddedCredentials(t *testing.T) {
	resetSecretRegistryForTest()
	t.Cleanup(resetSecretRegistryForTest)
	redacted := registerKeyValueSecrets([]string{
		"notify_postgres:1",
		"connection_string=host=db user=u password=pgSecret0123 dbname=x",
		"notify_amqp:1",
		"url=amqp://user:amqpSecret0123@host:5672",
		"endpoint=https://h/hook?token=hookToken0123",
		"dsn_string=user:mysqlSecret0123@tcp(db:3306)/db",
		"queue_dir=/var/queue",
		"broker=amqps://svc:p%40ss%3Aw0rd@broker.example:5671/vhost",
		"connection_string=host=db password='sp ace0123' sslmode=disable",
		"connection_string=host=db user=u password=password sslmode=disable",
		"connection_string=host=db password=a;b,c&d0123 dbname=x",
		"conn=Server=x;Password=Str0ngP4ss0123;Database=z",
	})
	joined := strings.Join(redacted, " ")
	for _, secret := range []string{"pgSecret0123", "amqpSecret0123", "hookToken0123", "p%40ss%3Aw0rd", "p@ss:w0rd", "sp ace0123", "a;b,c&d0123", "Str0ngP4ss0123"} {
		if strings.Contains(joined, secret) {
			t.Errorf("redacted arguments still carry %q: %s", secret, joined)
		}
		if got := scrubKnownSecrets("[" + secret + "]"); got != "["+redactedMarker+"]" {
			t.Errorf("%q was not registered: %q", secret, got)
		}
	}
	for _, keep := range []string{"notify_postgres:1", "host=db user=u password=" + redactedMarker + " dbname=x", "amqp://user:" + redactedMarker + "@host:5672", "https://h/hook?token=" + redactedMarker, "queue_dir=/var/queue", "amqps://svc:" + redactedMarker + "@broker.example:5671/vhost", "password='" + redactedMarker + "'", "password=password sslmode=disable", "host=db password=" + redactedMarker + " dbname=x"} {
		if !strings.Contains(joined, keep) {
			t.Errorf("redacted arguments lost %q: %s", keep, joined)
		}
	}
	// A DSN whose password sits in a form neither rule recognizes is at least
	// still reported as given, without breaking anything else.
	if !strings.Contains(joined, "dsn_string=user:mysqlSecret0123@tcp(db:3306)/db") {
		t.Errorf("unrecognized DSN form was altered: %s", joined)
	}
	// The documentation's own placeholder must not poison later output.
	if got := scrubKnownSecrets("invalid password for user u"); got != "invalid password for user u" {
		t.Errorf("the literal word password was registered: %q", got)
	}
}

// A doubled space after the scheme must not register the payload with a
// leading space it is never echoed with.
func TestAuthorizationSecretValuesTrimPayloadSpaces(t *testing.T) {
	found := false
	for _, value := range authorizationSecretValues("Bearer  probeTokenValue0123") {
		if value == "probeTokenValue0123" {
			found = true
		}
	}
	if !found {
		t.Errorf("payload after a doubled space was not registered: %v", authorizationSecretValues("Bearer  probeTokenValue0123"))
	}
}

// `admin trace` prints header maps the server supplies for other clients'
// requests. Every secret header class must be redacted in both renderings,
// ordinary headers must stay visible, and the event itself must not be
// modified - it is shared between the human and JSON paths.
func TestAdminTraceRedactsServerSuppliedHeaders(t *testing.T) {
	const sentinel = "TRACESENTINEL0123456789"
	reqHeaders := http.Header{
		"Host":                 {"silo.example.com"},
		"Authorization":        {"AWS4-HMAC-SHA256 Credential=" + sentinel + "/20260831/us-east-1/s3/aws4_request, Signature=" + sentinel},
		"X-Amz-Security-Token": {sentinel},
		"X-Amz-Server-Side-Encryption-Customer-Key": {sentinel},
		"Cookie":     {"sid=" + sentinel, "other=" + sentinel},
		"X-Api-Key":  {sentinel},
		"User-Agent": {"keep-user-agent"},
	}
	respHeaders := http.Header{
		"Set-Cookie":   {"sid=" + sentinel},
		"Location":     {"https://user:" + sentinel + "@host/x?X-Amz-Signature=" + sentinel},
		"Content-Type": {"application/xml"},
	}
	msg := traceMessage{
		Status: "success",
		ServiceTraceInfo: madmin.ServiceTraceInfo{
			Trace: madmin.TraceInfo{
				TraceType: madmin.TraceS3,
				NodeName:  "node1",
				FuncName:  "s3.GetObject",
				Time:      time.Unix(100, 0).UTC(),
				Path:      "/bucket/object",
				HTTP: &madmin.TraceHTTPStats{
					ReqInfo: madmin.TraceRequestInfo{
						Time:     time.Unix(100, 0).UTC(),
						Proto:    "HTTP/1.1",
						Method:   http.MethodGet,
						Path:     "/bucket/object",
						RawQuery: "X-Amz-Signature=" + sentinel + "&versionId=keep-version",
						Headers:  reqHeaders,
						Body:     []byte("Authorization: Bearer " + sentinel),
						Client:   "10.0.0.1",
					},
					RespInfo: madmin.TraceResponseInfo{
						Time:       time.Unix(101, 0).UTC(),
						Headers:    respHeaders,
						Body:       []byte("<Error>token " + sentinel + "</Error>"),
						StatusCode: http.StatusForbidden,
					},
				},
			},
		},
	}

	for name, rendered := range map[string]string{"json": msg.JSON(), "human": msg.String()} {
		if strings.Contains(rendered, sentinel) {
			t.Errorf("%s trace output leaked a server-supplied secret:\n%s", name, rendered)
		}
		for _, keep := range []string{"keep-user-agent", "application/xml", "keep-version", "silo.example.com"} {
			if !strings.Contains(rendered, keep) {
				t.Errorf("%s trace output lost an ordinary field %q:\n%s", name, keep, rendered)
			}
		}
	}

	// The event maps are shared with the other rendering and must be intact.
	if got := reqHeaders.Get("Authorization"); !strings.Contains(got, sentinel) {
		t.Fatalf("request header map was mutated: %q", got)
	}
	if got := len(reqHeaders.Values("Cookie")); got != 2 {
		t.Fatalf("request header map lost values: %d", got)
	}
	if _, ok := reqHeaders["Host"]; !ok {
		t.Fatal("Host was deleted from the source event map")
	}
	if got := respHeaders.Get("Set-Cookie"); !strings.Contains(got, sentinel) {
		t.Fatalf("response header map was mutated: %q", got)
	}
}

func TestRedactHeaderMapHandlesEveryValueAndCopies(t *testing.T) {
	source := map[string][]string{
		"Authorization": {"", "Bearer secretvalue0123"},
		"X-Auth-Token":  {"first0123", "second0123"},
		"Accept":        {"*/*"},
	}
	got := redactHeaderMap(source)
	if got["Authorization"][0] != "" || got["Authorization"][1] != "Bearer "+redactedMarker {
		t.Fatalf("Authorization values: %v", got["Authorization"])
	}
	if len(got["X-Auth-Token"]) != 1 || got["X-Auth-Token"][0] != redactedMarker {
		t.Fatalf("token values: %v", got["X-Auth-Token"])
	}
	if got["Accept"][0] != "*/*" {
		t.Fatalf("ordinary header changed: %v", got["Accept"])
	}
	if source["Authorization"][1] != "Bearer secretvalue0123" || source["X-Auth-Token"][1] != "second0123" {
		t.Fatal("source map was mutated")
	}
	if redactHeaderMap(nil) != nil {
		t.Fatal("nil map should stay nil")
	}
}

func TestAdminTraceScrubsKnownQuotedSecretBeforeShapeSweep(t *testing.T) {
	const secret = `json"admin-trace-secret`
	msg := traceMessage{
		Status: "success",
		ServiceTraceInfo: madmin.ServiceTraceInfo{Trace: madmin.TraceInfo{
			TraceType: madmin.TraceS3,
			NodeName:  "node1",
			FuncName:  "s3.GetObject",
			Time:      time.Unix(100, 0).UTC(),
			Path:      "/bucket/object",
			HTTP: &madmin.TraceHTTPStats{
				ReqInfo: madmin.TraceRequestInfo{
					Time:    time.Unix(100, 0).UTC(),
					Proto:   "HTTP/1.1",
					Method:  http.MethodGet,
					Path:    "/bucket/object",
					Headers: http.Header{"X-Auth-Token": {secret}},
					Body:    []byte("AWS4-HMAC-SHA256 Credential=x/20260831/r/s/aws4_request, Signature=abc token=[" + secret + "]"),
				},
				RespInfo: madmin.TraceResponseInfo{Time: time.Unix(101, 0).UTC(), StatusCode: http.StatusForbidden},
			},
		}},
	}
	for name, rendered := range map[string]string{"human": msg.String(), "json": msg.JSON()} {
		if strings.Contains(rendered, "admin-trace-secret") || strings.Contains(rendered, secret) {
			t.Fatalf("%s trace leaked suffix of a known quoted secret:\n%s", name, rendered)
		}
	}
}

// renderProbeTraceEnv flattens the annotations Trace() records, which is what
// --debug prints alongside the message.
func renderProbeTraceEnv(err *probe.Error) string {
	var out strings.Builder
	for _, point := range err.CallTrace {
		for key, values := range point.Env {
			out.WriteString(key)
			out.WriteString("=")
			out.WriteString(strings.Join(values, ","))
			out.WriteString(" ")
		}
	}
	return out.String()
}

// A malformed SSE-C key is still key material: the user is one typo away from
// having pasted the real one, and the error reaches the terminal and CI logs
// whether or not --debug is set.
func TestParseSSEKeyDoesNotEchoClientKeyMaterial(t *testing.T) {
	for name, spec := range map[string]string{
		"undecodable":  "mysilo/bucket=not!valid!base64!or!hex!key!material!!",
		"wrong length": "mysilo/bucket=c2hvcnRrZXk",
	} {
		t.Run(name, func(t *testing.T) {
			material := spec[strings.LastIndex(spec, "=")+1:]
			_, _, _, err := parseSSEKey(spec, sseC)
			if err == nil {
				t.Fatalf("expected %s key to be rejected", name)
			}
			rendered := err.String() + " " + err.ToGoError().Error() + " " + renderProbeTraceEnv(err)
			if strings.Contains(rendered, material) {
				t.Fatalf("SSE-C key material leaked into the error: %s", rendered)
			}
			if !strings.Contains(rendered, "mysilo/bucket") {
				t.Fatalf("alias and prefix should survive so the error stays actionable: %s", rendered)
			}
		})
	}
}

// A KMS key name identifies a key the server holds; it is not a secret, and
// hiding it would leave the user with no way to spot their typo.
func TestParseSSEKeyKeepsKMSKeyName(t *testing.T) {
	_, _, _, err := parseSSEKey("mysilo/bucket=bad key name", sseKMS)
	if err == nil {
		t.Fatal("expected a malformed KMS key name to be rejected")
	}
	if !strings.Contains(err.String(), "bad key name") {
		t.Fatalf("KMS key name should stay in the message: %s", err.String())
	}
}

func TestRedactSSEKeySpec(t *testing.T) {
	const material = "MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE"
	for name, spec := range map[string]string{
		"plain":              "mysilo/bucket=" + material,
		"padded key":         "mysilo/bucket=" + material + "=",
		"prefix contains eq": "mysilo/bucket/a=b=" + material,
	} {
		t.Run(name, func(t *testing.T) {
			got := redactSSEKeySpec(spec, sseC)
			if strings.Contains(got, material) {
				t.Fatalf("key material survived redaction: %q", got)
			}
			if !strings.HasSuffix(got, redactedMarker) {
				t.Fatalf("redaction marker missing: %q", got)
			}
			if !strings.HasPrefix(got, "mysilo/bucket") {
				t.Fatalf("alias and prefix should survive: %q", got)
			}
		})
	}

	const spec = "mysilo/bucket=" + material
	if got := redactSSEKeySpec(spec, sseKMS); got != spec {
		t.Fatalf("KMS spec should be untouched: %q", got)
	}
	// With no "=" there is no way to tell a prefix from a key, and the common
	// mistake is passing the bare key: withhold the whole string.
	if got := redactSSEKeySpec(material, sseC); got != redactedMarker {
		t.Fatalf("a spec with no separator must be withheld entirely: %q", got)
	}
	if got := redactSSEKeySpec("mysilo/bucket", sseC); got != redactedMarker {
		t.Fatalf("a spec with no separator must be withheld entirely: %q", got)
	}
	// "mysilo/bucket=" and a bare padded key "MzJi...=" have the same shape, so
	// neither can keep its leading segment.
	if got := redactSSEKeySpec("mysilo/bucket=", sseC); got != redactedMarker {
		t.Fatalf("a spec with nothing after the separator must be withheld: %q", got)
	}
	if got := redactSSEKeySpec(material+"=", sseC); got != redactedMarker {
		t.Fatalf("a bare padded key must be withheld: %q", got)
	}
}

// The likely mistake is `--enc-c "$KEY"` instead of `--enc-c alias/prefix=$KEY`.
// The parser rejects it either way; it must not print the key while doing so.
func TestParseSSEKeyDoesNotEchoAKeyPassedWithoutAPrefix(t *testing.T) {
	for name, spec := range map[string]string{
		"bare key":        "MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE",
		"bare padded key": "MzJieXRlc2xvbmdzZWNyZXRrZXltdXN0YmVnaXZlbjE=",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := parseSSEKey(spec, sseC)
			if err == nil {
				t.Fatal("expected a prefix-less SSE-C spec to be rejected")
			}
			rendered := err.String() + " " + err.ToGoError().Error() + " " + renderProbeTraceEnv(err)
			if strings.Contains(rendered, strings.TrimSuffix(spec, "=")) {
				t.Fatalf("key material leaked into the error: %s", rendered)
			}
		})
	}
}

func TestRedactURLDiscardsFragmentsAndMalformedQuery(t *testing.T) {
	for _, query := range []string{"safe=x&bad=%zz", "safe=x;bad=y", "safe=x"} {
		u := url.URL{Scheme: "https", Host: "example.test", RawQuery: query, Fragment: "fragment-value"}
		redactURL(&u)
		if u.Fragment != "" || (query != "safe=x" && u.RawQuery != redactedMarker) || (query == "safe=x" && u.RawQuery != query) {
			t.Fatalf("unexpected URL %s", &u)
		}
	}
}
