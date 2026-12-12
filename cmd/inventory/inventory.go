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

// Package inventory implements the S3 per-bucket storage-inventory
// configuration types used by the mcli inventory commands. It mirrors the
// wire format, validation rules, and canonical JSON representation of the
// silo server so the client can build request documents, parse responses,
// and reject invalid configurations before making a request.
package inventory

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	// MaxConfigurations is the maximum number of inventory configurations
	// allowed per bucket (AWS S3 limit).
	MaxConfigurations = 1000

	// MaxIDLen is the maximum length of an inventory configuration Id.
	MaxIDLen = 1000
)

// XMLNS is the S3 API XML namespace used in inventory documents.
const XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

// Valid Schedule Frequency values.
const (
	FrequencyDaily  = "Daily"
	FrequencyWeekly = "Weekly"
)

// Destination output formats.
const (
	FormatCSV     = "CSV"
	FormatParquet = "Parquet"
	FormatORC     = "ORC"
)

// Valid IncludedObjectVersions values.
const (
	VersionsAll     = "All"
	VersionsCurrent = "Current"
)

// Errors mapped by handlers to the API codes.
var (
	// ErrFormatUnsupported is returned when a configuration requests an
	// output format the server cannot generate.
	ErrFormatUnsupported = errors.New("inventory: unsupported output format")

	// ErrTooManyConfigurations is returned when a bucket already holds
	// MaxConfigurations inventory configurations.
	ErrTooManyConfigurations = errors.New("inventory: bucket already has the maximum number of inventory configurations")
)

// Configuration is a single S3 <InventoryConfiguration> document: the
// PutBucketInventoryConfiguration request body, the Get response, and one
// element of the List response.
type Configuration struct {
	XMLName                xml.Name     `xml:"InventoryConfiguration" json:"-"`
	XMLNS                  string       `xml:"xmlns,attr,omitempty" json:"-"`
	Id                     string       `xml:"Id" json:"Id"`
	IsEnabled              bool         `xml:"IsEnabled" json:"IsEnabled"`
	Destination            *Destination `xml:"Destination" json:"Destination"`
	Schedule               *Schedule    `xml:"Schedule" json:"Schedule"`
	Filter                 *Filter      `xml:"Filter,omitempty" json:"Filter,omitempty"`
	IncludedObjectVersions string       `xml:"IncludedObjectVersions" json:"IncludedObjectVersions"`
	OptionalFields         []string     `xml:"OptionalFields>Field" json:"OptionalFields,omitempty"`
}

// Destination wraps the S3 delivery target of an inventory configuration.
type Destination struct {
	XMLName             xml.Name             `xml:"Destination" json:"-"`
	S3BucketDestination *S3BucketDestination `xml:"S3BucketDestination" json:"S3BucketDestination"`
}

// S3BucketDestination describes where inventory reports are written.
type S3BucketDestination struct {
	XMLName    xml.Name    `xml:"S3BucketDestination" json:"-"`
	Format     string      `xml:"Format" json:"Format"`
	AccountId  string      `xml:"AccountId,omitempty" json:"AccountId,omitempty"`
	Bucket     string      `xml:"Bucket" json:"Bucket"`
	Prefix     string      `xml:"Prefix,omitempty" json:"Prefix,omitempty"`
	Encryption *Encryption `xml:"Encryption,omitempty" json:"Encryption,omitempty"`
}

// Encryption selects the server-side encryption applied to report objects.
// Exactly one of SSE-KMS or SSE-S3 may be set.
type Encryption struct {
	XMLName xml.Name `xml:"Encryption" json:"-"`
	SSEKMS  *SSEKMS  `xml:"SSE-KMS,omitempty" json:"SSE-KMS,omitempty"`
	SSES3   *SSES3   `xml:"SSE-S3,omitempty" json:"SSE-S3,omitempty"`
}

// SSEKMS is the SSE-KMS encryption variant carrying the key identifier.
type SSEKMS struct {
	XMLName xml.Name `xml:"SSE-KMS" json:"-"`
	KeyId   string   `xml:"KeyId" json:"KeyId"`
}

// SSES3 is the SSE-S3 (AWS-managed keys) encryption variant.
type SSES3 struct {
	XMLName xml.Name `xml:"SSE-S3" json:"-"`
}

// Schedule selects how often inventory reports are generated.
type Schedule struct {
	XMLName   xml.Name `xml:"Schedule" json:"-"`
	Frequency string   `xml:"Frequency" json:"Frequency"`
}

// Filter optionally restricts the inventory to keys with the given prefix.
type Filter struct {
	XMLName xml.Name `xml:"Filter" json:"-"`
	Prefix  string   `xml:"Prefix" json:"Prefix"`
}

// ParseDestinationBucket extracts the bucket name from an S3 destination ARN
// of the form arn:partition:s3:::bucket-name. The partition must be "aws" or
// "minio"; the region and account fields must be empty.
func ParseDestinationBucket(arnStr string) (string, error) {
	ps := strings.Split(arnStr, ":")
	if len(ps) != 6 || ps[0] != "arn" {
		return "", fmt.Errorf("inventory: invalid destination ARN %q", arnStr)
	}
	if ps[1] != "aws" && ps[1] != "minio" {
		return "", fmt.Errorf("inventory: invalid destination ARN partition %q", ps[1])
	}
	if ps[2] != "s3" {
		return "", fmt.Errorf("inventory: invalid destination ARN service %q", ps[2])
	}
	if ps[3] != "" || ps[4] != "" {
		return "", fmt.Errorf("inventory: destination ARN %q must not carry region or account fields", arnStr)
	}
	bucket := ps[5]
	if bucket == "" || strings.ContainsAny(bucket, "/ \t") {
		return "", fmt.Errorf("inventory: invalid destination bucket in ARN %q", arnStr)
	}
	return bucket, nil
}

// validOptionalFields is the set of OptionalFields <Field> values accepted by
// AWS S3 inventory configurations.
var validOptionalFields = map[string]bool{
	"Size":                            true,
	"LastModifiedDate":                true,
	"StorageClass":                    true,
	"ETag":                            true,
	"IsMultipartUploaded":             true,
	"ReplicationStatus":               true,
	"EncryptionStatus":                true,
	"ObjectLockRetainUntilDate":       true,
	"ObjectLockMode":                  true,
	"ObjectLockLegalHoldStatus":       true,
	"ObjectLockEventHoldStatus":       true,
	"ObjectLockEventHoldDuration":     true,
	"IntelligentTieringAccessTier":    true,
	"IntelligentTieringReferenceDate": true,
	"BucketKeyStatus":                 true,
	"ChecksumAlgorithm":               true,
	"ObjectAccessControlList":         true,
	"ObjectOwner":                     true,
	"LifecycleExpirationDate":         true,
}

// ValidOptionalField reports whether field is a valid S3 inventory optional
// field.
func ValidOptionalField(field string) bool {
	return validOptionalFields[field]
}

// Validate checks the configuration against the S3 constraints enforced by
// the silo server. It mirrors the server-side rules so invalid input is
// rejected before a request is made.
func (c *Configuration) Validate() error {
	if c == nil {
		return errors.New("inventory: nil configuration")
	}
	if !utf8.ValidString(c.Id) {
		return errors.New("inventory: Id must contain valid UTF-8")
	}
	if strings.TrimSpace(c.Id) == "" {
		return errors.New("inventory: Id must not be empty")
	}
	if utf8.RuneCountInString(c.Id) > MaxIDLen {
		return fmt.Errorf("inventory: Id exceeds the maximum length of %d characters", MaxIDLen)
	}
	if c.Destination == nil || c.Destination.S3BucketDestination == nil {
		return errors.New("inventory: Destination is required")
	}
	d := c.Destination.S3BucketDestination
	switch d.Format {
	case FormatCSV:
	case FormatParquet, FormatORC:
		return fmt.Errorf("%w: %s", ErrFormatUnsupported, d.Format)
	case "":
		return errors.New("inventory: Destination Format is required")
	default:
		return fmt.Errorf("inventory: unsupported Destination Format %q", d.Format)
	}
	if _, err := ParseDestinationBucket(d.Bucket); err != nil {
		return err
	}
	if enc := d.Encryption; enc != nil {
		if enc.SSEKMS != nil && enc.SSES3 != nil {
			return errors.New("inventory: Encryption must not set both SSE-KMS and SSE-S3")
		}
		if enc.SSEKMS != nil && strings.TrimSpace(enc.SSEKMS.KeyId) == "" {
			return errors.New("inventory: Encryption SSE-KMS requires a KeyId")
		}
	}
	if c.Schedule == nil {
		return errors.New("inventory: Schedule is required")
	}
	switch c.Schedule.Frequency {
	case FrequencyDaily, FrequencyWeekly:
	default:
		return fmt.Errorf("inventory: unsupported Schedule Frequency %q", c.Schedule.Frequency)
	}
	switch c.IncludedObjectVersions {
	case VersionsAll, VersionsCurrent:
	default:
		return fmt.Errorf("inventory: invalid IncludedObjectVersions %q (must be All or Current)", c.IncludedObjectVersions)
	}
	for _, f := range c.OptionalFields {
		if !validOptionalFields[f] {
			return fmt.Errorf("inventory: unsupported optional field %q", f)
		}
	}
	return nil
}

// ParseConfiguration parses a single <InventoryConfiguration> XML document:
// the PutBucketInventoryConfiguration request body and the Get response.
func ParseConfiguration(r io.Reader) (*Configuration, error) {
	var c Configuration
	dec := xml.NewDecoder(r)
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if err := ensureNoTrailingContent(dec); err != nil {
		return nil, err
	}
	return &c, nil
}

// ParseListResult parses a <ListInventoryConfigurationsResult> XML document.
func ParseListResult(r io.Reader) (*ListResult, error) {
	var lr ListResult
	dec := xml.NewDecoder(r)
	if err := dec.Decode(&lr); err != nil {
		return nil, err
	}
	if err := ensureNoTrailingContent(dec); err != nil {
		return nil, err
	}
	return &lr, nil
}

// ListResult is the <ListInventoryConfigurationsResult> document returned by
// ListBucketInventoryConfigurations.
type ListResult struct {
	XMLNS                 string          `xml:"xmlns,attr,omitempty" json:"-"`
	XMLName               xml.Name        `xml:"ListInventoryConfigurationsResult" json:"-"`
	Configurations        []Configuration `xml:"InventoryConfiguration" json:"InventoryConfiguration"`
	IsTruncated           bool            `xml:"IsTruncated" json:"IsTruncated"`
	ContinuationToken     string          `xml:"ContinuationToken,omitempty" json:"ContinuationToken,omitempty"`
	NextContinuationToken string          `xml:"NextContinuationToken,omitempty" json:"NextContinuationToken,omitempty"`
}

// ErrorResponse is the S3 <Error> document returned for failed requests.
type ErrorResponse struct {
	XMLName    xml.Name `xml:"Error" json:"-"`
	Code       string   `xml:"Code" json:"Code"`
	Message    string   `xml:"Message" json:"Message"`
	Resource   string   `xml:"Resource,omitempty" json:"Resource,omitempty"`
	RequestID  string   `xml:"RequestId,omitempty" json:"RequestId,omitempty"`
	HostID     string   `xml:"HostId,omitempty" json:"HostId,omitempty"`
	StatusCode int      `xml:"-" json:"-"`
}

// ParseErrorResponse parses an S3 <Error> XML document. It returns nil when
// body is empty or does not carry a recognizable <Error> element.
func ParseErrorResponse(body []byte) *ErrorResponse {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var er ErrorResponse
	dec := xml.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&er); err != nil {
		return nil
	}
	if er.Code == "" && er.Message == "" {
		return nil
	}
	return &er
}

// Error renders the S3 error as a single-line message.
func (e *ErrorResponse) Error() string {
	if e == nil {
		return ""
	}
	code, msg := e.Code, e.Message
	if code == "" && msg == "" {
		return ""
	}
	if code != "" && msg != "" {
		return code + ": " + msg
	}
	if code != "" {
		return code
	}
	return msg
}

// Marshal renders a single configuration as an XML document with the S3
// namespace, suitable for a PUT request body.
func (c *Configuration) Marshal() ([]byte, error) {
	c.XMLNS = XMLNS
	return xml.Marshal(c)
}

// ensureNoTrailingContent verifies that only whitespace and comments remain
// after the root element.
func ensureNoTrailingContent(dec *xml.Decoder) error {
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch tok := tok.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(tok)) == "" {
				continue
			}
		case xml.Comment, xml.ProcInst:
			continue
		}
		return errors.New("inventory: unexpected XML content after root element")
	}
}

// NormalizeFrequency rewrites a frequency value to its canonical
// capitalization, accepting case-insensitive input. Unknown values are
// returned unchanged so Validate can reject them.
func NormalizeFrequency(frequency string) string {
	switch {
	case strings.EqualFold(frequency, FrequencyDaily):
		return FrequencyDaily
	case strings.EqualFold(frequency, FrequencyWeekly):
		return FrequencyWeekly
	}
	return frequency
}

// NormalizeVersions rewrites an IncludedObjectVersions value to its canonical
// capitalization, accepting case-insensitive input. Unknown values are
// returned unchanged so Validate can reject them.
func NormalizeVersions(versions string) string {
	switch {
	case strings.EqualFold(versions, VersionsAll):
		return VersionsAll
	case strings.EqualFold(versions, VersionsCurrent):
		return VersionsCurrent
	}
	return versions
}

// NormalizeFormat rewrites a destination format value to its canonical
// capitalization, accepting case-insensitive input. Unknown values are
// returned unchanged so Validate can reject them.
func NormalizeFormat(format string) string {
	switch {
	case strings.EqualFold(format, FormatCSV):
		return FormatCSV
	case strings.EqualFold(format, FormatParquet):
		return FormatParquet
	case strings.EqualFold(format, FormatORC):
		return FormatORC
	}
	return format
}
