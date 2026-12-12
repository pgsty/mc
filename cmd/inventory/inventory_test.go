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

package inventory

import (
	"strings"
	"testing"
)

func TestParseDestinationBucket(t *testing.T) {
	testCases := []struct {
		arn     string
		bucket  string
		wantErr bool
	}{
		{arn: "arn:aws:s3:::reports", bucket: "reports"},
		{arn: "arn:minio:s3:::reports", bucket: "reports"},
		{arn: "arn:aws:s3:::bucket.with.dots", bucket: "bucket.with.dots"},
		{arn: "arn:aws:s3:us-east-1::reports", wantErr: true},
		{arn: "arn:aws:s3::123456789012:reports", wantErr: true},
		{arn: "arn:azure:s3:::reports", wantErr: true},
		{arn: "arn:aws:iam:::reports", wantErr: true},
		{arn: "arn:aws:s3:::", wantErr: true},
		{arn: "arn:aws:s3:::bad/name", wantErr: true},
		{arn: "reports", wantErr: true},
		{arn: "arn:aws:s3:::reports:extra", wantErr: true},
	}
	for i, tc := range testCases {
		bucket, err := ParseDestinationBucket(tc.arn)
		if tc.wantErr {
			if err == nil {
				t.Errorf("case %d: ParseDestinationBucket(%q) = %q, want error", i, tc.arn, bucket)
			}
			continue
		}
		if err != nil {
			t.Errorf("case %d: ParseDestinationBucket(%q) unexpected error: %v", i, tc.arn, err)
			continue
		}
		if bucket != tc.bucket {
			t.Errorf("case %d: ParseDestinationBucket(%q) = %q, want %q", i, tc.arn, bucket, tc.bucket)
		}
	}
}

func validConfig() *Configuration {
	return &Configuration{
		Id: "daily-report",
		Destination: &Destination{
			S3BucketDestination: &S3BucketDestination{
				Format: FormatCSV,
				Bucket: "arn:aws:s3:::reports",
			},
		},
		Schedule:               &Schedule{Frequency: FrequencyDaily},
		IncludedObjectVersions: VersionsAll,
	}
}

func TestConfigurationValidate(t *testing.T) {
	testCases := []struct {
		name    string
		mutate  func(*Configuration)
		wantErr string
	}{
		{name: "valid", mutate: func(*Configuration) {}},
		{name: "empty id", mutate: func(c *Configuration) { c.Id = " " }, wantErr: "Id must not be empty"},
		{name: "oversize id", mutate: func(c *Configuration) { c.Id = strings.Repeat("x", MaxIDLen+1) }, wantErr: "exceeds the maximum length"},
		{name: "missing destination", mutate: func(c *Configuration) { c.Destination = nil }, wantErr: "Destination is required"},
		{name: "missing s3 destination", mutate: func(c *Configuration) { c.Destination = &Destination{} }, wantErr: "Destination is required"},
		{name: "missing format", mutate: func(c *Configuration) { c.Destination.S3BucketDestination.Format = "" }, wantErr: "Format is required"},
		{name: "unknown format", mutate: func(c *Configuration) { c.Destination.S3BucketDestination.Format = "JSON" }, wantErr: "unsupported Destination Format"},
		{name: "parquet format", mutate: func(c *Configuration) { c.Destination.S3BucketDestination.Format = FormatParquet }, wantErr: "unsupported output format"},
		{name: "orc format", mutate: func(c *Configuration) { c.Destination.S3BucketDestination.Format = FormatORC }, wantErr: "unsupported output format"},
		{name: "bad destination arn", mutate: func(c *Configuration) { c.Destination.S3BucketDestination.Bucket = "reports" }, wantErr: "invalid destination ARN"},
		{name: "both encryption modes", mutate: func(c *Configuration) {
			c.Destination.S3BucketDestination.Encryption = &Encryption{SSEKMS: &SSEKMS{KeyId: "k"}, SSES3: &SSES3{}}
		}, wantErr: "both SSE-KMS and SSE-S3"},
		{name: "sse-kms without key id", mutate: func(c *Configuration) {
			c.Destination.S3BucketDestination.Encryption = &Encryption{SSEKMS: &SSEKMS{}}
		}, wantErr: "requires a KeyId"},
		{name: "sse-s3 valid", mutate: func(c *Configuration) {
			c.Destination.S3BucketDestination.Encryption = &Encryption{SSES3: &SSES3{}}
		}},
		{name: "missing schedule", mutate: func(c *Configuration) { c.Schedule = nil }, wantErr: "Schedule is required"},
		{name: "bad frequency", mutate: func(c *Configuration) { c.Schedule.Frequency = "Hourly" }, wantErr: "unsupported Schedule Frequency"},
		{name: "bad versions", mutate: func(c *Configuration) { c.IncludedObjectVersions = "Latest" }, wantErr: "invalid IncludedObjectVersions"},
		{name: "current versions", mutate: func(c *Configuration) { c.IncludedObjectVersions = VersionsCurrent }},
		{name: "bad optional field", mutate: func(c *Configuration) { c.OptionalFields = []string{"Nope"} }, wantErr: "unsupported optional field"},
		{name: "valid optional fields", mutate: func(c *Configuration) {
			c.OptionalFields = []string{"Size", "ETag", "LastModifiedDate"}
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want error %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %q, want error containing %q", err.Error(), tc.wantErr)
			}
		})
	}
	var nilCfg *Configuration
	if err := nilCfg.Validate(); err == nil {
		t.Fatal("Validate() on nil configuration = nil, want error")
	}
}

func TestConfigurationMarshalParseRoundTrip(t *testing.T) {
	cfg := validConfig()
	cfg.IsEnabled = true
	cfg.Filter = &Filter{Prefix: "logs/"}
	cfg.OptionalFields = []string{"Size", "ETag"}
	cfg.Destination.S3BucketDestination.Prefix = "reports/"
	cfg.Destination.S3BucketDestination.AccountId = "123456789012"
	cfg.Destination.S3BucketDestination.Encryption = &Encryption{SSEKMS: &SSEKMS{KeyId: "my-key"}}

	data, err := cfg.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error: %v", err)
	}
	if !strings.Contains(string(data), `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`) {
		t.Errorf("Marshal() output missing S3 namespace: %s", data)
	}

	parsed, err := ParseConfiguration(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("ParseConfiguration() error: %v", err)
	}
	if parsed.Id != cfg.Id {
		t.Errorf("Id = %q, want %q", parsed.Id, cfg.Id)
	}
	if !parsed.IsEnabled {
		t.Error("IsEnabled = false, want true")
	}
	if parsed.Filter == nil || parsed.Filter.Prefix != "logs/" {
		t.Errorf("Filter = %+v, want prefix logs/", parsed.Filter)
	}
	if len(parsed.OptionalFields) != 2 || parsed.OptionalFields[0] != "Size" || parsed.OptionalFields[1] != "ETag" {
		t.Errorf("OptionalFields = %v, want [Size ETag]", parsed.OptionalFields)
	}
	d := parsed.Destination.S3BucketDestination
	if d.Format != FormatCSV || d.Bucket != "arn:aws:s3:::reports" || d.Prefix != "reports/" || d.AccountId != "123456789012" {
		t.Errorf("destination = %+v", d)
	}
	if d.Encryption == nil || d.Encryption.SSEKMS == nil || d.Encryption.SSEKMS.KeyId != "my-key" {
		t.Errorf("Encryption = %+v, want SSE-KMS my-key", d.Encryption)
	}
	if parsed.Schedule == nil || parsed.Schedule.Frequency != FrequencyDaily {
		t.Errorf("Schedule = %+v", parsed.Schedule)
	}
	if parsed.IncludedObjectVersions != VersionsAll {
		t.Errorf("IncludedObjectVersions = %q", parsed.IncludedObjectVersions)
	}
	if err := parsed.Validate(); err != nil {
		t.Errorf("round-tripped configuration failed Validate(): %v", err)
	}
}

func TestParseConfigurationRejectsTrailingContent(t *testing.T) {
	doc := `<InventoryConfiguration><Id>x</Id></InventoryConfiguration><junk/>`
	if _, err := ParseConfiguration(strings.NewReader(doc)); err == nil {
		t.Fatal("ParseConfiguration() with trailing element = nil error, want error")
	}
}

func TestParseListResult(t *testing.T) {
	doc := `<ListInventoryConfigurationsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<InventoryConfiguration><Id>one</Id><IsEnabled>true</IsEnabled>` +
		`<Destination><S3BucketDestination><Format>CSV</Format><Bucket>arn:aws:s3:::reports</Bucket></S3BucketDestination></Destination>` +
		`<Schedule><Frequency>Daily</Frequency></Schedule><IncludedObjectVersions>All</IncludedObjectVersions></InventoryConfiguration>` +
		`<InventoryConfiguration><Id>two</Id><IsEnabled>false</IsEnabled>` +
		`<Destination><S3BucketDestination><Format>CSV</Format><Bucket>arn:aws:s3:::other</Bucket></S3BucketDestination></Destination>` +
		`<Schedule><Frequency>Weekly</Frequency></Schedule><IncludedObjectVersions>Current</IncludedObjectVersions>` +
		`<OptionalFields><Field>Size</Field></OptionalFields></InventoryConfiguration>` +
		`<IsTruncated>true</IsTruncated><NextContinuationToken>tok</NextContinuationToken></ListInventoryConfigurationsResult>`

	lr, err := ParseListResult(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("ParseListResult() error: %v", err)
	}
	if len(lr.Configurations) != 2 {
		t.Fatalf("got %d configurations, want 2", len(lr.Configurations))
	}
	if !lr.IsTruncated || lr.NextContinuationToken != "tok" {
		t.Errorf("pagination fields = %+v", lr)
	}
	c0, c1 := lr.Configurations[0], lr.Configurations[1]
	if c0.Id != "one" || !c0.IsEnabled || c0.Schedule.Frequency != FrequencyDaily {
		t.Errorf("first configuration = %+v", c0)
	}
	if c1.Id != "two" || c1.IsEnabled || len(c1.OptionalFields) != 1 || c1.OptionalFields[0] != "Size" {
		t.Errorf("second configuration = %+v", c1)
	}
}

func TestParseErrorResponse(t *testing.T) {
	er := ParseErrorResponse([]byte(`<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message><RequestId>1</RequestId></Error>`))
	if er == nil {
		t.Fatal("ParseErrorResponse() = nil, want error")
	}
	if er.Code != "NoSuchBucket" || !strings.Contains(er.Error(), "NoSuchBucket: The specified bucket does not exist") {
		t.Errorf("ErrorResponse = %+v (%q)", er, er.Error())
	}
	if er.RequestID != "1" {
		t.Errorf("RequestID = %q", er.RequestID)
	}

	if got := ParseErrorResponse(nil); got != nil {
		t.Errorf("ParseErrorResponse(nil) = %v, want nil", got)
	}
	if got := ParseErrorResponse([]byte("   ")); got != nil {
		t.Errorf("ParseErrorResponse(blank) = %v, want nil", got)
	}
	if got := ParseErrorResponse([]byte(`<NotError>hello</NotError>`)); got != nil {
		t.Errorf("ParseErrorResponse(non-error) = %v, want nil", got)
	}
	if got := ParseErrorResponse([]byte(`not xml at all`)); got != nil {
		t.Errorf("ParseErrorResponse(garbage) = %v, want nil", got)
	}
	var nilErr *ErrorResponse
	if nilErr.Error() != "" {
		t.Errorf("nil ErrorResponse.Error() = %q, want empty", nilErr.Error())
	}
}

func TestNormalize(t *testing.T) {
	if got := NormalizeFrequency("daily"); got != FrequencyDaily {
		t.Errorf("NormalizeFrequency(daily) = %q", got)
	}
	if got := NormalizeFrequency("WEEKLY"); got != FrequencyWeekly {
		t.Errorf("NormalizeFrequency(WEEKLY) = %q", got)
	}
	if got := NormalizeFrequency("hourly"); got != "hourly" {
		t.Errorf("NormalizeFrequency(hourly) = %q, want unchanged", got)
	}
	if got := NormalizeVersions("all"); got != VersionsAll {
		t.Errorf("NormalizeVersions(all) = %q", got)
	}
	if got := NormalizeVersions("CURRENT"); got != VersionsCurrent {
		t.Errorf("NormalizeVersions(CURRENT) = %q", got)
	}
	if got := NormalizeVersions("x"); got != "x" {
		t.Errorf("NormalizeVersions(x) = %q, want unchanged", got)
	}
	if got := NormalizeFormat("csv"); got != FormatCSV {
		t.Errorf("NormalizeFormat(csv) = %q", got)
	}
	if got := NormalizeFormat("Parquet"); got != FormatParquet {
		t.Errorf("NormalizeFormat(Parquet) = %q", got)
	}
	if got := NormalizeFormat("json"); got != "json" {
		t.Errorf("NormalizeFormat(json) = %q, want unchanged", got)
	}
}

func TestValidOptionalField(t *testing.T) {
	if !ValidOptionalField("Size") || !ValidOptionalField("ETag") {
		t.Error("known optional fields rejected")
	}
	if ValidOptionalField("Nope") || ValidOptionalField("") {
		t.Error("unknown optional fields accepted")
	}
}
