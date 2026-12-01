//go:build darwin || linux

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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The ready file means the server has received the operation under test.
// Deliver keys as PTY input and signals directly to the CLI process.
const perfInterruptDriver = `
import os, pty, select, signal, subprocess, sys, time
mode, key, ready = sys.argv[1:4]
master, slave = pty.openpty() if mode == "tty" else (None, None)
p = subprocess.Popen(sys.argv[4:], stdin=slave if slave is not None else subprocess.DEVNULL,
                     stdout=slave if slave is not None else subprocess.DEVNULL,
                     stderr=slave if slave is not None else subprocess.DEVNULL, start_new_session=True)
if slave is not None: os.close(slave)
out = bytearray()
sent = False
try:
    until = time.monotonic() + 15
    while p.poll() is None and time.monotonic() < until:
        if master is not None and select.select([master], [], [], .03)[0]:
            try: out.extend(os.read(master, 65536))
            except OSError: pass
        else: time.sleep(.01)
        if not sent and os.path.exists(ready):
            if key in ("SIGINT","SIGTERM"): p.send_signal(getattr(signal,key))
            else: os.write(master, {"q":b"q","esc":b"\x1b","ctrl-c":b"\x03"}[key])
            sent = True
    if p.poll() is None or not sent:
        raise Exception("CLI did not process interrupt: "+repr(out[-500:]))
    print(p.returncode)
finally:
    if p.poll() is None: p.kill()
    p.wait()
    if master is not None: os.close(master)
`

func TestPerfInterruptCLI(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3 PTY support")
	}
	for _, tc := range []struct {
		mode, key, block string
		client           bool
		code             int
	}{
		{"tty", "q", "/net", false, 130},
		{"tty", "esc", "/drive", false, 130},
		{"tty", "ctrl-c", "/net", false, 130},
		{"tty", "q", "/sts", false, 130},
		{"tty", "esc", "/sts", true, 130},
		{"tty", "q", "/client/devnull", true, 130},
		{"tty", "SIGINT", "/net", false, 130},
		{"tty", "SIGTERM", "/net", false, 143},
		{"pipe", "SIGINT", "/net", false, 130},
		{"pipe", "SIGTERM", "/net", false, 143},
	} {
		t.Run(tc.mode+tc.key+tc.block+fmt.Sprint(tc.client), func(t *testing.T) {
			dir := t.TempDir()
			ready := filepath.Join(dir, "ready")
			var unexpected atomic.Int64
			disconnected := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, perfBase)
				switch {
				case path == tc.block:
					if tc.block != "/client/devnull" {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
						t.Error(err)
					}
					if tc.block == "/client/devnull" {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					select {
					case <-r.Context().Done():
						disconnected <- struct{}{}
					case <-time.After(20 * time.Second):
					}
				case tc.block == "/drive" && path == "/net":
					fmt.Fprint(w, goodNet)
				default:
					unexpected.Add(1)
					w.WriteHeader(403)
				}
			}))
			defer server.Close()
			env := []string{"TERM=xterm"}
			args := []string{"support", "perf"}
			if tc.client {
				args = append(args, "client")
			}
			args = append(args, "b4", "--no-color")
			if tc.block == "/client/devnull" {
				args = append(args, "--limit-upload", "1KiB")
			}
			if tc.block == "/sts" {
				token := filepath.Join(dir, "token")
				if err := os.WriteFile(token, []byte("private-token"), 0o600); err != nil {
					t.Fatal(err)
				}
				env = append(env, "MC_STS_ENDPOINT_b4="+server.URL+"/sts", "MC_WEB_IDENTITY_TOKEN_FILE_b4="+token)
			}
			cmd := cliCommand(t, server.URL, env, args...)
			driverArgs := append([]string{"-c", perfInterruptDriver, tc.mode, tc.key, ready, cmd.Path}, cmd.Args[1:]...)
			driver := exec.CommandContext(t.Context(), python, driverArgs...)
			driver.Env, driver.Dir = cmd.Env, dir
			output, err := driver.CombinedOutput()
			if err != nil || strings.TrimSpace(string(output)) != fmt.Sprint(tc.code) {
				t.Fatalf("driver: %v, %s", err, output)
			}
			select {
			case <-disconnected:
			case <-time.After(2 * time.Second):
				t.Fatal("operation stayed connected")
			}
			zips, err := filepath.Glob(filepath.Join(dir, "*.zip"))
			if err != nil || len(zips) != 0 || unexpected.Load() != 0 {
				t.Fatalf("after interrupt: %v, requests=%d", zips, unexpected.Load())
			}
		})
	}
}
