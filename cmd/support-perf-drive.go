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

	"github.com/minio/madmin-go/v3"
)

func (s *perfSession) drive(ctx context.Context, q url.Values, defaultRun bool, m *perfMeasurement) error {
	resp, err := s.post(ctx, "/drive", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// SILO reports dperf's unsupported-platform result on each drive in a
	// successful HTTP stream. Decide only after every node and the final EOF.
	onlyUnsupported := defaultRun
	err = readPerfFrames(resp.Body, false, func(node *madmin.DriveSpeedTestResult) {
		node.DrivePerf = slices.DeleteFunc(node.DrivePerf, func(d madmin.DrivePerf) bool { return d == (madmin.DrivePerf{}) })
		if node.Version == "" && node.Endpoint == "" && node.Error == "" && len(node.DrivePerf) == 0 {
			return
		}
		if node.Error != "" || len(node.DrivePerf) == 0 {
			onlyUnsupported = false
		}
		node.Endpoint = scrubSecretsFromOutput(node.Endpoint)
		node.Error = scrubSecretsFromOutput(node.Error)
		if len(node.DrivePerf) == 0 && node.Error == "" {
			node.Error = "no drive measurements"
		}
		m.problem(node.Endpoint, node.Error)
		for i := range node.DrivePerf {
			d := &node.DrivePerf[i]
			if d.Error != "not implemented" || d.Path == "" || d.ReadThroughput != 0 || d.WriteThroughput != 0 {
				onlyUnsupported = false
			}
			d.Path = scrubSecretsFromOutput(d.Path)
			d.Error = scrubSecretsFromOutput(d.Error)
			m.problem(d.Path, d.Error)
		}
		m.result.DriveResult = append(m.result.DriveResult, *node)
		m.snapshot()
	})
	if err != nil {
		return err
	}
	if len(m.result.DriveResult) == 0 {
		return errNoPerfSamples
	}
	if onlyUnsupported {
		m.result.Skipped = "drive: not implemented"
		m.reasons = nil
	}
	return nil
}
