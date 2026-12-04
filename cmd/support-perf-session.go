// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"

	"github.com/minio/madmin-go/v3"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// A perf invocation issues its operations serially. Only the active collector
// uses the session; it joins before the next operation can rebind the context.
type perfSession struct {
	userAgent string
	admin     *madmin.AdminClient
	creds     *credentials.Credentials
	identity  *perfIdentity
}

func newPerfSession(target string) (*perfSession, error) {
	config, perr := adminAliasConfig(target)
	if perr != nil {
		return nil, perr.ToGoError()
	}
	u, err := url.Parse(config.HostURL)
	if err != nil {
		return nil, err
	}
	settings, perr := snapshotClient(config, u.Host, u.Scheme != "http")
	if perr != nil {
		return nil, perr.ToGoError()
	}
	transport, providers := settings.transportAndProviders()
	identity := &perfIdentity{providers: providers}
	creds := credentials.New(identity)
	admin, err := madmin.NewWithOptions(u.Host, &madmin.Options{
		Creds: creds, Secure: settings.key.secure, Transport: transport,
	})
	if err != nil {
		return nil, err
	}
	admin.SetAppInfo(settings.key.appName, settings.key.appVersion)
	// madmin does not export its wire User-Agent. Match its advertised SDK
	// version for the manually signed streaming request as well.
	userAgent := "MinIO (" + runtime.GOOS + "; " + runtime.GOARCH + ") madmin-go/3.0.70"
	if settings.key.appName != "" && settings.key.appVersion != "" {
		userAgent += " " + settings.key.appName + "/" + settings.key.appVersion
	}
	return &perfSession{admin: admin, creds: creds, identity: identity, userAgent: userAgent}, nil
}

// madmin supplies its HTTP client but omits the operation context when signing.
// Keep the alias provider order and the first failure if fallback also fails.
type perfIdentity struct {
	ctx       context.Context
	providers []credentials.Provider
	selected  credentials.Provider
}

func (p *perfIdentity) IsExpired() bool { return p.selected == nil || p.selected.IsExpired() }

func (p *perfIdentity) Retrieve() (credentials.Value, error) {
	return p.RetrieveWithCredContext(&credentials.CredContext{})
}

func (p *perfIdentity) RetrieveWithCredContext(cc *credentials.CredContext) (credentials.Value, error) {
	ccCopy := *cc
	ccCopy.Context = p.ctx
	var cause error
	for _, source := range p.providers {
		if err := p.ctx.Err(); err != nil {
			return credentials.Value{}, err
		}
		v, err := source.RetrieveWithCredContext(&ccCopy)
		if ctxErr := p.ctx.Err(); ctxErr != nil {
			return credentials.Value{}, ctxErr
		}
		if err == nil {
			_, temporary := source.(*configuredIAM)
			switch {
			case temporary && (v.AccessKeyID == "" || v.SecretAccessKey == ""):
				err = errors.New("temporary credentials are missing a signing key")
			case v.SignerType.IsAnonymous() || v.AccessKeyID == "" || v.SecretAccessKey == "":
				err = errors.New("missing signing credentials for alias")
			case temporary && v.SessionToken == "":
				err = errors.New("temporary credentials are missing a session token")
			default:
				registerSecret(v.SecretAccessKey, v.SessionToken)
				p.selected = source
				return v, nil
			}
		}
		if cause == nil {
			cause = err
		}
	}
	return credentials.Value{}, cause
}

type perfMeasurement struct {
	result   PerfTestResult
	reasons  []string
	progress func(PerfTestResult)
}

func (m *perfMeasurement) problem(member, reason string) {
	if reason == "" {
		return
	}
	if member != "" {
		reason = member + ": " + reason
	}
	reason = scrubSecretsFromOutput(reason)
	if !slices.Contains(m.reasons, reason) {
		m.reasons = append(m.reasons, reason)
	}
}

func (m *perfMeasurement) snapshot() {
	if m.progress != nil {
		r := m.result
		r.DriveResult = slices.Clone(r.DriveResult)
		m.progress(r)
	}
}

func perfErrorText(err error, op string) string {
	if msg := strings.TrimSpace(err.Error()); msg != "" {
		return msg
	}
	var apiErr madmin.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Code != "" {
		return apiErr.Code
	}
	return op + " failed without server details"
}

func (s *perfSession) post(ctx context.Context, path string, query url.Values) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.identity.ctx = ctx
	return executeAdminRequest(ctx, s.admin, http.MethodPost, madmin.RequestData{
		RelPath: "/v3/speedtest" + path, QueryValues: query,
	}, "speedtest"+path)
}

// A body can return a complete frame and a read error together. The JSON
// decoder may consume the frame and read again, so retain the terminal error.
type perfFrameReader struct {
	source io.Reader
	err    error
}

func (r *perfFrameReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.source.Read(p)
	r.err = err
	return n, err
}

// Consume complete objects as they arrive. A stream has no end marker. For a
// single response, only whitespace may follow the first object.
func readPerfFrames[T any](body io.Reader, single bool, accept func(*T)) error {
	dec := json.NewDecoder(&perfFrameReader{source: body})
	for {
		var frame *T
		err := dec.Decode(&frame)
		if err == io.EOF && !single {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading measurement: %w", err)
		}
		if frame == nil {
			return errors.New("null measurement")
		}
		accept(frame)
		if single {
			_, err = dec.Token()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("after measurement: %w", err)
			}
			return errors.New("unexpected value after measurement")
		}
	}
}
