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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"

	"github.com/minio/mc/cmd/inventory"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/minio/minio-go/v7/pkg/signer"
)

const (
	// maxInventoryResponseSize caps the response body the inventory
	// client reads. Silo serves at most 1000 small configurations per
	// bucket, so a megabyte is generous.
	maxInventoryResponseSize = 1 << 20

	// inventoryMaxListPages bounds the automatic pagination performed by
	// ListBucketInventoryConfigs, safeguarding against a server that
	// keeps reporting truncated results.
	inventoryMaxListPages = 100
)

// inventoryUserAgent identifies manually signed inventory requests. The
// minio-go SDK builds its own user agent internally, so mirror the shape
// used by other manually signed mcli requests.
var inventoryUserAgent = "MinIO (" + runtime.GOOS + "; " + runtime.GOARCH + ") mcli/" + ReleaseTag

// doInventoryRequest issues a signed request to the bucket-level
// ?inventory subresource implemented by silo. When id is non-empty the
// request targets a single configuration; query carries additional
// parameters such as continuation-token. body may be nil for requests
// without a payload. It returns the raw response body of successful
// requests.
func (s *S3Client) doInventoryRequest(ctx context.Context, method, bucket, id string, query url.Values, body []byte) ([]byte, *probe.Error) {
	if err := s3utils.CheckValidBucketName(bucket); err != nil {
		return nil, probe.NewError(err).Untrace()
	}

	// The region is part of the SigV4 credential scope. GetBucketLocation
	// answers from the configured region when set, and otherwise fetches
	// and caches the bucket location.
	region, err := s.api.GetBucketLocation(ctx, bucket)
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}

	// The inventory API is bucket scoped: the bucket travels in the path
	// (or the host for virtual-host style endpoints) and the configuration
	// id in the query string.
	targetURL := s.api.EndpointURL().JoinPath(bucket)
	if s.virtualStyle {
		targetURL.Host = bucket + "." + targetURL.Host
		targetURL.Path = strings.TrimSuffix(targetURL.Path, "/"+bucket)
	}
	q := url.Values{}
	q.Set("inventory", "")
	if id != "" {
		q.Set("id", id)
	}
	for key, values := range query {
		for _, value := range values {
			q.Set(key, value)
		}
	}
	targetURL.RawQuery = q.Encode()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL.String(), bodyReader)
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}
	req.Header.Set("User-Agent", inventoryUserAgent)
	if body != nil {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/xml")
	}
	// Sign the actual payload hash so strict servers can verify both the
	// signature and the body; an empty payload hashes to the empty string
	// digest, matching the SDK's behavior for bodyless requests.
	req.Header.Set("X-Amz-Content-Sha256", fmt.Sprintf("%x", sha256.Sum256(body)))

	creds, err := s.api.GetCreds()
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}
	switch {
	case creds.SignerType.IsAnonymous():
		// Unsigned request: the server decides whether anonymous access
		// to the inventory subresource is allowed.
	case creds.SignerType.IsV2():
		req = signer.SignV2(*req, creds.AccessKeyID, creds.SecretAccessKey, s.virtualStyle)
	default:
		req = signer.SignV4(*req, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, region)
	}

	resp, err := s.api.CredContext().Client.Do(req)
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInventoryResponseSize+1))
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}
	if len(data) > maxInventoryResponseSize {
		return nil, probe.NewError(fmt.Errorf("inventory: server response exceeds %d bytes", maxInventoryResponseSize)).Untrace()
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, inventoryResponseError(resp.StatusCode, data)
	}
	return data, nil
}

// inventoryResponseError converts a non-success inventory response into a
// probe error, preferring the S3 <Error> document when the server sent one.
func inventoryResponseError(statusCode int, body []byte) *probe.Error {
	if er := inventory.ParseErrorResponse(body); er != nil {
		er.StatusCode = statusCode
		return probe.NewError(er).Untrace()
	}
	message := strings.TrimSpace(string(body))
	if len(message) > 512 {
		message = message[:512] + "..."
	}
	if message == "" {
		return probe.NewError(fmt.Errorf("server returned HTTP %d", statusCode)).Untrace()
	}
	return probe.NewError(fmt.Errorf("server returned HTTP %d: %s", statusCode, message)).Untrace()
}

// isNoSuchInventoryConfiguration reports whether perr wraps an S3
// NoSuchInventoryConfiguration error, which silo returns for Get and Delete
// of an unknown configuration id.
func isNoSuchInventoryConfiguration(perr *probe.Error) bool {
	if perr == nil {
		return false
	}
	var er *inventory.ErrorResponse
	if !errors.As(perr.ToGoError(), &er) {
		return false
	}
	return er.Code == "NoSuchInventoryConfiguration"
}

// PutBucketInventoryConfig creates or replaces the inventory configuration
// with the given id on bucket (S3 PutBucketInventoryConfiguration).
func (s *S3Client) PutBucketInventoryConfig(ctx context.Context, bucket, id string, cfg *inventory.Configuration) *probe.Error {
	// Mirror the server's rules so invalid configurations fail before any
	// request is issued.
	if err := cfg.Validate(); err != nil {
		return probe.NewError(err).Untrace()
	}
	body, err := cfg.Marshal()
	if err != nil {
		return probe.NewError(err).Untrace()
	}
	_, perr := s.doInventoryRequest(ctx, http.MethodPut, bucket, id, nil, body)
	return perr
}

// GetBucketInventoryConfig returns the inventory configuration with the
// given id (S3 GetBucketInventoryConfiguration).
func (s *S3Client) GetBucketInventoryConfig(ctx context.Context, bucket, id string) (*inventory.Configuration, *probe.Error) {
	data, perr := s.doInventoryRequest(ctx, http.MethodGet, bucket, id, nil, nil)
	if perr != nil {
		return nil, perr
	}
	cfg, err := inventory.ParseConfiguration(bytes.NewReader(data))
	if err != nil {
		return nil, probe.NewError(err).Untrace()
	}
	return cfg, nil
}

// ListBucketInventoryConfigs returns every inventory configuration on
// bucket (S3 ListBucketInventoryConfigurations), following continuation
// tokens until the server reports the result complete.
func (s *S3Client) ListBucketInventoryConfigs(ctx context.Context, bucket string) ([]inventory.Configuration, *probe.Error) {
	var configs []inventory.Configuration
	token := ""
	for page := 0; page < inventoryMaxListPages; page++ {
		query := url.Values{}
		if token != "" {
			query.Set("continuation-token", token)
		}
		data, perr := s.doInventoryRequest(ctx, http.MethodGet, bucket, "", query, nil)
		if perr != nil {
			return nil, perr
		}
		result, err := inventory.ParseListResult(bytes.NewReader(data))
		if err != nil {
			return nil, probe.NewError(err).Untrace()
		}
		configs = append(configs, result.Configurations...)
		if !result.IsTruncated || result.NextContinuationToken == "" {
			return configs, nil
		}
		token = result.NextContinuationToken
	}
	return nil, probe.NewError(fmt.Errorf("inventory: bucket %q has too many configurations to list", bucket)).Untrace()
}

// RemoveBucketInventoryConfig deletes the inventory configuration with the
// given id (S3 DeleteBucketInventoryConfiguration).
func (s *S3Client) RemoveBucketInventoryConfig(ctx context.Context, bucket, id string) *probe.Error {
	_, perr := s.doInventoryRequest(ctx, http.MethodDelete, bucket, id, nil, nil)
	return perr
}
