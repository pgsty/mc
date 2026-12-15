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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/pgsty/silo-pkg/v3/console"
)

const cliHelperEnv = "MC_TEST_CLI_HELPER"

type cliResult struct {
	stdout   []byte
	stderr   []byte
	exitCode int
}

// TestCLIHelperProcess is re-executed as an isolated child process by cliCommand
// and runCLI so CLI tests exercise the real Main entry point and exit codes.
func TestCLIHelperProcess(_ *testing.T) {
	if os.Getenv(cliHelperEnv) != "1" {
		return
	}
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 {
		console.Fatalln("CLI test helper is missing --")
	}
	args := append([]string{"mcli"}, os.Args[separator+1:]...)
	if err := Main(args); err != nil {
		console.Fatalln(err)
	}
	os.Exit(0)
}

func cliEnv(configDir, endpoint string, extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+5+len(extra))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upperKey := strings.ToUpper(key)
		if strings.HasPrefix(upperKey, "MC_") || upperKey == "NO_PROXY" {
			continue
		}
		env = append(env, entry)
	}
	// Each CLI invocation starts a new process. Skip the race detector's
	// one-second exit delay in helpers only, unless the caller configured it.
	if _, ok := os.LookupEnv("GORACE"); !ok {
		env = append(env, "GORACE=atexit_sleep_ms=0")
	}
	env = append(env,
		cliHelperEnv+"=1",
		"MC_CONFIG_DIR="+configDir,
		"NO_PROXY=127.0.0.1,localhost",
	)
	if endpoint != "" {
		host := strings.TrimPrefix(endpoint, "http://")
		env = append(env, "MC_HOST_b4=http://access:secret@"+host)
	}
	return append(env, extra...)
}

func cliCommand(t *testing.T, endpoint string, extraEnv []string, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	if err = os.WriteFile(filepath.Join(configDir, globalMCConfigFile), []byte("{\"version\":\"10\",\"aliases\":{}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(configDir, globalSharedURLsDataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	helperArgs := append([]string{"-test.run=^TestCLIHelperProcess$", "--"}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, executable, helperArgs...)
	// Keep config migration and User-Agent behavior identical on every platform.
	command.Args[0] = "mcli"
	command.Env = cliEnv(configDir, endpoint, extraEnv...)
	return command
}

func cliExitCode(t *testing.T, command *exec.Cmd) int {
	t.Helper()
	err := command.Run()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("running CLI test helper: %v", err)
	}
	return exitErr.ExitCode()
}

func runCLI(t *testing.T, endpoint string, extraEnv []string, args ...string) cliResult {
	t.Helper()
	command := cliCommand(t, endpoint, extraEnv, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	exitCode := cliExitCode(t, command)
	return cliResult{
		stdout:   stdout.Bytes(),
		stderr:   stderr.Bytes(),
		exitCode: exitCode,
	}
}

func newTestAdminClient(t *testing.T, endpoint string) *madmin.AdminClient {
	t.Helper()
	client, err := madmin.NewWithOptions(strings.TrimPrefix(endpoint, "http://"), &madmin.Options{
		Creds: credentials.NewStaticV4("access", "secret", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestCommandLocalConfigDirectory(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dirFlag := range []string{"-C", "--config-dir"} {
		good := t.TempDir()
		r := runCLI(t, "", []string{"MC_CONFIG_DIR=" + bad}, "alias", "list", dirFlag, good)
		if r.exitCode != 0 {
			t.Fatalf("%s: exit=%d %s %s", dirFlag, r.exitCode, r.stdout, r.stderr)
		}
		if _, err := os.Stat(filepath.Join(good, globalMCConfigFile)); err != nil {
			t.Fatal(err)
		}
	}
}
