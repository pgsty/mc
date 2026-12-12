// Copyright (c) 2022 MinIO, Inc.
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

package ilm

import (
	"bytes"
	"encoding/xml"
	"slices"
	"testing"

	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

func TestILMTags(t *testing.T) {
	tests := []struct {
		rule     lifecycle.Rule
		expected string
	}{
		{
			rule: lifecycle.Rule{
				ID: "one-tag",
				RuleFilter: lifecycle.Filter{
					Tag: lifecycle.Tag{
						Key:   "key1",
						Value: "val1",
					},
				},
			},
			expected: "key1=val1",
		},
		{
			rule: lifecycle.Rule{
				ID: "many-tags",
				RuleFilter: lifecycle.Filter{
					And: lifecycle.And{
						Tags: []lifecycle.Tag{
							{
								Key:   "key1",
								Value: "val1",
							},
							{
								Key:   "key2",
								Value: "val2",
							},
							{
								Key:   "key3",
								Value: "val3",
							},
						},
					},
				},
			},
			expected: "key1=val1&key2=val2&key3=val3",
		},
	}
	for i, test := range tests {
		if got := getTags(test.rule); got != test.expected {
			t.Fatalf("%d: Expected %s but got %s", i+1, test.expected, got)
		}
	}
}

func TestILMTableSizeFilters(t *testing.T) {
	rule := lifecycle.Rule{
		ID: "bounded", Status: "Enabled",
		RuleFilter: lifecycle.Filter{And: lifecycle.And{
			Prefix: "batch/", Tags: []lifecycle.Tag{{Key: "x", Value: "y"}},
			ObjectSizeGreaterThan: 1 << 20, ObjectSizeLessThan: 4 << 20,
		}},
		Expiration:                  lifecycle.Expiration{Days: 25},
		NoncurrentVersionExpiration: lifecycle.NoncurrentVersionExpiration{NoncurrentDays: 14, NewerNoncurrentVersions: 3},
		Transition:                  lifecycle.Transition{Days: 10, StorageClass: "COOL"},
		NoncurrentVersionTransition: lifecycle.NoncurrentVersionTransition{NoncurrentDays: 5, StorageClass: "COLD"},
	}
	cfg := &lifecycle.Configuration{Rules: []lifecycle.Rule{
		{ID: "plain", Expiration: lifecycle.Expiration{Days: 20}},
		rule,
		{ID: "lower", RuleFilter: lifecycle.Filter{ObjectSizeGreaterThan: 1025}, Expiration: lifecycle.Expiration{Days: 30}},
		{ID: "upper", RuleFilter: lifecycle.Filter{ObjectSizeLessThan: 4097}, Expiration: lifecycle.Expiration{Days: 40}},
	}}
	before, err := xml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tables := ToTables(cfg)
	if len(tables) != 4 {
		t.Fatalf("expected all four action tables, got %d", len(tables))
	}
	for i, tbl := range tables {
		headers, rows := tbl.ColumnHeaders(), tbl.Rows()
		if len(headers) != 7 || headers[4] != "Size (B)" || len(rows) != tbl.Len() {
			t.Fatalf("%s: headers=%v rows=%v", tbl.Title(), headers, rows)
		}
		for _, row := range rows {
			if len(row) != len(headers) {
				t.Fatalf("%s: row %v does not match headers %v", tbl.Title(), row, headers)
			}
		}
		if i == 0 {
			if len(rows) != 4 || rows[0][4] != "-" || rows[2][4] != ">1025" || rows[3][4] != "<4097" {
				t.Fatalf("unexpected scalar filters: %v", rows)
			}
			rows = rows[1:2]
		}
		want := []any{"bounded", "Enabled", "batch/", "x=y", ">1048576, <4194304"}
		want = append(want, [][]any{{25, false}, {14, 3}, {10, "COOL"}, {5, "COLD"}}[i]...)
		if len(rows) != 1 || !slices.Equal(rows[0], want) {
			t.Errorf("%s: got %v, want %v", tbl.Title(), rows, want)
		}
	}
	after, err := xml.Marshal(cfg)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rendering changed rules: %v\n%s\n%s", err, before, after)
	}

	// An action with no size constraints keeps its original columns.
	cfg.Rules = cfg.Rules[:1]
	plain := ToTables(cfg)[0]
	if len(plain.ColumnHeaders()) != 6 || !slices.Equal(plain.Rows()[0], []any{"plain", "", "-", "-", 20, false}) {
		t.Fatalf("unexpected unconstrained table: %v %v", plain.ColumnHeaders(), plain.Rows())
	}
}
