// Copyright (c) 2015-2024 MinIO, Inc.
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

import "github.com/minio/cli"

// upload command flags.
var uploadFlags = append(globalFlags,
	cli.IntFlag{
		Name:  "issue",
		Usage: "SUBNET issue number to which the file is to be uploaded",
	},
	cli.StringFlag{
		Name:  "comment",
		Usage: "comment to be posted on the issue along with the file",
	},
	cli.BoolFlag{
		Name:  "enc",
		Usage: "accepted for compatibility; uploads are disabled in this build",
	},
	cli.BoolFlag{
		Name:   "dev",
		Usage:  "Development mode",
		Hidden: true,
	},
)

var supportUploadCmd = cli.Command{
	Name:            "upload",
	Usage:           "upload file to a SUBNET issue (disabled in this build)",
	Action:          mainSupportUpload,
	OnUsageError:    onUsageError,
	Before:          setGlobalsFromContext,
	Flags:           uploadFlags,
	HideHelpCommand: true,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] ALIAS FILE

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  Uploads to MinIO SUBNET are not available in this Silo build of mc.
  The command is retained for CLI compatibility and always exits with an error.

EXIT STATUS:
  1 - SUBNET services are disabled
`,
}

// mainSupportUpload is the handle for "mc support upload" command.
func mainSupportUpload(_ *cli.Context) error {
	return subnetDisabledExit()
}
