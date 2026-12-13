//go:build darwin || linux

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
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMirrorListenInterrupted(t *testing.T) {
	for _, job := range []struct {
		name, mode, target string
		probe              bool
	}{
		{"watch", "--watch", "b5/backup/", false},
		{"active", "--active-active", "b5/backup/", false},
		{"probe", "--active-active", "b4/backup/", true},
	} {
		for _, tc := range []struct {
			signal syscall.Signal
			exit   int
		}{
			{syscall.SIGINT, globalCancelExitStatus},
			{syscall.SIGTERM, globalTerminatExitStatus},
		} {
			t.Run(job.name+"/"+tc.signal.String(), func(t *testing.T) {
				started := make(chan struct{}, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					expected := r.Method == http.MethodGet && r.URL.Query().Has("events")
					if job.probe {
						expected = r.Method == http.MethodHead && r.Header.Get("X-Silo-Mirror-Write") == "probe"
					}
					if !expected {
						t.Errorf("unexpected %s %s before subscription", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusForbidden)
						return
					}
					select {
					case started <- struct{}{}:
					case <-r.Context().Done():
						return
					}
					<-r.Context().Done()
				}))
				defer server.Close()

				env := []string{"MC_REGION=us-east-1", "MC_HOST_b5=http://access:secret@" + strings.TrimPrefix(server.URL, "http://")}
				cmd := cliCommand(t, server.URL, env, "--json", "mirror", job.mode, "b4/archive/", job.target)
				var output bytes.Buffer
				cmd.Stdout, cmd.Stderr = &output, &output
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				defer func() { _ = cmd.Process.Kill() }()
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("exited before preflight: %v: %s", err, output.String())
				case <-time.After(15 * time.Second):
					t.Fatal("no preflight request")
				}
				if err := cmd.Process.Signal(tc.signal); err != nil {
					t.Fatal(err)
				}
				select {
				case <-done:
					if code := cmd.ProcessState.ExitCode(); code != tc.exit || strings.Contains(output.String(), `"error"`) {
						t.Fatalf("exit %d want %d without a spurious startup error: %s", code, tc.exit, output.String())
					}
				case <-time.After(10 * time.Second):
					t.Fatal("mirror did not stop")
				}
			})
		}
	}
}
