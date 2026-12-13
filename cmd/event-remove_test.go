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
	"flag"
	"testing"

	"github.com/minio/cli"
)

func TestEventRemoveScope(t *testing.T) {
	const bucket, arn = "local/bucket", "arn:minio:sqs::queue:webhook"
	for _, tc := range []struct {
		args  []string
		valid bool
	}{
		{[]string{bucket}, false},
		{[]string{bucket, ""}, false},
		{[]string{"--force", bucket, ""}, false},
		{[]string{"--force", bucket, arn}, false},
		{[]string{"--force", "--prefix", "reports/", bucket}, false},
		{[]string{"--force", "--suffix", ".gz", bucket}, false},
		{[]string{"--force", "--event", "put", bucket}, false},
		{[]string{"--event=", bucket, arn}, false},
		{[]string{"--force", bucket}, true},
		{[]string{bucket, arn}, true},
		{[]string{"--prefix", "reports/", "--event", "put", bucket, arn}, true},
	} {
		set := flag.NewFlagSet("remove", flag.ContinueOnError)
		for _, f := range eventRemoveFlags {
			f.Apply(set)
		}
		if err := set.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		ctx := cli.NewContext(cli.NewApp(), set, nil)
		if err := validateEventRemoveScope(ctx); (err == nil) != tc.valid {
			t.Errorf("event remove %q: valid=%v, err=%v", tc.args, tc.valid, err)
		}
	}
}

func TestEventRemoveEmptyARN(t *testing.T) {
	if err := new(S3Client).RemoveNotificationConfig(t.Context(), "", "", "", ""); err == nil {
		t.Fatal("accepted empty ARN")
	}
}
