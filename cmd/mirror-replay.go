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

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/minio/minio-go/v7/pkg/signer"
)

const (
	mirrorReplayHeader = "x-silo-mirror-replay"
	mirrorReplayActive = "aa-v1"
)

var errMirrorReplayAccess = errors.New("active-active delete requires s3:DeleteObject and s3:ReplicateDelete")

// Only reciprocal S3 mirrors consume replay provenance. A one-way watch
// may legitimately forward the same deletion to a third site.
func (e EventInfo) skipMirrorDelete(targetAlias string, active bool) (bool, error) {
	if targetAlias == "" {
		return false, nil
	}
	if active && e.mirrorReplay != "" {
		switch e.mirrorReplay {
		case mirrorReplayActive:
			return true, nil
		case "local":
			return false, nil
		default:
			return false, errors.New("unsupported SILO mirror delete origin")
		}
	}

	// Older servers only echo the User-Agent. Keep the old application
	// name for old peers, but match whole products rather than alias prefixes.
	for product := range strings.FieldsSeq(e.UserAgent) {
		name, version, ok := strings.Cut(product, "/")
		alias, mirror := strings.CutPrefix(name, uaMirrorAppName+":")
		if ok && mirror && alias != "" && version != "" &&
			(alias == targetAlias || active && strings.HasPrefix(version, mirrorReplayActive+".")) {
			return true, nil
		}
	}
	return false, nil
}

// removeMirrorReplay deletes only a visible current key. The server evaluates
// If-Match under the delete lock, so there is no target HEAD/delete window.
// minio-go's RemoveObjectOptions cannot sign an additional header. Reuse
// the SDK endpoint, region cache, credentials, signer and transport for this
// one request. Never follow redirects or retry an ambiguous delete against
// a potentially recreated key.
func (c *S3Client) removeMirrorReplay(ctx context.Context, app string) (bool, error) {
	bucket, key := c.url2BucketAndObject()
	if err := s3utils.CheckValidObjectName(key); err != nil {
		return false, err
	}
	region, err := c.api.GetBucketLocation(ctx, bucket)
	if err != nil {
		return false, err
	}
	cc := c.api.CredContext()
	cc.Context = ctx
	creds, err := c.creds.GetWithContext(cc)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, err
	}
	if !creds.SignerType.IsV4() || creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return false, errors.New("active-active delete requires signed S3v4 credentials")
	}
	endpoint := c.api.EndpointURL()
	if c.virtualStyle {
		endpoint.Host = bucket + "." + endpoint.Host
		endpoint.Path = "/" + key
	} else {
		endpoint.Path = "/" + bucket + "/" + key
	}
	endpoint.RawPath = s3utils.EncodePath(endpoint.Path)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", app+"/"+mirrorReplayActive+"."+ReleaseTag)
	req.Header.Set("If-Match", "*")
	req.Header.Set(mirrorReplayHeader, mirrorReplayActive)
	req.Header.Set("X-Amz-Content-Sha256", fmt.Sprintf("%x", sha256.Sum256(nil)))
	req = signer.SignV4(*req, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, region)
	resp, err := cc.Client.Transport.RoundTrip(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return true, nil
	}

	// Require an explicit S3 error. A bare 404 from a gateway or missing
	// bucket must never be mistaken for a successfully converged key.
	// Read through EOF for connection reuse, bounding non-S3 gateway bodies.
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return false, err
	}
	var failure minio.ErrorResponse
	if len(data) > limit || xml.Unmarshal(data, &failure) != nil || failure.Code == "" {
		return false, fmt.Errorf("active-active delete: unexpected HTTP %d response", resp.StatusCode)
	}
	failure.StatusCode = resp.StatusCode
	if resp.StatusCode == http.StatusNotFound {
		// Older SILO selects the null version for directory markers even
		// though this request never supplies a version ID.
		if failure.Code == "NoSuchKey" || failure.Code == "NoSuchVersion" && strings.HasSuffix(key, "/") {
			return false, nil
		}
	}
	if resp.StatusCode == http.StatusPreconditionFailed && failure.Code == "PreconditionFailed" {
		return false, nil
	}
	if resp.StatusCode == http.StatusForbidden && failure.Code == "AccessDenied" {
		return false, fmt.Errorf("%w: %w", errMirrorReplayAccess, failure)
	}
	return false, failure
}
