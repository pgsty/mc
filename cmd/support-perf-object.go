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
	"net/url"
	"slices"
	"strings"

	"github.com/minio/cli"
	"github.com/minio/madmin-go/v3"
)

var adminSpeedtestCmd = cli.Command{
	Name:               "speedtest",
	Usage:              "Run server side speed test",
	Action:             mainAdminSpeedtest,
	OnUsageError:       onUsageError,
	Before:             setGlobalsFromContext,
	HideHelpCommand:    true,
	Hidden:             true,
	CustomHelpTemplate: "Please use 'mcli support perf'",
}

func mainAdminSpeedtest(_ *cli.Context) error {
	deprecatedError("mcli support perf")
	return nil
}

func (s *perfSession) object(ctx context.Context, q url.Values, m *perfMeasurement) error {
	resp, err := s.post(ctx, "", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = readPerfFrames(resp.Body, false, func(frame *madmin.SpeedTestResult) {
		inspect := func(phase string, stats *madmin.SpeedTestStats) {
			stats.Servers = slices.DeleteFunc(stats.Servers, func(row madmin.SpeedTestStatServer) bool {
				return row == (madmin.SpeedTestStatServer{})
			})
			for i := range stats.Servers {
				node := &stats.Servers[i]
				node.Endpoint = scrubSecretsFromOutput(node.Endpoint)
				node.Err = scrubSecretsFromOutput(node.Err)
				m.problem(strings.TrimSpace(phase+" "+node.Endpoint), node.Err)
			}
		}
		inspect("PUT", &frame.PUTStats)
		inspect("GET", &frame.GETStats)
		if frame.Version == "" || len(frame.PUTStats.Servers)+len(frame.GETStats.Servers) == 0 {
			return
		}
		frame.Version = scrubSecretsFromOutput(frame.Version)
		m.result.ObjectResult = frame
		m.snapshot()
	})
	if err != nil {
		return err
	}
	last := m.result.ObjectResult
	if last == nil {
		return errNoPerfSamples
	}
	if len(last.PUTStats.Servers) == 0 {
		m.problem("PUT", "no server measurements")
	}
	if len(last.GETStats.Servers) == 0 {
		m.problem("GET", "no server measurements")
	}
	return nil
}
