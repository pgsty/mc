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
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

// getPrefix returns the prefix configured
func getPrefix(rule lifecycle.Rule) string {
	// deprecated, but older ILM policies may have them
	if rule.Prefix != "" {
		return rule.Prefix
	}
	if rule.RuleFilter.Prefix != "" {
		return rule.RuleFilter.Prefix
	}
	if rule.RuleFilter.And.Prefix != "" {
		return rule.RuleFilter.And.Prefix
	}
	return ""
}

// getTags returns the tags configured as "k1=v1&k2=v2"
func getTags(rule lifecycle.Rule) string {
	if !rule.RuleFilter.Tag.IsEmpty() {
		return fmt.Sprintf("%s=%s", rule.RuleFilter.Tag.Key, rule.RuleFilter.Tag.Value)
	}
	if len(rule.RuleFilter.And.Tags) > 0 {
		var tags strings.Builder
		for i, tag := range rule.RuleFilter.And.Tags {
			fmt.Fprintf(&tags, "%s=%s", tag.Key, tag.Value)
			if i < len(rule.RuleFilter.And.Tags)-1 {
				fmt.Fprintf(&tags, "&")
			}
		}
		return tags.String()
	}
	return ""
}

// getExpirationDays returns the number of days to expire relative to
// time.Now().UTC() for the given rule.
func getExpirationDays(rule lifecycle.Rule) int {
	if rule.Expiration.Days > 0 {
		return int(rule.Expiration.Days)
	}
	if !rule.Expiration.Date.IsZero() {
		return int(time.Until(rule.Expiration.Date.Time).Hours() / 24)
	}

	return 0
}

// getTransitionDays returns the number of days to transition/tier relative to
// time.Now().UTC() for the given rule.
func getTransitionDays(rule lifecycle.Rule) int {
	if !rule.Transition.Date.IsZero() {
		return int(time.Until(rule.Transition.Date.Time).Hours() / 24)
	}

	return int(rule.Transition.Days)
}

// A single size predicate is stored directly on the filter. Combined
// predicates live under And. Display the same bounds the editor preserves.
func sizeBounds(f *lifecycle.Filter) (gt, lt int64) {
	return cmp.Or(f.ObjectSizeGreaterThan, f.And.ObjectSizeGreaterThan),
		cmp.Or(f.ObjectSizeLessThan, f.And.ObjectSizeLessThan)
}

func formatSizeBounds(f *lifecycle.Filter) string {
	gt, lt := sizeBounds(f)
	switch {
	case gt != 0 && lt != 0:
		return fmt.Sprintf(">%d, <%d", gt, lt)
	case gt != 0:
		return fmt.Sprintf(">%d", gt)
	case lt != 0:
		return fmt.Sprintf("<%d", lt)
	}
	return ""
}

// ToTables converts a lifecycle.Configuration into its tabular representation.
func ToTables(cfg *lifecycle.Configuration) []Table {
	expCur := ruleTable{
		title:      "Expiration for latest version (Expiration)",
		daysHeader: "Days to Expire", actionHeader: "Expire DeleteMarker",
	}
	expNoncur := ruleTable{
		title:      "Expiration for older versions (NoncurrentVersionExpiration)",
		daysHeader: "Days to Expire", actionHeader: "Keep Versions",
	}
	tierCur := ruleTable{
		title:      "Transition for latest version (Transition)",
		daysHeader: "Days to Tier", actionHeader: "Tier",
	}
	tierNoncur := ruleTable{
		title:      "Transition for older versions (NoncurrentVersionTransition)",
		daysHeader: "Days to Tier", actionHeader: "Tier",
	}
	for _, rule := range cfg.Rules {
		row := ruleRow{
			id: rule.ID, status: rule.Status,
			prefix: getPrefix(rule), tags: getTags(rule), size: formatSizeBounds(&rule.RuleFilter),
		}
		if !rule.Expiration.IsNull() {
			expCur.add(row, getExpirationDays(rule), bool(rule.Expiration.DeleteMarker))
		}
		if exp := rule.NoncurrentVersionExpiration; !exp.IsDaysNull() || exp.NewerNoncurrentVersions > 0 {
			expNoncur.add(row, int(exp.NoncurrentDays), exp.NewerNoncurrentVersions)
		}
		if !rule.Transition.IsNull() {
			tierCur.add(row, getTransitionDays(rule), rule.Transition.StorageClass)
		}
		if tier := rule.NoncurrentVersionTransition; !tier.IsStorageClassEmpty() {
			tierNoncur.add(row, int(tier.NoncurrentDays), tier.StorageClass)
		}
	}

	var tables []Table
	for _, tbl := range []ruleTable{expCur, expNoncur, tierCur, tierNoncur} {
		if tbl.Len() > 0 {
			tables = append(tables, tbl)
		}
	}
	return tables
}
