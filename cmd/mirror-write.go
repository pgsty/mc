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
	"hash"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/minio/minio-go/v7/pkg/signer"
)

// minio-go has no option to set an operation header across CopyObject,
// PutObject and CompleteMultipartUpload. Keep its request construction,
// multipart handling, checksums and response parser. Only this private
// client defers signing to the transport, before any bytes go on the wire.
func (c *S3Client) writeAPI(ctx context.Context, bucket string, replay *mirrorWrite) (*minio.Client, error) {
	if replay == nil {
		return c.api, nil
	}
	region, err := c.api.GetBucketLocation(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return (mirrorWriteTransport{client: c, region: region, write: replay}).api()
}

func (tr mirrorWriteTransport) api() (*minio.Client, error) {
	c := tr.client
	endpoint := c.api.EndpointURL()
	lookup := minio.BucketLookupPath
	if c.virtualStyle {
		lookup = minio.BucketLookupDNS
	}
	api, err := minio.New(endpoint.Host, &minio.Options{
		Creds:           credentials.NewStaticV4("", "", ""),
		Secure:          endpoint.Scheme == "https",
		Region:          tr.region,
		BucketLookup:    lookup,
		TrailingHeaders: useTrailingHeaders.Load(),
		MaxRetries:      1,
		Transport:       tr,
	})
	if err != nil {
		return nil, err
	}
	api.SetAppInfo(uaMirrorAppName, ReleaseTag)
	return api, nil
}

// The inventory runs concurrently with the subscription. Track only
// immutable local versions already buffered by this job. A transfer must
// have read the exact version before it can acknowledge its notification.
type mirrorInventory struct {
	pending sync.Map // mirrorDataVersion -> *mirrorReceipt
}

type mirrorDataVersion struct{ path, version string }

type mirrorReceipt struct {
	modTime time.Time
	copied  atomic.Bool
}

func (inv *mirrorInventory) track(ev EventInfo) {
	if ev.mirrorReplay == "local" && ev.dataVersion != "" && ev.dataVersion != "null" && !ev.objectTime.IsZero() {
		inv.pending.LoadOrStore(mirrorDataVersion{ev.Path, ev.dataVersion}, &mirrorReceipt{modTime: ev.objectTime})
	}
}

func (inv *mirrorInventory) lookup(path, version string) *mirrorReceipt {
	v, _ := inv.pending.Load(mirrorDataVersion{path, version})
	receipt, _ := v.(*mirrorReceipt)
	return receipt
}

// Retain notification order. Replaying an older data create after a newer
// inventory copy would read the new body with stale size and time. A later
// notification, a lock change, a removal or an unknown version must survive.
func (inv *mirrorInventory) remaining(events []EventInfo) []EventInfo {
	last := make(map[string]int)
	for i, ev := range events {
		if ev.mirrorReplay != "local" || ev.dataVersion == "" {
			continue
		}
		if r := inv.lookup(ev.Path, ev.dataVersion); r != nil && r.copied.Load() {
			last[ev.Path] = i
		}
	}
	kept := events[:0]
	for i, ev := range events {
		if j, ok := last[ev.Path]; ok && i <= j && ev.mirrorReplay == "local" {
			if r := inv.lookup(ev.Path, ev.dataVersion); r != nil && (r.copied.Load() || r.modTime.Before(events[j].objectTime)) {
				continue
			}
		}
		kept = append(kept, ev)
	}
	inv.pending.Clear()
	return kept
}

type mirrorWrite struct {
	commitSent atomic.Bool // a commit was dispatched, even if its result was lost
	inventory  *mirrorInventory
	receipt    *mirrorReceipt
}

// Bind size and origin to the same snapshot as the body. GET returns its
// own version. CopyObject and all parts of ComposeObject pin the version
// selected by HEAD. A LIST entry or notification alone cannot prove either.
func (w *mirrorWrite) bind(listed, source, target *ClientContent) int64 {
	if w.inventory != nil {
		w.receipt = w.inventory.lookup(listed.URL.String(), source.VersionID)
	}
	stamp := source.mirrorOrigin()
	if stamp == "" {
		// The Last-Modified response header only has second precision.
		// Prefer the matching live timestamp or the more precise list time.
		snapshot := *source
		if w.receipt != nil {
			snapshot.Time = w.receipt.modTime
		} else if source.Time.Unix() == listed.Time.Unix() {
			snapshot.Time = listed.Time
		}
		snapshot.applyMetadataMtime()
		stamp = snapshot.Time.Format(time.RFC3339Nano)
	}
	target.Metadata[activeActiveSourceModTimeKey] = stamp
	return source.Size
}

type mirrorWriteTransport struct {
	write  *mirrorWrite
	bucket bool // private client only used for MakeBucket and RemoveBucket
	client *S3Client
	region string
}

// The SDK streaming signer takes a closable hash. The standard SHA-256
// implementation owns no resources.
type mirrorSHA256 struct{ hash.Hash }

func (mirrorSHA256) Close() {}

func (tr mirrorWriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	q := r.URL.Query()
	switch {
	case tr.bucket && len(q) == 0 && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
		r.Header.Set(mirrorReplayHeader, mirrorReplayActive)
	case tr.bucket:
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("unexpected mirror bucket request")
	case r.Method == http.MethodPut && len(q) == 0,
		r.Method == http.MethodPost && len(q) == 1 && (q.Has("uploads") || q.Get("uploadId") != ""):
		r.Header.Set(mirrorReplayHeader, mirrorReplayActive)
	case r.Method == http.MethodHead || r.Method == http.MethodGet,
		r.Method == http.MethodPut && q.Has("partNumber") && q.Has("uploadId"),
		r.Method == http.MethodDelete && q.Has("uploadId"):
		// No replay event for source inspection, individual parts or abort.
	default:
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("unexpected active-active mirror request")
	}
	return tr.send(r)
}

// send is shared by the SDK's writes and our conditional DELETE and HEAD.
// Obtain fresh credentials from the original session, including STS tokens.
// The underlying transport retains the configured proxy, TLS and limits.
func (tr mirrorWriteTransport) send(r *http.Request) (*http.Response, error) {
	sent := false
	defer func() {
		if !sent && r.Body != nil {
			r.Body.Close()
		}
	}()
	if r.Header.Get("Authorization") != "" {
		return nil, errors.New("unexpected pre-signed mirror request")
	}
	cc := tr.client.api.CredContext()
	cc.Context = r.Context()
	creds, err := tr.client.creds.GetWithContext(cc)
	if cc.Context.Err() != nil {
		return nil, cc.Context.Err()
	}
	if err != nil {
		return nil, err
	}
	if !creds.SignerType.IsV4() || creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return nil, errors.New("active-active mirror requires signed S3v4 credentials")
	}

	const payload = "X-Amz-Content-Sha256"
	stream := false
	switch {
	case r.Header.Get(payload) == "STREAMING-UNSIGNED-PAYLOAD-TRAILER":
		// SDK has already framed the explicit checksum trailer. Sign its
		// declared headers and pass the original body through unchanged.
	case r.ContentLength == 0:
		r.Header.Set(payload, fmt.Sprintf("%x", sha256.Sum256(nil)))
	case r.Method == http.MethodPost || tr.bucket:
		// Only SDK-generated XML (completion or region), never object data.
		if r.ContentLength < 0 || r.Body == nil {
			return nil, errors.New("missing mirror XML payload length")
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
		if err != nil {
			return nil, err
		}
		if int64(len(body)) != r.ContentLength {
			return nil, io.ErrUnexpectedEOF
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.Header.Set(payload, fmt.Sprintf("%x", sha256.Sum256(body)))
	case r.URL.Scheme == "http":
		stream = true
	default:
		r.Header.Set(payload, "UNSIGNED-PAYLOAD")
	}
	if stream {
		r = signer.StreamingSignV4(r, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, tr.region, r.ContentLength, time.Now().UTC(), mirrorSHA256{sha256.New()})
	} else {
		r = signer.SignV4(*r, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, tr.region)
	}
	if tr.write != nil && r.Header.Get(mirrorReplayHeader) != "" && !r.URL.Query().Has("uploads") {
		tr.write.commitSent.Store(true)
	}
	sent = true
	return cc.Client.Transport.RoundTrip(r)
}

func (c *S3Client) mirrorControl(ctx context.Context, method, bucket, key, app string) (*http.Response, error) {
	region, err := c.api.GetBucketLocation(ctx, bucket)
	if err != nil {
		return nil, err
	}
	endpoint := c.api.EndpointURL()
	if c.virtualStyle {
		endpoint.Host = bucket + "." + endpoint.Host
		endpoint.Path = "/" + key
	} else {
		endpoint.Path = "/" + bucket + "/" + key
	}
	endpoint.RawPath = s3utils.EncodePath(endpoint.Path)
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", app+"/"+mirrorReplayActive+"."+ReleaseTag)
	if method == http.MethodDelete {
		req.Header.Set("If-Match", "*")
		req.Header.Set(mirrorReplayHeader, mirrorReplayActive)
	} else {
		req.Header.Set("X-Silo-Mirror-Write", "probe")
	}
	return (mirrorWriteTransport{client: c, region: region}).send(req)
}

func (c *S3Client) checkMirrorWriteOrigin(ctx context.Context) error {
	bucket, _ := c.url2BucketAndObject()
	resp, err := c.mirrorControl(ctx, http.MethodHead, bucket, "", uaMirrorAppName)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("source HEAD Bucket capability check returned HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Silo-Mirror-Write") != mirrorReplayActive {
		return errors.New("upgrade SILO and both mcli tasks before using the same alias")
	}
	return nil
}
