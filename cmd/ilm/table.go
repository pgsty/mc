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

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

// Table interface provides methods when implemented allows a []T to be rendered
// as a table.
type Table interface {
	Len() int
	Title() string
	Rows() []table.Row
	ColumnHeaders() table.Row
}

// LsFilter enumerates the 3 possible ilm-ls filter options.
type LsFilter uint8

const (
	// None - no filter
	None LsFilter = iota
	// ExpiryOnly - filter expiration actions across rules
	ExpiryOnly
	// TransitionOnly - filter transition actions across rules
	TransitionOnly
)

// Apply applies f on rules and filters lifecycle rules matching it
func (f LsFilter) Apply(rules []lifecycle.Rule) []lifecycle.Rule {
	check := func(rule lifecycle.Rule) bool {
		switch f {
		case ExpiryOnly:
			return !rule.Expiration.IsNull() || !rule.NoncurrentVersionExpiration.IsDaysNull() ||
				rule.NoncurrentVersionExpiration.NewerNoncurrentVersions > 0
		case TransitionOnly:
			return !rule.Transition.IsNull() || !rule.NoncurrentVersionTransition.IsStorageClassEmpty()
		}
		return true
	}

	var n int
	for _, rule := range rules {
		if check(rule) {
			rules[n] = rule
			n++
		}
	}
	rules = rules[:n]
	return rules
}

// All four actions share the same filter columns. Decide whether to show
// size per table, so unrelated actions keep their usual compact layout.
type ruleTable struct {
	title, daysHeader, actionHeader string
	rows                            []ruleRow
	showSize                        bool
}

type ruleRow struct {
	id, status, prefix, tags, size string
	days                           int
	action                         any // delete-marker flag, number of versions to keep, or tier
}

func (t *ruleTable) add(row ruleRow, days int, action any) {
	row.days, row.action = days, action
	t.rows = append(t.rows, row)
	t.showSize = t.showSize || row.size != ""
}

func (t ruleTable) Len() int { return len(t.rows) }

func (t ruleTable) Title() string { return t.title }

func (t ruleTable) ColumnHeaders() table.Row {
	headers := table.Row{"ID", "Status", "Prefix", "Tags"}
	if t.showSize {
		headers = append(headers, "Size (B)")
	}
	return append(headers, t.daysHeader, t.actionHeader)
}

func (t ruleTable) Rows() []table.Row {
	rows := make([]table.Row, 0, len(t.rows))
	for _, row := range t.rows {
		values := table.Row{row.id, row.status, cmp.Or(row.prefix, "-"), cmp.Or(row.tags, "-")}
		if t.showSize {
			values = append(values, cmp.Or(row.size, "-"))
		}
		rows = append(rows, append(values, row.days, row.action))
	}
	return rows
}
