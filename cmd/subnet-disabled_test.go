// Copyright (c) 2015-2025 MinIO, Inc.
// Copyright (c) 2025-2026 PGSTY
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
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/minio/cli"
)

// The Silo fork ships permanently offline: no code path may contact MinIO
// SUBNET. These tests pin the fork-level guarantees so upstream merges
// cannot silently re-enable connectivity.

func TestSubnetServicesDisabled(t *testing.T) {
	if subnetServicesEnabled() {
		t.Fatal("subnetServicesEnabled() = true; the Silo fork must ship with SUBNET permanently disabled")
	}
}

func TestSubnetDisabledCommandsReturnExitError(t *testing.T) {
	tests := []struct {
		name   string
		action func(*cli.Context) error
		args   []string
	}{
		{name: "license register", action: mainLicenseRegister, args: []string{"mysilo"}},
		{name: "license update renew", action: mainLicenseUpdate, args: []string{"mysilo"}},
		{name: "support upload", action: mainSupportUpload, args: []string{"mysilo", "diag.gz"}},
		{name: "support proxy set", action: mainSupportProxySet, args: []string{"mysilo", "http://127.0.0.1:8080"}},
		{name: "support callhome enable", action: mainCallhome, args: []string{"enable", "mysilo"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			set := flag.NewFlagSet(tc.name, flag.ContinueOnError)
			if err := set.Parse(tc.args); err != nil {
				t.Fatalf("parse args: %v", err)
			}
			ctx := cli.NewContext(cli.NewApp(), set, nil)
			err := tc.action(ctx)
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			exitErr, ok := err.(cli.ExitCoder)
			if !ok {
				t.Fatalf("%s returned %T, want cli.ExitCoder", tc.name, err)
			}
			if exitErr.ExitCode() != globalErrorExitStatus {
				t.Fatalf("%s exit code = %d, want %d", tc.name, exitErr.ExitCode(), globalErrorExitStatus)
			}
		})
	}

	var msg disabledUpdateMessage
	if err := json.Unmarshal([]byte((disabledUpdateMessage{
		Status:  "error",
		Message: subnetDisabledMessage,
	}).JSON()), &msg); err != nil {
		t.Fatalf("disabled SUBNET JSON is invalid: %v", err)
	}
	if msg.Status != "error" || msg.Message != subnetDisabledMessage {
		t.Fatalf("disabled SUBNET JSON = %#v", msg)
	}
}

func TestFreshConfigHasNoThirdPartyDemoAlias(t *testing.T) {
	cfg := newMcConfig()

	if _, ok := cfg.Aliases["play"]; ok {
		t.Fatal(`fresh config contains a "play" alias; new configurations must not point at MinIO's demo cluster`)
	}
	for _, alias := range []string{"local", "s3", "gcs"} {
		if _, ok := cfg.Aliases[alias]; !ok {
			t.Fatalf("fresh config is missing the default %q alias", alias)
		}
	}
	for alias, cfgV10 := range cfg.Aliases {
		if strings.Contains(cfgV10.URL, "min.io") {
			t.Fatalf("fresh config alias %q points at %s; MinIO-operated endpoints are not allowed in new configs", alias, cfgV10.URL)
		}
	}
}

func TestAGPLMessageHasNoCommercialPitch(t *testing.T) {
	msg := getAGPLMessage()
	for _, needle := range []string{"min.io", "commercial", "subscription"} {
		if strings.Contains(strings.ToLower(msg), needle) {
			t.Fatalf("getAGPLMessage() contains %q; commercial upsell text must not appear: %q", needle, msg)
		}
	}
}

func TestOfflineAPIKeyScrubbingCLI(t *testing.T) {
	const fixture = "local-fixture-value"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := httputil.DumpRequest(r, true)
		if err != nil || bytes.Contains(request, []byte(fixture)) || r.URL.Path != perfBase+"/drive" {
			t.Error("unexpected request or compatibility value on wire")
		}
		fmt.Fprintf(w, `{"endpoint":"node","string":"disk failure %s"}`, fixture)
	}))
	defer server.Close()
	for _, viaEnv := range []bool{false, true} {
		args := []string{"--json", "support", "perf", "drive", "b4", "--debug"}
		var env []string
		if viaEnv {
			env = []string{"_MC_SUBNET_API_KEY=" + fixture}
		} else {
			args = append(args, "--api-key", fixture)
		}
		r := runCLI(t, server.URL, env, args...)
		if r.exitCode != 1 || bytes.Contains(r.stdout, []byte(fixture)) || bytes.Contains(r.stderr, []byte(fixture)) {
			t.Fatalf("compatibility key scrubbing failed (environment=%t)", viaEnv)
		}
		if docs := perfDocuments(t, r.stdout); len(docs) != 1 || !strings.Contains(docs[0].Error, "disk failure "+redactedMarker) {
			t.Fatal("missing redacted drive diagnostic")
		}
	}
}
