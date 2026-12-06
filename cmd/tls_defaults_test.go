// Copyright (c) 2026 Pigsty
// SPDX-License-Identifier: AGPL-3.0-or-later

package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClientTLSKeyExchangeDefaults(t *testing.T) {
	for _, debug := range []string{"tlsmlkem=0", "tlsmlkem=1"} {
		t.Run(debug, func(t *testing.T) {
			t.Setenv("GODEBUG", debug)
			hellos := make(chan []tls.CurveID, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok")
			}))
			server.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				select {
				case hellos <- slices.Clone(hello.SupportedCurves):
				default:
				}
				return nil, nil
			}}
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			previousRoots := globalRootCAs
			globalRootCAs = roots
			t.Cleanup(func() { globalRootCAs = previousRoots })
			config := &Config{HostURL: server.URL}
			config.initTransport()
			aliasTransport := &http.Transport{DialTLSContext: newCustomDialTLSContext(&tls.Config{RootCAs: roots})}
			defer aliasTransport.CloseIdleConnections()
			for name, transport := range map[string]http.RoundTripper{
				"S3-and-admin": config.Transport,
				"alias-dialer": aliasTransport,
			} {
				t.Run(name, func(t *testing.T) {
					client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
					req, err := http.NewRequest(http.MethodGet, server.URL, nil)
					if err != nil {
						t.Fatal(err)
					}
					// The S3 transport is wrapped; close this connection explicitly.
					req.Close = true
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					if resp.StatusCode != http.StatusOK || len(resp.TLS.VerifiedChains) == 0 {
						t.Fatalf("status %d, verified chains %d", resp.StatusCode, len(resp.TLS.VerifiedChains))
					}
					curves := <-hellos
					if got, want := slices.Contains(curves, tls.X25519MLKEM768), debug == "tlsmlkem=1"; got != want {
						t.Errorf("ML-KEM offered = %v, want %v; curves %v", got, want, curves)
					}
				})
			}
		})
	}
}

func TestEndpointTLSWithProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer origin.Close()
	addr := origin.Listener.Addr().String()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != addr {
			http.Error(w, "unexpected CONNECT", http.StatusBadRequest)
			return
		}
		upstream, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := rw.Flush(); err != nil {
			return
		}
		done := make(chan struct{})
		go func() { _, _ = io.Copy(upstream, rw); _ = upstream.Close(); close(done) }()
		_, _ = io.Copy(conn, upstream)
		_ = conn.Close()
		<-done
	}))
	defer proxy.Close()
	secureProxy := httptest.NewTLSServer(proxy.Config.Handler)
	defer secureProxy.Close()
	for _, tc := range []struct {
		name, proxyURL           string
		trust, insecure, success bool
	}{
		{"custom CA through CONNECT", proxy.URL, true, false, true},
		{"untrusted origin through CONNECT", proxy.URL, false, false, false},
		{"insecure origin through CONNECT", proxy.URL, false, true, true},
		{"untrusted TLS proxy", secureProxy.URL, false, true, false},
		{"trusted TLS proxy", secureProxy.URL, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{HostURL: origin.URL, Insecure: tc.insecure}
			settings := snapshotTransport(cfg, true).clone()
			settings.rootCAs = x509.NewCertPool()
			if tc.trust {
				settings.rootCAs.AddCert(origin.Certificate())
				settings.rootCAs.AddCert(secureProxy.Certificate())
			}
			endpoint, err := url.Parse(tc.proxyURL)
			if err != nil {
				t.Fatal(err)
			}
			settings.proxy = func(*url.URL) (*url.URL, error) { return endpoint, nil }
			client := &http.Client{Transport: cfg.buildBaseTransport(settings), Timeout: 3 * time.Second}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Close = true
			resp, err := client.Do(req)
			if resp != nil {
				defer resp.Body.Close()
			}
			if (err == nil) != tc.success {
				t.Fatalf("TLS result: %v", err)
			}
			if !tc.success {
				var unknown x509.UnknownAuthorityError
				if !errors.As(err, &unknown) {
					t.Fatalf("expected trust error: %v", err)
				}
			}
		})
	}
}

func TestEndpointTLSResolverAndReadDeadline(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	host := net.JoinHostPort("example.com", port)
	cfg := &Config{HostURL: "https://" + host, ConnReadDeadline: 150 * time.Millisecond}
	settings := snapshotTransport(cfg, true).clone()
	settings.proxy = func(*url.URL) (*url.URL, error) { return nil, nil }
	settings.rootCAs = x509.NewCertPool()
	settings.rootCAs.AddCert(server.Certificate())
	settings.resolvers = map[string]netip.Addr{host: netip.MustParseAddr("127.0.0.1")}
	client := http.Client{Transport: cfg.buildBaseTransport(settings), Timeout: 4 * time.Second}
	resp, err := client.Get(cfg.HostURL)
	if resp != nil {
		resp.Body.Close()
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() || strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("expected connection read deadline after verified TLS: %v", err)
	}
}

func TestAliasPeerTrustIsLocal(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	roots := x509.NewCertPool()
	previous := globalRootCAs
	globalRootCAs = roots
	t.Cleanup(func() { globalRootCAs = previous })
	for _, custom := range []bool{false, true} {
		config := &Config{HostURL: server.URL}
		if custom {
			config.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		}
		configurePeerCertificate(config, server.Certificate())
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Close = true
		resp, err := config.Transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || len(resp.TLS.VerifiedChains) == 0 {
			t.Fatalf("custom=%t, status=%s, chains=%d", custom, resp.Status, len(resp.TLS.VerifiedChains))
		}
		if !roots.Equal(x509.NewCertPool()) {
			t.Fatal("peer trust escaped its alias")
		}
	}
}
