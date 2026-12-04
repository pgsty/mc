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

package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/minio/madmin-go/v3"
)

func (s *perfSession) net(ctx context.Context, q url.Values, defaultRun bool, m *perfMeasurement) error {
	s.identity.ctx = ctx
	resp, err := s.admin.ExecuteMethod(ctx, http.MethodPost, madmin.RequestData{
		RelPath: "/v3/speedtest/net", QueryValues: q,
	})
	unsupported := resp != nil && resp.StatusCode == http.StatusNotImplemented && err == nil
	resp, err = checkAdminResponse(resp, err, "speedtest/net")
	if err != nil {
		var apiErr madmin.ErrorResponse
		if defaultRun && unsupported && errors.As(err, &apiErr) && apiErr.Code == "NotImplemented" {
			m.result.Skipped = "network: NotImplemented"
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	err = readPerfFrames(resp.Body, true, func(frame *madmin.NetperfResult) {
		frame.NodeResults = slices.DeleteFunc(frame.NodeResults, func(n madmin.NetperfNodeResult) bool {
			return n == (madmin.NetperfNodeResult{})
		})
		for i := range frame.NodeResults {
			n := &frame.NodeResults[i]
			n.Endpoint = scrubSecretsFromOutput(n.Endpoint)
			n.Error = scrubSecretsFromOutput(n.Error)
			m.problem(n.Endpoint, n.Error)
		}
		if len(frame.NodeResults) == 0 {
			m.problem("", errNoPerfSamples.Error())
			return
		}
		m.result.NetResult = frame
	})
	return err
}
