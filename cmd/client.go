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
	"crypto/tls"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/klauspost/compress/gzhttp"
	"github.com/minio/mc/pkg/httptracer"
	"github.com/minio/mc/pkg/limiter"
	"github.com/minio/mc/pkg/probe"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/cors"
	"github.com/minio/minio-go/v7/pkg/encrypt"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
	"github.com/minio/minio-go/v7/pkg/replication"
	"github.com/minio/minio-go/v7/pkg/set"
	"github.com/pgsty/silo-pkg/v3/env"
)

// DirOpt - list directory option.
type DirOpt int8

const (
	// DirNone - do not include directories in the list.
	DirNone DirOpt = iota
	// DirFirst - include directories before objects in the list.
	DirFirst
	// DirLast - include directories after objects in the list.
	DirLast
)

// GetOptions holds options of the GET operation
type GetOptions struct {
	SSE        encrypt.ServerSide
	VersionID  string
	Zip        bool
	RangeStart int64
	PartNumber int
	Preserve   bool
}

// PutOptions holds options for PUT operation
type PutOptions struct {
	mirrorReplay          *mirrorWrite
	mirrorLocal           *mirrorPublication
	metadata              map[string]string
	sse                   encrypt.ServerSide
	md5, disableMultipart bool
	isPreserve            bool
	storageClass          string
	multipartSize         uint64
	multipartThreads      uint
	concurrentStream      bool
	ifNotExists           bool
	checksum              minio.ChecksumType
}

// StatOptions holds options of the HEAD operation
type StatOptions struct {
	incomplete         bool
	preserve           bool
	sse                encrypt.ServerSide
	timeRef            time.Time
	versionID          string
	includeVersions    bool
	isZip              bool
	ignoreBucketExists bool
	headOnly           bool
}

// BucketStatOptions - bucket stat.
type BucketStatOptions struct {
	bucket             string
	ignoreBucketExists bool
}

// ListOptions holds options for listing operation
type ListOptions struct {
	// Version-specific actions require a real ID, never an unversioned
	// fallback. Without recursion they address exactly one key.
	versionAction     bool
	Recursive         bool
	Incomplete        bool
	WithMetadata      bool
	WithOlderVersions bool
	WithDeleteMarkers bool
	ListZip           bool
	TimeRef           time.Time
	ShowDir           DirOpt
	Count             int
	IncludeEmptyDirs  bool
	mirrorTarget      bool
	cleanMirrorStages bool
	mirrorAnchor      *os.Root
	listMirrorParents bool
	skipMirrorErrors  bool
	skipMirrorBucket  func(string) bool
	allowMissingRoot  bool
	localBucketNames  set.StringSet
	mirrorNormNames   mirrorNormNames
	mirrorScan        *mirrorScan
}

// CopyOptions holds options for copying operation
type CopyOptions struct {
	mirrorReplay     *mirrorWrite
	ifNotExists      bool
	mirrorLocal      *mirrorPublication
	versionID        string
	sourceETag       string
	size             int64
	srcSSE, tgtSSE   encrypt.ServerSide
	metadata         map[string]string
	disableMultipart bool
	isPreserve       bool
	storageClass     string
}

// Client - client interface
type Client interface {
	// Common operations
	Stat(ctx context.Context, opts StatOptions) (content *ClientContent, err *probe.Error)
	List(ctx context.Context, opts ListOptions) <-chan *ClientContent

	// Bucket operations
	MakeBucket(ctx context.Context, region string, ignoreExisting, withLock bool) *probe.Error
	RemoveBucket(ctx context.Context, forceRemove bool) *probe.Error
	ListBuckets(ctx context.Context) ([]*ClientContent, *probe.Error)

	// Object lock config
	SetObjectLockConfig(ctx context.Context, mode minio.RetentionMode, validity uint64, unit minio.ValidityUnit) *probe.Error
	GetObjectLockConfig(ctx context.Context) (status string, mode minio.RetentionMode, validity uint64, unit minio.ValidityUnit, perr *probe.Error)

	// Access policy operations.
	GetAccess(ctx context.Context) (access, policyJSON string, err *probe.Error)
	GetAccessRules(ctx context.Context) (policyRules map[string]string, err *probe.Error)
	SetAccess(ctx context.Context, access string, isJSON bool) *probe.Error

	// I/O operations
	Copy(ctx context.Context, source string, opts CopyOptions, progress io.Reader) *probe.Error

	// Runs select expression on object storage on specific files.
	Select(ctx context.Context, expression string, sse encrypt.ServerSide, opts SelectObjectOpts) (io.ReadCloser, *probe.Error)

	// I/O operations with metadata.
	Get(ctx context.Context, opts GetOptions) (reader io.ReadCloser, content *ClientContent, err *probe.Error)
	Put(ctx context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (n int64, err *probe.Error)

	// Object Locking related API
	PutObjectRetention(ctx context.Context, versionID string, mode minio.RetentionMode, retainUntilDate time.Time, bypassGovernance bool) *probe.Error
	GetObjectRetention(ctx context.Context, versionID string) (minio.RetentionMode, time.Time, *probe.Error)
	PutObjectLegalHold(ctx context.Context, versionID string, hold minio.LegalHoldStatus) *probe.Error
	GetObjectLegalHold(ctx context.Context, versionID string) (minio.LegalHoldStatus, *probe.Error)

	// I/O operations with expiration
	ShareDownload(ctx context.Context, versionID string, expires time.Duration) (string, *probe.Error)
	ShareUpload(context.Context, bool, time.Duration, string) (string, map[string]string, *probe.Error)

	// Watch events
	Watch(ctx context.Context, options WatchOptions) (*WatchObject, *probe.Error)

	// Delete operations
	Remove(ctx context.Context, isIncomplete, isRemoveBucket, isBypass, isForceDel bool, contentCh <-chan *ClientContent) (errorCh <-chan RemoveResult)
	// GetURL returns back internal url
	GetURL() ClientURL
	AddUserAgent(app, version string)

	// Tagging operations
	GetTags(ctx context.Context, versionID string) (map[string]string, *probe.Error)
	SetTags(ctx context.Context, versionID, tags string) *probe.Error
	DeleteTags(ctx context.Context, versionID string) *probe.Error

	// Lifecycle operations
	GetLifecycle(ctx context.Context) (*lifecycle.Configuration, time.Time, *probe.Error)
	SetLifecycle(ctx context.Context, config *lifecycle.Configuration) *probe.Error

	// Versioning operations
	GetVersion(ctx context.Context) (minio.BucketVersioningConfiguration, *probe.Error)
	SetVersion(ctx context.Context, status string, prefixes []string, excludeFolders bool) *probe.Error
	// Replication operations
	GetReplication(ctx context.Context) (replication.Config, *probe.Error)
	SetReplication(ctx context.Context, cfg *replication.Config, opts replication.Options) *probe.Error
	RemoveReplication(ctx context.Context) *probe.Error
	GetReplicationMetrics(ctx context.Context) (replication.MetricsV2, *probe.Error)
	ResetReplication(ctx context.Context, before time.Duration, arn string) (replication.ResyncTargetsInfo, *probe.Error)
	ReplicationResyncStatus(ctx context.Context, arn string) (rinfo replication.ResyncTargetsInfo, err *probe.Error)

	// Encryption operations
	GetEncryption(ctx context.Context) (string, string, *probe.Error)
	SetEncryption(ctx context.Context, algorithm, kmsKeyID string) *probe.Error
	DeleteEncryption(ctx context.Context) *probe.Error
	// Bucket info operation
	GetBucketInfo(ctx context.Context) (BucketInfo, *probe.Error)

	// Restore an object
	Restore(ctx context.Context, versionID string, days int) *probe.Error

	// OD operations
	GetPart(ctx context.Context, part int) (io.ReadCloser, *probe.Error)
	PutPart(ctx context.Context, reader io.Reader, size int64, progress io.Reader, opts PutOptions) (n int64, err *probe.Error)

	// Cors operations
	GetBucketCors(ctx context.Context) (*cors.Config, *probe.Error)
	SetBucketCors(ctx context.Context, corsXML []byte) *probe.Error
	DeleteBucketCors(ctx context.Context) *probe.Error
}

// ClientContent - Content container for content metadata
type ClientContent struct {
	moveEntry    os.FileInfo   // lstat of a local move source, possibly a symlink.
	openedFile   os.FileInfo   // fstat of the file supplying a local GET, for conditional mv removal.
	uploadID     string        // multipart upload returned by an incomplete listing
	LocalID      *mirrorFileID `json:"-"` // Filesystem identity from the mirror inventory, including spilled plans.
	LocalEntries int64         `json:"-"` // Unfiltered directory entry count for local mirror previews.
	URL          ClientURL
	BucketName   string // only valid and set for client-type objectStorage
	Time         time.Time
	Size         int64
	Type         os.FileMode
	StorageClass string
	Metadata     map[string]string
	Tags         map[string]string
	UserMetadata map[string]string
	Checksum     map[string]string
	ETag         string
	Expires      time.Time

	Expiration       time.Time
	ExpirationRuleID string

	VersionID         string
	IsDeleteMarker    bool
	IsLatest          bool
	ReplicationStatus string

	Restore *minio.RestoreInfo

	Err *probe.Error
}

// Config - see http://docs.amazonwebservices.com/AmazonS3/latest/dev/index.html?RESTAuthentication.html
type Config struct {
	Alias             string
	AccessKey         string
	SecretKey         string
	SessionToken      string
	Signature         string
	HostURL           string
	AppName           string
	AppVersion        string
	Debug             bool
	Insecure          bool
	Lookup            minio.BucketLookupType
	Region            string
	ConnReadDeadline  time.Duration
	ConnWriteDeadline time.Duration
	UploadLimit       int64
	DownloadLimit     int64
	// Custom transports are used as supplied and bypass factory caches.
	Transport http.RoundTripper
}

func (config *Config) isTLS() bool {
	if stsEndpoint := env.Get("MC_STS_ENDPOINT_"+config.Alias, ""); stsEndpoint != "" {
		stsEndpointURL, err := url.Parse(stsEndpoint)
		if err != nil {
			return false
		}
		return isHostTLS(config) || stsEndpointURL.Scheme == "https"
	}
	return isHostTLS(config)
}

func (config *Config) initTransport() {
	settings := snapshotTransport(config, config.isTLS()).clone()
	config.Transport = config.wrapTransport(config.buildBaseTransport(settings), settings)
}

func (config *Config) buildBaseTransport(settings transportSettings) http.RoundTripper {
	transport := config.Transport
	if transport == nil {
		tr := &http.Transport{
			Proxy:                 func(r *http.Request) (*url.URL, error) { return settings.proxy(r.URL) },
			DialContext:           newCustomDialContextWithResolvers(config, settings.resolvers),
			MaxIdleConnsPerHost:   1024,
			WriteBufferSize:       32 << 10, // 32KiB moving up from 4KiB default
			ReadBufferSize:        32 << 10, // 32KiB moving up from 4KiB default
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 10 * time.Second,
			// Set this value so that the underlying transport round-tripper
			// doesn't try to auto decode the body of objects with
			// content-encoding set to `gzip`.
			//
			// Refer:
			//    https://golang.org/src/net/http/transport.go?h=roundTrip#L1843
			DisableCompression: true,
		}
		transport = endpointTLSTransport(tr, &tls.Config{
			RootCAs:            settings.rootCAs,
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: settings.key.tls && config.Insecure,
		})

		if len(settings.customHeader) > 0 {
			transport = &headerTransport{
				RoundTripper: transport,
				customHeader: settings.customHeader,
			}
		}
	}

	return limiter.New(config.UploadLimit, config.DownloadLimit, transport)
}

// A CONNECT tunnel to an HTTPS proxy has two TLS sessions. The endpoint's
// verification setting applies only to the session inside the tunnel.
func endpointTLSTransport(tr *http.Transport, cfg *tls.Config) http.RoundTripper {
	tr.TLSClientConfig = cfg
	if !cfg.InsecureSkipVerify || tr.Proxy == nil {
		return tr
	}
	proxied := tr.Clone()
	proxyTLS := cfg.Clone()
	proxyTLS.InsecureSkipVerify = false
	proxyTLS.ServerName = "" // The first TLS peer is the proxy.
	proxied.DialTLSContext = dialTLSOver(tr.DialContext, proxyTLS)
	return &httpsProxyTransport{direct: tr, proxied: proxied}
}

type httpsProxyTransport struct {
	direct, proxied *http.Transport
}

func (t *httpsProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := t.direct.Proxy(req)
	if err != nil {
		return nil, err
	}
	if proxy != nil && proxy.Scheme == "https" {
		return t.proxied.RoundTrip(req)
	}
	return t.direct.RoundTrip(req)
}

func (config *Config) wrapTransport(base http.RoundTripper, settings transportSettings) http.RoundTripper {
	transport := base
	if settings.key.trace {
		transport = httptracer.GetNewTraceTransport(newHTTPDebugTracer(), transport)
	} else if !config.Debug && settings.key.notify {
		transport = notifyExpiringTLS{transport: transport}
	}
	return gzhttp.Transport(transport)
}

// SelectObjectOpts - opts entered for select API
type SelectObjectOpts struct {
	InputSerOpts    map[string]map[string]string
	OutputSerOpts   map[string]map[string]string
	CompressionType minio.SelectCompressionType
}

type headerTransport struct {
	http.RoundTripper
	customHeader http.Header
}

func (h *headerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	maps.Copy(request.Header, h.customHeader)
	return h.RoundTripper.RoundTrip(request)
}
