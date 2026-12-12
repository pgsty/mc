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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/minio/mc/cmd/inventory"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func newInventoryTestClient(t *testing.T, server *httptest.Server) *S3Client {
	t.Helper()
	api, err := minio.New(server.Listener.Addr().String(), &minio.Options{
		Creds:     credentials.NewStaticV4("access", "secret", ""),
		Region:    "us-east-1",
		Transport: server.Client().Transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &S3Client{api: api}
}

func validInventoryConfiguration(id string) *inventory.Configuration {
	return &inventory.Configuration{
		Id:        id,
		IsEnabled: true,
		Destination: &inventory.Destination{S3BucketDestination: &inventory.S3BucketDestination{
			Format: inventory.FormatCSV,
			Bucket: "arn:minio:s3:::dest",
		}},
		Schedule:               &inventory.Schedule{Frequency: inventory.FrequencyDaily},
		IncludedObjectVersions: inventory.VersionsAll,
	}
}

func inventoryTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A PUT followed by a GET must round-trip the configuration over signed
// bucket-level ?inventory requests.
func TestInventoryRoundTrip(t *testing.T) {
	var putBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/bucket" || !q.Has("inventory") || q.Get("id") != "daily-all" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("Content-Type") != "application/xml" {
				t.Errorf("PUT Content-Type = %q, want application/xml", r.Header.Get("Content-Type"))
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
				t.Errorf("PUT Authorization = %q, want SigV4", r.Header.Get("Authorization"))
			}
			body, _ := io.ReadAll(r.Body)
			putBody = body
			if got := fmt.Sprintf("%x", sha256.Sum256(body)); r.Header.Get("X-Amz-Content-Sha256") != got {
				t.Errorf("X-Amz-Content-Sha256 = %q, want %q", r.Header.Get("X-Amz-Content-Sha256"), got)
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InventoryConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
				`<Id>daily-all</Id><IsEnabled>true</IsEnabled>`+
				`<Destination><S3BucketDestination><Format>CSV</Format><Bucket>arn:minio:s3:::dest</Bucket></S3BucketDestination></Destination>`+
				`<Schedule><Frequency>Daily</Frequency></Schedule>`+
				`<IncludedObjectVersions>All</IncludedObjectVersions></InventoryConfiguration>`)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := newInventoryTestClient(t, server)
	ctx := inventoryTestContext(t)

	if perr := client.PutBucketInventoryConfig(ctx, "bucket", "daily-all", validInventoryConfiguration("daily-all")); perr != nil {
		t.Fatalf("put: %v", perr)
	}
	if !strings.Contains(string(putBody), "<Id>daily-all</Id>") {
		t.Errorf("PUT body = %s, want configuration XML", putBody)
	}
	if !strings.Contains(string(putBody), `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`) {
		t.Errorf("PUT body = %s, want S3 namespace", putBody)
	}

	cfg, perr := client.GetBucketInventoryConfig(ctx, "bucket", "daily-all")
	if perr != nil {
		t.Fatalf("get: %v", perr)
	}
	if cfg.Id != "daily-all" || !cfg.IsEnabled {
		t.Errorf("configuration = %+v", cfg)
	}
	if cfg.Destination == nil || cfg.Destination.S3BucketDestination.Bucket != "arn:minio:s3:::dest" {
		t.Errorf("destination = %+v", cfg.Destination)
	}
}

// ListBucketInventoryConfigs must follow continuation tokens and return
// every page.
func TestInventoryListPagination(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/bucket" || !r.URL.Query().Has("inventory") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests++
		w.Header().Set("Content-Type", "application/xml")
		if requests == 1 {
			if r.URL.Query().Has("continuation-token") {
				t.Error("first page must not carry a continuation token")
			}
			_, _ = io.WriteString(w, `<ListInventoryConfigurationsResult>`+
				`<InventoryConfiguration><Id>one</Id><IsEnabled>true</IsEnabled>`+
				`<Destination><S3BucketDestination><Format>CSV</Format><Bucket>arn:minio:s3:::dest</Bucket></S3BucketDestination></Destination>`+
				`<Schedule><Frequency>Daily</Frequency></Schedule><IncludedObjectVersions>All</IncludedObjectVersions></InventoryConfiguration>`+
				`<IsTruncated>true</IsTruncated><NextContinuationToken>page2</NextContinuationToken>`+
				`</ListInventoryConfigurationsResult>`)
			return
		}
		if r.URL.Query().Get("continuation-token") != "page2" {
			t.Errorf("second page continuation-token = %q, want page2", r.URL.Query().Get("continuation-token"))
		}
		_, _ = io.WriteString(w, `<ListInventoryConfigurationsResult>`+
			`<InventoryConfiguration><Id>two</Id><IsEnabled>false</IsEnabled>`+
			`<Destination><S3BucketDestination><Format>CSV</Format><Bucket>arn:minio:s3:::dest</Bucket></S3BucketDestination></Destination>`+
			`<Schedule><Frequency>Weekly</Frequency></Schedule><IncludedObjectVersions>Current</IncludedObjectVersions></InventoryConfiguration>`+
			`<IsTruncated>false</IsTruncated>`+
			`</ListInventoryConfigurationsResult>`)
	}))
	defer server.Close()
	client := newInventoryTestClient(t, server)

	configs, perr := client.ListBucketInventoryConfigs(inventoryTestContext(t), "bucket")
	if perr != nil {
		t.Fatalf("list: %v", perr)
	}
	if len(configs) != 2 || configs[0].Id != "one" || configs[1].Id != "two" {
		t.Fatalf("configs = %+v, want one and two", configs)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2", requests)
	}
}

// S3 <Error> documents must surface as probe errors that carry the S3 code.
func TestInventoryErrorMapping(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchInventoryConfiguration</Code><Message>The specified configuration does not exist</Message></Error>`)
		case http.MethodDelete:
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := newInventoryTestClient(t, server)
	ctx := inventoryTestContext(t)

	_, perr := client.GetBucketInventoryConfig(ctx, "bucket", "missing")
	if perr == nil {
		t.Fatal("get of missing configuration succeeded")
	}
	if !isNoSuchInventoryConfiguration(perr) {
		t.Errorf("get error = %v, want NoSuchInventoryConfiguration", perr)
	}
	if !strings.Contains(perr.ToGoError().Error(), "NoSuchInventoryConfiguration") {
		t.Errorf("get error message = %q, want the S3 code", perr.ToGoError().Error())
	}

	perr = client.RemoveBucketInventoryConfig(ctx, "bucket", "daily-all")
	if perr == nil {
		t.Fatal("delete succeeded")
	}
	if isNoSuchInventoryConfiguration(perr) {
		t.Errorf("delete error = %v, must not match NoSuchInventoryConfiguration", perr)
	}
	if !strings.Contains(perr.ToGoError().Error(), "AccessDenied") {
		t.Errorf("delete error message = %q, want AccessDenied", perr.ToGoError().Error())
	}
}

// Invalid configurations must be rejected locally, before any request is
// issued.
func TestInventoryValidationBeforeRequest(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	client := newInventoryTestClient(t, server)
	ctx := inventoryTestContext(t)

	cfg := validInventoryConfiguration("bad")
	cfg.Destination.S3BucketDestination.Format = inventory.FormatParquet
	perr := client.PutBucketInventoryConfig(ctx, "bucket", "bad", cfg)
	if perr == nil {
		t.Fatal("parquet configuration accepted")
	}
	if !errors.Is(perr.ToGoError(), inventory.ErrFormatUnsupported) {
		t.Errorf("error = %v, want ErrFormatUnsupported", perr)
	}

	cfg = validInventoryConfiguration("bad2")
	cfg.Schedule = nil
	if perr := client.PutBucketInventoryConfig(ctx, "bucket", "bad2", cfg); perr == nil {
		t.Fatal("configuration without schedule accepted")
	}

	if requests != 0 {
		t.Errorf("requests = %d, want 0", requests)
	}
}
