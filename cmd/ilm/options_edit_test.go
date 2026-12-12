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

package ilm

import (
	"encoding/xml"
	"reflect"
	"testing"

	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

func TestApplyRuleFieldsFilter(t *testing.T) {
	temp := lifecycle.Tag{Key: "class", Value: "temp"}
	raw := lifecycle.Tag{Key: "a=b", Value: "x&y=z"}
	tests := []struct {
		name         string
		legacyPrefix string
		filter       lifecycle.Filter
		edit         LifecycleOptions
		want         lifecycle.Filter
	}{
		{
			name:   "add tag to prefix",
			filter: lifecycle.Filter{Prefix: "staging/"},
			edit:   LifecycleOptions{Tags: strPtr("class=temp")},
			want:   lifecycle.Filter{And: lifecycle.And{Prefix: "staging/", Tags: []lifecycle.Tag{temp}}},
		},
		{
			name:         "add tag to legacy prefix",
			legacyPrefix: "staging/",
			edit:         LifecycleOptions{Tags: strPtr("class=temp")},
			want:         lifecycle.Filter{And: lifecycle.And{Prefix: "staging/", Tags: []lifecycle.Tag{temp}}},
		},
		{
			name:   "add prefix to raw tag",
			filter: lifecycle.Filter{Tag: raw},
			edit:   LifecycleOptions{Prefix: strPtr("new/")},
			want:   lifecycle.Filter{And: lifecycle.And{Prefix: "new/", Tags: []lifecycle.Tag{raw}}},
		},
		{
			name:   "add tag to upper bound",
			filter: lifecycle.Filter{ObjectSizeLessThan: 100},
			edit:   LifecycleOptions{Tags: strPtr("class=temp")},
			want:   lifecycle.Filter{And: lifecycle.And{Tags: []lifecycle.Tag{temp}, ObjectSizeLessThan: 100}},
		},
		{
			name:   "add prefix to lower bound",
			filter: lifecycle.Filter{ObjectSizeGreaterThan: 10},
			edit:   LifecycleOptions{Prefix: strPtr("new/")},
			want:   lifecycle.Filter{And: lifecycle.And{Prefix: "new/", ObjectSizeGreaterThan: 10}},
		},
		{
			name:   "replace prefix with size bounds and no tags",
			filter: lifecycle.Filter{And: lifecycle.And{Prefix: "old/", ObjectSizeGreaterThan: 10, ObjectSizeLessThan: 100}},
			edit:   LifecycleOptions{Prefix: strPtr("new/")},
			want:   lifecycle.Filter{And: lifecycle.And{Prefix: "new/", ObjectSizeGreaterThan: 10, ObjectSizeLessThan: 100}},
		},
		{
			name: "replace tags and prefix keeping both bounds",
			filter: lifecycle.Filter{And: lifecycle.And{
				Prefix: "old/", Tags: []lifecycle.Tag{raw},
				ObjectSizeGreaterThan: 10, ObjectSizeLessThan: 100,
			}},
			edit: LifecycleOptions{Prefix: strPtr("new/"), Tags: strPtr("class=temp&team=ops")},
			want: lifecycle.Filter{And: lifecycle.And{
				Prefix: "new/", Tags: []lifecycle.Tag{temp, {Key: "team", Value: "ops"}},
				ObjectSizeGreaterThan: 10, ObjectSizeLessThan: 100,
			}},
		},
		{
			name:   "replace scalar tag",
			filter: lifecycle.Filter{Tag: raw},
			edit:   LifecycleOptions{Tags: strPtr("class=temp")},
			want:   lifecycle.Filter{Tag: temp},
		},
		{
			name:   "clear prefix keeping multiple tags",
			filter: lifecycle.Filter{And: lifecycle.And{Prefix: "old/", Tags: []lifecycle.Tag{raw, temp}}},
			edit:   LifecycleOptions{Prefix: strPtr("")},
			want:   lifecycle.Filter{And: lifecycle.And{Tags: []lifecycle.Tag{raw, temp}}},
		},
		{
			name:   "replace multiple tags with one",
			filter: lifecycle.Filter{And: lifecycle.And{Tags: []lifecycle.Tag{raw, {Key: "old"}}}},
			edit:   LifecycleOptions{Tags: strPtr("class=temp")},
			want:   lifecycle.Filter{Tag: temp},
		},
		{
			name:   "clear prefix keeping raw tag",
			filter: lifecycle.Filter{And: lifecycle.And{Prefix: "old/", Tags: []lifecycle.Tag{raw}}},
			edit:   LifecycleOptions{Prefix: strPtr("")},
			want:   lifecycle.Filter{Tag: raw},
		},
		{
			name:   "clear tags keeping size",
			filter: lifecycle.Filter{And: lifecycle.And{Tags: []lifecycle.Tag{temp}, ObjectSizeLessThan: 100}},
			edit:   LifecycleOptions{Tags: strPtr("")},
			want:   lifecycle.Filter{ObjectSizeLessThan: 100},
		},
		{
			name:   "clear last tag",
			filter: lifecycle.Filter{Tag: temp},
			edit:   LifecycleOptions{Tags: strPtr("")},
			want:   lifecycle.Filter{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule := lifecycle.Rule{
				ID: "expire", Status: "Enabled", Expiration: lifecycle.Expiration{Days: 20},
				Prefix: tt.legacyPrefix, RuleFilter: tt.filter,
			}
			want := rule
			want.Prefix, want.RuleFilter = "", tt.want
			if err := ApplyRuleFields(&rule, tt.edit); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rule, want) {
				t.Errorf("edited prefix %q, filter %+v; want prefix %q, filter %+v", rule.Prefix, rule.RuleFilter, want.Prefix, want.RuleFilter)
			}
			data, err := xml.Marshal(rule)
			if err != nil {
				t.Fatal(err)
			}
			var saved lifecycle.Rule
			if err := xml.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			// Compare XML to ignore XMLName fields populated during decoding.
			gotXML, err := xml.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			wantXML, err := xml.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotXML) != string(wantXML) {
				t.Errorf("saved %s, want %s", gotXML, wantXML)
			}
		})
	}
}

func TestApplyRuleFieldsSize(t *testing.T) {
	temp := lifecycle.Tag{Key: "class", Value: "temp"}
	rule := lifecycle.Rule{RuleFilter: lifecycle.Filter{Tag: temp}}
	steps := []struct {
		edit   LifecycleOptions
		lt, gt int64
	}{
		{LifecycleOptions{ObjectSizeLessThan: int64Ptr(100)}, 100, 0},
		{LifecycleOptions{ObjectSizeGreaterThan: int64Ptr(10)}, 100, 10},
		{LifecycleOptions{ObjectSizeLessThan: int64Ptr(90)}, 90, 10},
		{LifecycleOptions{ObjectSizeGreaterThan: int64Ptr(20)}, 90, 20},
		{LifecycleOptions{ObjectSizeLessThan: int64Ptr(80), ObjectSizeGreaterThan: int64Ptr(30)}, 80, 30},
	}
	for _, step := range steps {
		if err := ApplyRuleFields(&rule, step.edit); err != nil {
			t.Fatal(err)
		}
		want := lifecycle.Filter{And: lifecycle.And{Tags: []lifecycle.Tag{temp}, ObjectSizeLessThan: step.lt, ObjectSizeGreaterThan: step.gt}}
		if !reflect.DeepEqual(rule.RuleFilter, want) {
			t.Fatalf("edited filter = %+v, want %+v", rule.RuleFilter, want)
		}
	}
}

func TestApplyRuleFieldsScalarSize(t *testing.T) {
	var rule lifecycle.Rule
	if err := ApplyRuleFields(&rule, LifecycleOptions{ObjectSizeGreaterThan: int64Ptr(10)}); err != nil {
		t.Fatal(err)
	}
	if rule.RuleFilter.ObjectSizeGreaterThan != 10 || !rule.RuleFilter.And.IsEmpty() {
		t.Fatalf("missing scalar lower bound: %+v", rule.RuleFilter)
	}
	if err := ApplyRuleFields(&rule, LifecycleOptions{ObjectSizeLessThan: int64Ptr(20)}); err != nil {
		t.Fatal(err)
	}
	if f := rule.RuleFilter; f.ObjectSizeGreaterThan != 0 || f.And.ObjectSizeGreaterThan != 10 || f.And.ObjectSizeLessThan != 20 {
		t.Fatalf("incorrect combined bounds: %+v", f)
	}
}

func TestRejectInvalidLifecycleSizes(t *testing.T) {
	for _, edit := range []LifecycleOptions{
		{ObjectSizeLessThan: int64Ptr(0)},
		{ObjectSizeGreaterThan: int64Ptr(0)},
		{ObjectSizeGreaterThan: int64Ptr(100)},
		{ObjectSizeLessThan: int64Ptr(10)},
		{ObjectSizeGreaterThan: int64Ptr(200)},
	} {
		rule := lifecycle.Rule{RuleFilter: lifecycle.Filter{And: lifecycle.And{ObjectSizeLessThan: 100, ObjectSizeGreaterThan: 10}}}
		before := rule
		if err := ApplyRuleFields(&rule, edit); err == nil || !reflect.DeepEqual(before, rule) {
			t.Errorf("invalid edit accepted or modified the filter: %+v", rule.RuleFilter)
		}
	}
}

func TestLifecycleAddRejectsUnrepresentableSizes(t *testing.T) {
	for _, opts := range []LifecycleOptions{
		{ObjectSizeLessThan: int64Ptr(0)},
		{ObjectSizeGreaterThan: int64Ptr(0)},
		{ObjectSizeGreaterThan: int64Ptr(100), ObjectSizeLessThan: int64Ptr(20)},
	} {
		opts.ExpiryDays = strPtr("20")
		if _, err := opts.ToILMRule(); err == nil {
			t.Error("accepted invalid size bounds")
		}
	}
}
