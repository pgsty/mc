// Copyright (c) 2015-2022 MinIO, Inc.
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

package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	humanize "github.com/dustin/go-humanize"
	"github.com/minio/madmin-go/v3"
	"github.com/olekukonko/tablewriter"
)

var whiteStyle = lipgloss.NewStyle().
	Bold(true).
	Foreground(lipgloss.Color("#ffffff"))

type speedTestUI struct {
	spinner spinner.Model
	cancel  context.CancelFunc
	next    tea.Cmd
	verbose bool
	result  PerfTestResult
}

// PerfTestType - The type of performance test (net/drive/object)
type PerfTestType byte

// Constants for performance test type
const (
	NetPerfTest PerfTestType = 1 << iota
	DrivePerfTest
	ObjectPerfTest
	SiteReplicationPerfTest
	ClientPerfTest
)

// Name - returns name of the performance test
func (p PerfTestType) Name() string {
	switch p {
	case NetPerfTest:
		return "NetPerf"
	case DrivePerfTest:
		return "DrivePerf"
	case ObjectPerfTest:
		return "ObjectPerf"
	case SiteReplicationPerfTest:
		return "SiteReplication"
	case ClientPerfTest:
		return "Client"
	}
	return "<unknown>"
}

// PerfTestResult - stores the result of a performance test
type PerfTestResult struct {
	Type                  PerfTestType                  `json:"type"`
	ObjectResult          *madmin.SpeedTestResult       `json:"object,omitempty"`
	NetResult             *madmin.NetperfResult         `json:"network,omitempty"`
	SiteReplicationResult *madmin.SiteNetPerfResult     `json:"siteReplication,omitempty"`
	ClientResult          *madmin.ClientPerfResult      `json:"client,omitempty"`
	DriveResult           []madmin.DriveSpeedTestResult `json:"drive,omitempty"`
	Err                   string                        `json:"err,omitempty"`
	Skipped               string                        `json:"skipped,omitempty"`
	Final                 bool                          `json:"final,omitempty"`
}

func initSpeedTestUI() *speedTestUI {
	s := spinner.New()
	s.Spinner = spinner.Points
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))
	return &speedTestUI{
		spinner: s,
	}
}

func (m *speedTestUI) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, m.next)
}

func (m *speedTestUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			m.cancel()
			return m, tea.Quit
		default:
			return m, nil
		}
	case PerfTestResult:
		m.result = msg
		if msg.Final {
			return m, tea.Quit
		}
		return m, m.next
	default:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}
}

func (m *speedTestUI) View() string {
	var s strings.Builder
	r := m.result
	status := tickCell
	switch {
	case r.Skipped != "":
		return fmt.Sprintf("\n%s: skipped (%s)\n", r.Type.Name(), r.Skipped)
	case r.Err != "":
		status = crossTickCell + " " + r.Err
	case !r.Final:
		status = m.spinner.View()
	}
	fmt.Fprintf(&s, "\n%s: %s\n\n", r.Type.Name(), status)
	table := tablewriter.NewWriter(&s)
	table.SetAutoWrapText(false)
	table.SetHeaderAlignment(tablewriter.ALIGN_LEFT)
	table.SetAlignment(tablewriter.ALIGN_LEFT)
	table.SetCenterSeparator("")
	table.SetColumnSeparator("")
	table.SetRowSeparator("")
	table.SetHeaderLine(false)
	table.SetBorder(false)
	table.SetTablePadding("\t")
	table.SetNoWhiteSpace(true)

	rate := func(n uint64) string { return humanize.IBytes(n) + "/s" }
	siteRate := func(n uint64, d time.Duration) string {
		if d <= 0 {
			return crossTickCell
		}
		return rate(uint64(float64(n) / d.Seconds()))
	}
	switch {
	case r.ObjectResult != nil:
		o := r.ObjectResult
		table.SetHeader([]string{"", "Throughput", "IOPS"})
		objectRow := func(phase string, stats madmin.SpeedTestStats) {
			if len(stats.Servers) == 0 {
				table.Append([]string{phase, "—", "—"})
				return
			}
			table.Append([]string{phase, rate(stats.ThroughputPerSec), humanize.Comma(int64(stats.ObjectsPerSec)) + " objs/s"})
		}
		objectRow("PUT", o.PUTStats)
		objectRow("GET", o.GETStats)
		table.Render()
		if r.Final {
			fmt.Fprintln(&s, objectTestShortResult(o))
			if m.verbose {
				s.WriteString(objectTestVerboseResult(o))
			}
		}
		return s.String()
	case r.NetResult != nil:
		table.SetHeader([]string{"Node", "RX", "TX", "Error"})
		var rows [][]string
		for _, n := range r.NetResult.NodeResults {
			rows = append(rows, []string{lineTrunc(n.Endpoint, 64), rate(n.RX), rate(n.TX), n.Error})
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
		table.AppendBulk(rows)
	case r.SiteReplicationResult != nil:
		table.SetHeader([]string{"Endpoint", "RX", "TX", "Error"})
		var rows [][]string
		for _, n := range r.SiteReplicationResult.NodeResults {
			rows = append(rows, []string{lineTrunc(n.Endpoint, 64), siteRate(n.RX, n.RXTotalDuration), siteRate(n.TX, n.TXTotalDuration), sitePerfProblem(n)})
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
		table.AppendBulk(rows)
	case len(r.DriveResult) != 0:
		table.SetHeader([]string{"Node", "Path", "Read", "Write", "Error"})
		for _, n := range r.DriveResult {
			name := lineTrunc(n.Endpoint, 64)
			if n.Error != "" {
				table.Append([]string{name, "", crossTickCell, crossTickCell, n.Error})
			}
			for _, d := range n.DrivePerf {
				read, write := rate(d.ReadThroughput), rate(d.WriteThroughput)
				if d.Error != "" && d.ReadThroughput == 0 {
					read = crossTickCell
				}
				if d.Error != "" && d.WriteThroughput == 0 {
					write = crossTickCell
				}
				table.Append([]string{name, d.Path, read, write, d.Error})
			}
		}
	case r.ClientResult != nil:
		c := r.ClientResult
		table.SetHeader([]string{"Endpoint", "TX"})
		table.Append([]string{c.Endpoint, siteRate(c.BytesSend, time.Duration(c.TimeSpent))})
	default:
		return s.String()
	}
	table.Render()
	return s.String()
}
