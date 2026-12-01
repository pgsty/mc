// Copyright (c) 2023 MinIO, Inc.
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
	"strings"

	"github.com/minio/madmin-go/v3"
)

func sitePerfProblem(n madmin.SiteNetPerfNodeResult) string {
	if n.Error != "" {
		return n.Error
	}
	var invalid []string
	if n.RXTotalDuration <= 0 {
		invalid = append(invalid, "RXTotalDuration")
	}
	if n.TXTotalDuration <= 0 {
		invalid = append(invalid, "TXTotalDuration")
	}
	if len(invalid) == 0 {
		return ""
	}
	return strings.Join(invalid, " and ") + " must be positive"
}

func (s *perfSession) site(ctx context.Context, q url.Values, m *perfMeasurement) error {
	resp, err := s.post(ctx, "/site", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return readPerfFrames(resp.Body, true, func(frame *madmin.SiteNetPerfResult) {
		if len(frame.NodeResults) == 0 {
			m.problem("", errNoPerfSamples.Error())
			return
		}
		for i := range frame.NodeResults {
			n := &frame.NodeResults[i]
			n.Endpoint = scrubSecretsFromOutput(n.Endpoint)
			n.Error = scrubSecretsFromOutput(n.Error)
			m.problem(n.Endpoint, sitePerfProblem(*n))
		}
		m.result.SiteReplicationResult = frame
	})
}
