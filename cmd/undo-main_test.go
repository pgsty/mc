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
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	undoHeld          = "<Version><Key>mixed/a</Key><VersionId>held</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-03T00:00:00Z</LastModified></Version>"
	undoMarker        = "<DeleteMarker><Key>mixed/a</Key><VersionId>marker</VersionId><LastModified>2026-11-02T00:00:00Z</LastModified></DeleteMarker>"
	undoOld           = "<Version><Key>mixed/a</Key><VersionId>old</VersionId><LastModified>2026-11-01T00:00:00Z</LastModified></Version>"
	undoFree          = "<Version><Key>mixed/z</Key><VersionId>free</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-03T00:00:00Z</LastModified></Version>"
	undoDenied        = "<Error><Key>mixed/a</Key><VersionId>held</VersionId><Code>InvalidRequest</Code><Message>WORM protected</Message></Error>"
	undoDeletedMarker = "<Deleted><Key>mixed/a</Key><VersionId>marker</VersionId></Deleted>"
	undoDeletedOld    = "<Deleted><Key>mixed/a</Key><VersionId>old</VersionId></Deleted>"
)

type undoBatch struct {
	key   string
	ids   []string
	reply string
}

func runUndoCLI(t *testing.T, listing string, batches []undoBatch, args ...string) cliResult {
	t.Helper()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("versioning"):
			io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
		case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
			if r.URL.Query().Get("delimiter") != "" {
				t.Errorf("version actions must list actual object keys: %s", r.URL)
			}
			fmt.Fprintf(w, "<ListVersionsResult>%s</ListVersionsResult>", listing)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			i := int(posts.Add(1)) - 1
			if i >= len(batches) {
				t.Error("unexpected removal")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var request struct {
				Keys []string `xml:"Object>Key"`
				IDs  []string `xml:"Object>VersionId"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			want := batches[i]
			if !slices.Equal(request.IDs, want.ids) || len(request.Keys) != len(want.ids) {
				t.Errorf("unexpected delete %+v, want %v", request, want.ids)
			}
			for _, key := range request.Keys {
				if key != want.key {
					t.Errorf("deleting %q, want %q", key, want.key)
				}
			}
			fmt.Fprintf(w, "<DeleteResult>%s</DeleteResult>", want.reply)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	result := runCLI(t, server.URL, []string{"MC_REGION=us-east-1", "MC_NO_COLOR=1"}, args...)
	if int(posts.Load()) != len(batches) {
		t.Errorf("got %d removal requests, want %d", posts.Load(), len(batches))
	}
	return result
}

func TestUndoResultsCLI(t *testing.T) {
	for _, tc := range []struct {
		name, listing string
		batches       []undoBatch
		args          []string
		exit          int
		want          []string
	}{
		{
			"denied-then-success", undoHeld + undoFree,
			[]undoBatch{
				{"mixed/a", []string{"held"}, undoDenied},
				{"mixed/z", []string{"free"}, "<Deleted><Key>mixed/z</Key><VersionId>free</VersionId></Deleted>"},
			},
			[]string{"-r", "--force", "b4/bucket/mixed/"},
			1,
			[]string{"error", "success z free"},
		},
		{
			// The SDK emits successes first. SILO reports a removed marker by VersionId alone.
			"mixed-versions", undoHeld + undoMarker + undoOld,
			[]undoBatch{{"mixed/a", []string{"held", "marker", "old"}, undoDenied + undoDeletedOld + undoDeletedMarker}},
			[]string{"--last", "3", "b4/bucket/mixed/a"},
			1,
			[]string{"success a old", "success a marker delete", "error"},
		},
		{
			"marker-id", undoMarker + undoOld,
			[]undoBatch{{"mixed/a", []string{"marker"}, "<Deleted><Key>mixed/a</Key><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>marker</DeleteMarkerVersionId></Deleted>"}},
			[]string{"b4/bucket/mixed/a"},
			0,
			[]string{"success a marker delete"},
		},
		{
			"dry-run", undoMarker + undoOld, nil,
			[]string{"--dry-run", "--last", "2", "b4/bucket/mixed/a"},
			0,
			[]string{"success a marker delete preview", "success a old preview"},
		},
		{
			"exact slash key", strings.ReplaceAll(undoOld, "mixed/a", "mixed/a/") + strings.ReplaceAll(undoFree, "mixed/z", "mixed/a/child"), nil,
			[]string{"--dry-run", "b4/bucket/mixed/a/"},
			0,
			[]string{"success a/ old preview"},
		},
		{
			"slash delete marker", strings.ReplaceAll(undoMarker, "mixed/a", "mixed/a/"),
			[]undoBatch{{"mixed/a/", []string{"marker"}, strings.ReplaceAll(undoDeletedMarker, "mixed/a", "mixed/a/")}},
			[]string{"b4/bucket/mixed/a/"},
			0,
			[]string{"success a/ marker delete"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runUndoCLI(t, tc.listing, tc.batches, append([]string{"--json", "undo"}, tc.args...)...)
			var got []string
			dec := json.NewDecoder(bytes.NewReader(r.stdout))
			for dec.More() {
				var row struct {
					Status, Key, VersionID, URL string
					IsDeleteMarker, DryRun      bool
					Error                       json.RawMessage
				}
				if err := dec.Decode(&row); err != nil {
					t.Fatal(err)
				}
				if row.Status == "error" {
					if !bytes.Contains(row.Error, []byte("WORM protected")) {
						t.Errorf("missing rejection: %s", row.Error)
					}
					got = append(got, row.Status)
					continue
				}
				if !strings.HasSuffix(row.URL, "/bucket/mixed/"+row.Key) {
					t.Errorf("wrong receipt URL %q", row.URL)
				}
				msg := row.Status + " " + row.Key + " " + row.VersionID
				if row.IsDeleteMarker {
					msg += " delete"
				}
				if row.DryRun {
					msg += " preview"
				}
				got = append(got, msg)
			}
			if r.exitCode != tc.exit || !slices.Equal(got, tc.want) {
				t.Fatalf("exit=%d reports=%v, want %d %v; stdout=%s stderr=%s", r.exitCode, got, tc.exit, tc.want, r.stdout, r.stderr)
			}
		})
	}
}

func TestUndoUnconfirmedCLI(t *testing.T) {
	for name, reply := range map[string]string{
		"missing":        "",
		"skipped-by-sdk": "<Error><Key>mixed/a</Key><VersionId>old</VersionId><Code>NoSuchVersion</Code></Error>",
		"wrong-key":      "<Deleted><Key>mixed/z</Key><VersionId>old</VersionId></Deleted>",
		"wrong-version":  undoDeletedMarker,
		"no-version":     "<Deleted><Key>mixed/a</Key></Deleted>",
	} {
		t.Run(name, func(t *testing.T) {
			r := runUndoCLI(t, undoOld, []undoBatch{{"mixed/a", []string{"old"}, reply}}, "--json", "undo", "b4/bucket/mixed/a")
			if r.exitCode != 1 || bytes.Contains(r.stdout, []byte("success")) || !bytes.Contains(r.stdout, []byte(`"error"`)) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
			}
		})
	}
}

func TestUndoMissingVersionCLI(t *testing.T) {
	const target = "b4/bucket/mixed/a"
	// A versionless DELETE would create a new marker instead of undoing a PUT.
	listing := strings.Replace(undoOld, "<VersionId>old</VersionId>", "", 1)
	for _, args := range [][]string{{target}, {"--dry-run", target}} {
		r := runUndoCLI(t, listing, nil, append([]string{"--json", "undo"}, args...)...)
		if r.exitCode != 1 || !bytes.Contains(r.stdout, []byte("missing version ID")) || bytes.Contains(r.stdout, []byte(`"success"`)) {
			t.Fatalf("%v: exit=%d stdout=%s stderr=%s", args, r.exitCode, r.stdout, r.stderr)
		}
	}

	batches := []undoBatch{{"mixed/a", []string{"marker", "old"}, undoDeletedOld}}
	r := runUndoCLI(t, undoMarker+undoOld, batches, "--json", "undo", "--last", "2", target)
	if r.exitCode != 1 || bytes.Count(r.stdout, []byte(`"success"`)) != 1 ||
		!bytes.Contains(r.stdout, []byte(`"versionId":"old"`)) || !bytes.Contains(r.stdout, []byte("versionId=marker")) {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestUndoSlashPrefixCLI(t *testing.T) {
	child := strings.ReplaceAll(undoFree, "mixed/z", "mixed/a/child")
	listing := strings.ReplaceAll(undoOld, "mixed/a", "mixed/a/") + child
	r := runUndoCLI(t, listing, nil, "--json", "undo", "--recursive", "--force", "--dry-run", "b4/bucket/mixed/a/")
	if r.exitCode != 0 || !bytes.Contains(r.stdout, []byte(`"key":"a/"`)) || !bytes.Contains(r.stdout, []byte(`"key":"child"`)) {
		t.Fatalf("exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	r = runUndoCLI(t, child, nil, "--json", "undo", "b4/bucket/mixed/a/")
	if r.exitCode != 1 || bytes.Contains(r.stdout, []byte(`"status":"success"`)) {
		t.Fatalf("child matched exact key: exit=%d stdout=%s stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}

func TestUndoTextCLI(t *testing.T) {
	batches := []undoBatch{{"mixed/a", []string{"marker", "old"}, undoDeletedMarker + undoDeletedOld}}
	const target = "b4/bucket/mixed/a"
	r := runUndoCLI(t, undoMarker+undoOld, batches, "undo", "--last", "2", target)
	if r.exitCode != 0 || string(r.stdout) != "✓ Last delete of `a` is reverted.\n✓ Last upload of `a` (vid=old) is reverted.\n" {
		t.Errorf("exit=%d stdout=%q stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
	r = runUndoCLI(t, undoMarker+undoOld, nil, "undo", "--dry-run", "--last", "2", target)
	if r.exitCode != 0 || bytes.Count(r.stdout, []byte("DRYRUN")) != 2 || bytes.Contains(r.stdout, []byte("is reverted")) || bytes.Contains(r.stdout, []byte("✓")) {
		t.Errorf("preview exit=%d stdout=%q stderr=%s", r.exitCode, r.stdout, r.stderr)
	}
}
