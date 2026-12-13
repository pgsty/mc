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
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

func TestMirrorWatchObjectOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := make(chan URLs, 8)
		pm := newParallelManager(results, 6)
		pm.maxMem = 0
		for range 6 {
			pm.addWorker()
		}
		job := &mirrorJob{parallel: pm}
		var mu sync.Mutex
		var started []string
		var stopped []string
		check := func(want ...string) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(started, want) {
				t.Fatalf("started %q, want %q", started, want)
			}
		}
		push := func(path, label string, block chan struct{}) {
			job.queueWatchObject(ClientURL{Type: objectStorage, Path: path}, false, func() URLs {
				mu.Lock()
				started = append(started, label)
				mu.Unlock()
				if block != nil {
					<-block
				}
				mu.Lock()
				stopped = append(stopped, label)
				mu.Unlock()
				// The next task must run even when a predecessor returns an error.
				if label == "delete" {
					return URLs{Error: errInvalidArgument()}
				}
				return URLs{}
			}, 0)
		}
		first, second := make(chan struct{}), make(chan struct{})
		const key = "/bucket/dir/key"
		push(key, "put", first)
		check("put")
		push(key, "delete", second)
		push(key, "recreate", nil)
		push("/bucket/dir%2Fkey", "other", nil)
		check("put", "other")
		close(first)
		check("put", "other", "delete")
		push(key, "copy", nil)
		check("put", "other", "delete")
		close(second)
		check("put", "other", "delete", "recreate", "copy")
		if !slices.Equal(stopped, []string{"other", "put", "delete", "recreate", "copy"}) {
			t.Fatalf("completed %q", stopped)
		}
		job.watchTails.Range(func(k, _ any) bool { t.Errorf("completed key retained: %v", k); return true })
		push(key, "later", nil)
		check("put", "other", "delete", "recreate", "copy", "later")
		pm.stopAndWait()
		if len(results) != 6 {
			t.Fatalf("result count %d", len(results))
		}
	})
}

func TestMirrorWatchObjectBarrier(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		local, lock, barrier bool
	}{
		{"remote", false, false, false},
		{"local", true, false, true},
		{"lock", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm := newParallelManager(make(chan URLs, 1), 1)
			pm.maxMem = 0
			pm.addWorker()
			job := &mirrorJob{parallel: pm}
			target := ClientURL{Type: objectStorage, Path: "/bucket/key"}
			if tc.local {
				target.Type = fileSystem
			}
			var exclusive bool
			job.queueWatchObject(target, tc.lock, func() URLs {
				// The manager holds the full barrier for the duration of this
				// task only when even an independent reader cannot proceed.
				exclusive = !pm.barrierSync.TryRLock()
				if !exclusive {
					pm.barrierSync.RUnlock()
				}
				return URLs{}
			}, 0)
			pm.stopAndWait()
			if exclusive != tc.barrier {
				t.Fatalf("exclusive = %v, want %v", exclusive, tc.barrier)
			}
		})
	}
}
