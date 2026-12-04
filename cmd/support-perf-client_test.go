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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type perfRoundTrip func(*http.Request) (*http.Response, error)

func (f perfRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type perfTrackedBody struct {
	io.ReadCloser
	closed bool
}

func (b *perfTrackedBody) Close() error { b.closed = true; return b.ReadCloser.Close() }

func perfTestSession(t *testing.T, tr http.RoundTripper, sources ...credentials.Provider) *perfSession {
	t.Helper()
	p := &perfIdentity{providers: sources}
	c := credentials.New(p)
	a, err := madmin.NewWithOptions("perf.local", &madmin.Options{Creds: c, Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	return &perfSession{admin: a, creds: c, identity: p}
}

func TestPerfClientPhases(t *testing.T) {
	t.Cleanup(resetSecretRegistryForTest)
	for _, tc := range []struct {
		name           string
		upload, timing int
		extra, problem string
	}{
		{"natural EOF", 200, 200, `{"dur":5200000000}`, ""},
		{"early acknowledgement", 200, 200, "{}", ""},
		{"zero bytes", 200, 0, "", "without sending data"},
		{"transport error", 0, 0, "", "broken upload"},
		{"forbidden", 403, 0, "", "denied"},
		{"too large", 413, 0, "", "denied"},
		{"service unavailable", 503, 0, "", "denied"},
		{"redirect", 307, 0, "", "307"},
		{"upload timeout", 0, 0, "", "deadline"},
		{"timing timeout", 200, 0, "", "deadline"},
		{"timing forbidden", 200, 403, "denied", "403"},
		{"error object", 200, 200, `{"Code":"AccessDenied"}`, "AccessDenied"},
		{"invalid JSON", 200, 200, "{", "unexpected"},
		{"trailing data", 200, 200, "{}{}", "invalid"},
		{"null object", 200, 200, "null", "timing object"},
		{"null duration", 200, 200, `{"dur":null}`, "invalid server wait"},
		{"negative", 200, 200, `{"dur":-1}`, "invalid server wait"},
		{"adjusted zero", 200, 200, `{"dur":20000000}`, "positive"},
		{"oversized timing", 200, 200, strings.Repeat(" ", 1<<20) + "{}", "exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var paths []string
				var bodies []*perfTrackedBody
				var uploadBody io.Reader
				tr := perfRoundTrip(func(req *http.Request) (*http.Response, error) {
					paths = append(paths, req.URL.Path)
					header := make(http.Header)
					status := tc.upload
					data := "denied"
					switch req.URL.Path {
					case perfBase + "/client/devnull":
						uploadBody = req.Body
						if req.Method != "POST" || req.GetBody != nil || req.ContentLength != -1 || req.Header.Get("X-Amz-Content-Sha256") != "UNSIGNED-PAYLOAD" || !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=temporary/") || req.Header.Get("X-Amz-Security-Token") != "sessiontoken" {
							t.Fatal("incorrect upload signing/body")
						}
						if tc.name == "upload timeout" {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						if status == 0 {
							return nil, errors.New("broken upload")
						}
						if status == 307 {
							header.Set("Location", "/elsewhere")
						}
						if status == 200 && tc.name != "zero bytes" {
							if _, err := io.CopyN(io.Discard, req.Body, 8192); err != nil {
								t.Fatal(err)
							}
							if tc.name == "natural EOF" {
								time.Sleep(5 * time.Second)
								if _, err := req.Body.Read(make([]byte, 64)); err != io.EOF {
									t.Fatalf("window ended with %v", err)
								}
								time.Sleep(1200 * time.Millisecond)
							} else {
								time.Sleep(20 * time.Millisecond)
							}
						}
					case perfBase + "/client/devnull/extratime":
						status, data = tc.timing, tc.extra
						if status == 0 {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
					default:
						t.Fatal("unexpected request", req.URL)
					}
					body := &perfTrackedBody{ReadCloser: io.NopCloser(strings.NewReader(data))}
					bodies = append(bodies, body)
					return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Body: body, Header: header, Request: req}, nil
				})
				s := perfTestSession(t, tr, &credentials.Static{Value: credentials.Value{AccessKeyID: "temporary", SecretAccessKey: "secretkey", SessionToken: "sessiontoken", SignerType: credentials.SignatureV2}})
				result := s.collect(t.Context(), perfTest{kind: ClientPerfTest, duration: time.Second}, false, nil)
				if (result.Err == "") != (tc.problem == "") || !strings.Contains(result.Err, tc.problem) {
					t.Fatalf("unexpected result %+v", result)
				}
				if tc.problem == "" {
					if result.ClientResult == nil || result.ClientResult.BytesSend != 8192 {
						t.Fatalf("bad count %+v", result.ClientResult)
					}
					if tc.name == "natural EOF" && result.ClientResult.TimeSpent != int64(time.Second) {
						t.Fatalf("ack time %v", result.ClientResult)
					}
				} else if result.ClientResult != nil {
					t.Fatal("throughput on failure")
				}
				want := 1
				if tc.upload == 200 && tc.name != "zero bytes" {
					want = 2
				}
				if len(paths) != want {
					t.Fatalf("requests %v", paths)
				}
				if _, err := uploadBody.Read(make([]byte, 64)); err != io.EOF {
					t.Fatalf("upload still active: %v", err)
				}
				for _, b := range bodies {
					if !b.closed {
						t.Fatal("response body still open")
					}
				}
			})
		})
	}
}

func perfWebIdentityXML(access, secret, token string, expires time.Time) string {
	return fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, access, secret, token, expires.Format(time.RFC3339))
}

func TestPerfCredentialFallbackCLI(t *testing.T) {
	for _, tc := range []struct {
		problem     string
		status      int
		missingFile bool
	}{
		{"credential request returned HTTP 403", 403, false}, {"credential request returned HTTP 500", 500, false}, {"missing a signing key", 200, false}, {"unable to read web identity token", 0, true},
	} {
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fallback=%v", tc.problem, fallback), func(t *testing.T) {
				var uploads, timings atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/sts":
						w.WriteHeader(tc.status)
						if tc.status != 200 {
							fmt.Fprint(w, "reflected-private-id-token")
						} else {
							fmt.Fprint(w, perfWebIdentityXML("only-one-key", "", "token", time.Now().Add(time.Hour)))
						}
					case perfBase + "/client/devnull":
						uploads.Add(1)
						if !strings.Contains(r.Header.Get("Authorization"), "Credential=access/") {
							t.Error("wrong fallback identity")
						}
						_, _ = io.CopyN(io.Discard, r.Body, 4096)
					case perfBase + "/client/devnull/extratime":
						timings.Add(1)
						fmt.Fprint(w, "{}")
					default:
						t.Error("unexpected path", r.URL)
					}
				}))
				defer server.Close()
				token := filepath.Join(t.TempDir(), "token")
				if !tc.missingFile {
					if err := os.WriteFile(token, []byte("reflected-private-id-token"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				env := []string{"MC_STS_ENDPOINT_b4=" + server.URL + "/sts", "MC_WEB_IDENTITY_TOKEN_FILE_b4=" + token}
				if !fallback {
					env = append(env, "MC_HOST_b4="+server.URL)
				}
				r := runCLI(t, server.URL, env, "support", "perf", "client", "b4", "--json", "--debug")
				if bytes.Contains(r.stderr, []byte("reflected-private-id-token")) || bytes.Contains(r.stdout, []byte("reflected-private-id-token")) {
					t.Fatal("credential trace leaked token")
				}
				if fallback {
					if r.exitCode != 0 || uploads.Load() != 1 || timings.Load() != 1 {
						t.Fatalf("%d %s %s", r.exitCode, r.stdout, r.stderr)
					}
				} else if r.exitCode != 1 || uploads.Load() != 0 || timings.Load() != 0 || !bytes.Contains(r.stdout, []byte(tc.problem)) {
					t.Fatalf("%d %s %s", r.exitCode, r.stdout, r.stderr)
				}
			})
		}
	}
}

func TestPerfRefreshUsesPhaseContext(t *testing.T) {
	t.Cleanup(resetSecretRegistryForTest)
	for _, phase := range []string{"timing success", "timing deadline", "metadata deadline"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var lookups, adminRequests int
				sts := perfRoundTrip(func(r *http.Request) (*http.Response, error) {
					lookups++
					exp := time.Now().Add(time.Hour)
					if lookups == 1 {
						exp = time.Now().Add(-time.Second)
					} else if phase != "timing success" {
						deadline, ok := r.Context().Deadline()
						if !ok || time.Until(deadline) != perfPhaseGrace {
							t.Fatal("refresh lacks phase deadline")
						}
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					body := fmt.Sprintf(`{"AccessKeyId":"temporary","SecretAccessKey":"secret","Token":"token%d","Expiration":%q}`, lookups, exp.Format(time.RFC3339))
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				iam := &configuredIAM{source: credentialSource{mode: "container", endpoint: "http://sts.local"}, client: &http.Client{Transport: sts}}
				s := perfTestSession(t, perfRoundTrip(func(r *http.Request) (*http.Response, error) {
					adminRequests++
					token := fmt.Sprintf("token%d", adminRequests)
					if r.Header.Get("X-Amz-Security-Token") != token {
						t.Fatal("stale session token")
					}
					if adminRequests == 1 {
						_, _ = io.CopyN(io.Discard, r.Body, 256)
						time.Sleep(time.Second)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				}), iam)
				if phase == "metadata deadline" {
					if _, _, err := s.upload(t.Context(), time.Second); err != nil {
						t.Fatal(err)
					}
					_, err := s.clusterInfo(t.Context(), "b4")
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("metadata returned %v", err)
					}
				} else {
					r := s.collect(t.Context(), perfTest{kind: ClientPerfTest, duration: time.Second}, false, nil)
					if (r.Err == "") != (phase == "timing success") {
						t.Fatalf("timing result %+v", r)
					}
				}
				want := 1
				if phase == "timing success" {
					want = 2
				}
				if lookups != 2 || adminRequests != want {
					t.Fatalf("%d lookups, %d admin requests", lookups, adminRequests)
				}
			})
		})
	}
}

func TestPerfClientUserAgentCLI(t *testing.T) {
	var mu sync.Mutex
	var agents []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.UserAgent())
		mu.Unlock()
		if !strings.Contains(r.UserAgent(), " mcli/"+ReleaseTag) {
			http.Error(w, "client identification required", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case perfBase + "/client/devnull":
			_, _ = io.CopyN(io.Discard, r.Body, 4096)
		case perfBase + "/client/devnull/extratime":
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected phase %s", r.URL.Path)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, nil, "--json", "support", "perf", "client", "b4")
	mu.Lock()
	defer mu.Unlock()
	if r.exitCode != 0 || len(agents) != 2 {
		t.Fatalf("exit %d, received %d phases", r.exitCode, len(agents))
	}
	if upload, timing := agents[0], agents[1]; upload != timing {
		t.Fatalf("upload User-Agent %q differs from madmin %q", upload, timing)
	}
}
