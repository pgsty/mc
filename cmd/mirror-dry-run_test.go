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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/minio/minio-go/v7/pkg/notification"
)

func TestMirrorDryRun(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	newFile, oldFile := filepath.Join(src, "new"), filepath.Join(dst, "old")
	if err := os.WriteFile(newFile, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldFile, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--dry-run", "--fake"} {
		t.Run(flag, func(t *testing.T) {
			r := runCLI(t, "", nil, "--json", "mirror", flag, "--overwrite", "--remove", src, dst)
			if r.exitCode != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
			if data, err := os.ReadFile(oldFile); err != nil || string(data) != "keep me" {
				t.Fatalf("old file changed: %q, %v", data, err)
			}
			if entries, err := os.ReadDir(dst); err != nil || len(entries) != 1 {
				t.Fatalf("destination changed: %v, %v", entries, err)
			}
			checkMirrorDryRun(t, r.stdout, filepath.ToSlash(newFile), filepath.ToSlash(filepath.Join(dst, "new")), filepath.ToSlash(oldFile))
		})
	}

	t.Run("summary", func(t *testing.T) {
		r := runCLI(t, "", nil, "--json", "mirror", "--summary", "--dry-run", "--remove", src, dst)
		var stat accountStat
		if r.exitCode != 0 || json.Unmarshal(r.stdout, &stat) != nil || stat.Status != "success" || !stat.DryRun || stat.Total != 5 || stat.Transferred != 0 {
			t.Fatalf("expected only the dry-run summary, got exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
		}
	})

	t.Run("text", func(t *testing.T) {
		r := runCLI(t, "", nil, "--no-color", "mirror", "--dry-run", "--remove", src, dst)
		for _, want := range []string{"DRYRUN: Copying", "DRYRUN: Removing", "Planned"} {
			if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(want)) {
				t.Fatalf("missing %q: exit=%d %s %s", want, r.exitCode, r.stdout, r.stderr)
			}
		}
	})
}

func checkMirrorDryRun(t *testing.T, out []byte, source, target, removed string) {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("expected two actions and a summary, got %s", out)
	}
	var stat accountStat
	if err := json.Unmarshal(lines[2], &stat); err != nil || stat.Status != "success" || !stat.DryRun || stat.Total != 5 || stat.Transferred != 0 || stat.Speed != 0 {
		t.Errorf("expected five planned bytes and no transfer, got %s", lines[2])
	}
	actions := make(map[string]mirrorMessage)
	for _, line := range lines[:2] {
		var msg mirrorMessage
		if err := json.Unmarshal(line, &msg); err != nil || msg.Status != "success" || !msg.DryRun || msg.TotalSize != 5 {
			t.Fatalf("unexpected preview: %s", line)
		}
		actions[msg.Action] = msg
	}
	if msg := actions["copy"]; msg.Source != source || msg.Target != target || msg.Size != 5 || msg.TotalCount != 1 {
		t.Errorf("unexpected copy preview: %s", out)
	}
	if msg := actions["remove"]; msg.Source != "" || msg.Target != removed || msg.EventType != notification.ObjectRemovedDelete || msg.TotalCount != 2 {
		t.Errorf("unexpected remove preview: %s", out)
	}
}

func TestMirrorDryRunRemote(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/source/":
		case r.Method == http.MethodHead && r.URL.Path == "/source/old//item":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			key := "new//item"
			if r.URL.Path == "/target/" {
				key = "old//item"
			}
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key><Size>5</Size></Contents>"+
				"<Contents><Key>unchanged</Key><Size>12</Size></Contents></ListBucketResult>")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--dry-run", "--overwrite", "--remove", "b4/source/", "b4/target/")
	if r.exitCode != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	checkMirrorDryRun(t, r.stdout, "b4/source/new//item", "b4/target/new//item", "b4/target/old//item")
}

func TestMirrorDryRunWatch(t *testing.T) {
	job := &mirrorJob{opts: mirrorOptions{isFake: true, isWatch: true, isOverwrite: true}, statusCh: make(chan URLs, 2)}
	job.initStatus()
	const when = "2026-12-01T00:00:00Z"
	u := URLs{
		SourceAlias:   "src",
		SourceContent: &ClientContent{URL: *newClientURL("https://src.test/bucket/item"), Size: 5},
		TargetAlias:   "dst",
		TargetContent: &ClientContent{URL: *newClientURL("https://dst.test/bucket/item")},
	}
	out := captureCommandJSON(t, func() {
		job.statusCh <- job.doMirrorWatch(t.Context(), nil, u, EventInfo{Time: when, Type: notification.ObjectCreatedPut})
		u.SourceContent = nil
		job.statusCh <- job.doRemove(t.Context(), u, EventInfo{Time: when, Type: notification.ObjectRemovedDeleteMarkerCreated}, "item")
		close(job.statusCh)
		if job.monitorMirrorStatus(func() {}) {
			t.Fatal("dry-run watch failed")
		}
	})
	dec := json.NewDecoder(bytes.NewBufferString(out))
	for _, want := range []struct {
		action string
		event  notification.EventType
	}{
		{"copy", notification.ObjectCreatedPut},
		{"remove", notification.ObjectRemovedDeleteMarkerCreated},
	} {
		var msg mirrorMessage
		if err := dec.Decode(&msg); err != nil || !msg.DryRun || msg.Action != want.action || msg.EventTime != when || msg.EventType != want.event || msg.Target != "dst/bucket/item" {
			t.Fatalf("unexpected watch %s: %s", want.action, out)
		}
	}
	var stat accountStat
	if err := dec.Decode(&stat); err != nil || stat.Total != 5 || stat.Transferred != 0 || !stat.DryRun {
		t.Fatalf("unexpected watch summary: %s", out)
	}
}

func TestMirrorDryRunFailureSummary(t *testing.T) {
	// A nonempty directory marker cannot be copied to a local directory.
	server := mirrorObjectServer(t, []string{"bad/", "new"})
	dst := t.TempDir()
	r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", "--dry-run", "--summary", "--skip-errors", "b4/bucket", dst)
	lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
	var stat accountStat
	if r.exitCode != 1 || len(lines) != 2 || !bytes.Contains(lines[0], []byte(`"status":"error"`)) ||
		json.Unmarshal(lines[1], &stat) != nil || stat.Status != "failure" || !stat.DryRun || stat.Total != int64(len("remote-new")) || stat.Transferred != 0 {
		t.Fatalf("expected error and failed dry-run summary: exit=%d %s %s", r.exitCode, r.stdout, r.stderr)
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
		t.Fatalf("destination changed: %v, %v", entries, err)
	}
}

func TestMirrorDryRunRespectsOverwrite(t *testing.T) {
	// A target-only entry sorts before the new copy. Without --remove it
	// must not even increment the copy's cumulative operation count.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/source/":
		case r.Method == http.MethodHead && r.URL.Path == "/target/new":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
			if r.URL.Path == "/source/" {
				_, _ = io.WriteString(w, `<ListBucketResult>
					<Contents><Key>changed</Key><Size>5</Size></Contents>
					<Contents><Key>metadata</Key><Size>1</Size></Contents>
					<Contents><Key>new</Key><Size>3</Size></Contents>
				</ListBucketResult>`)
			} else {
				_, _ = io.WriteString(w, `<ListBucketResult>
					<Contents><Key>backup</Key><Size>7</Size></Contents>
					<Contents><Key>changed</Key><Size>2</Size></Contents>
					<Contents><Key>metadata</Key><Size>1</Size></Contents>
				</ListBucketResult>`)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, flag := range []string{"--dry-run", "--fake"} {
		r := runCLI(t, server.URL, []string{"MC_REGION=us-east-1"}, "--json", "mirror", flag, "--attr", "owner=new", "b4/source/", "b4/target/")
		lines := bytes.Split(bytes.TrimSpace(r.stdout), []byte("\n"))
		var stat accountStat
		if r.exitCode != 0 || json.Unmarshal(lines[len(lines)-1], &stat) != nil || !stat.DryRun || stat.Total != 3 || stat.Transferred != 0 {
			t.Fatalf("%s: exit=%d stdout=%s stderr=%s", flag, r.exitCode, r.stdout, r.stderr)
		}
		var actions, skipped int
		for _, line := range lines[:len(lines)-1] {
			if bytes.Contains(line, []byte("Overwrite not allowed")) {
				skipped++
				continue
			}
			var msg mirrorMessage
			if json.Unmarshal(line, &msg) != nil || msg.Action != "copy" || msg.Target != "b4/target/new" || msg.TotalCount != 1 || msg.TotalSize != 3 {
				t.Fatalf("unexpected action: %s", line)
			}
			actions++
		}
		if actions != 1 || skipped != 2 {
			t.Fatalf("expected one copy and two overwrite diagnostics: %s", r.stdout)
		}
	}
}
