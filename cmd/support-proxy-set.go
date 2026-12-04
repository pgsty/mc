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

import "github.com/minio/cli"

var supportProxySetCmd = cli.Command{
	Name:            "set",
	Usage:           "configure the SUBNET proxy URL (disabled in this build)",
	Action:          mainSupportProxySet,
	OnUsageError:    onUsageError,
	Before:          setGlobalsFromContext,
	Flags:           globalFlags,
	HideHelpCommand: true,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] TARGET PROXY_URL

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
DESCRIPTION:
  This setting configures the outbound path a server uses to reach MinIO
  SUBNET. Since this Silo build disables SUBNET entirely, the command is
  retained for CLI compatibility and always exits with an error. Run
  'mcli support proxy remove ALIAS' to clear an existing proxy setting.

EXIT STATUS:
  1 - SUBNET services are disabled
`,
}

// mainSupportProxySet is the handle for "mc support proxy set" command.
func mainSupportProxySet(_ *cli.Context) error {
	// Setting a proxy configures the server's outbound path to SUBNET.
	// Removal stays available so operators can clear a legacy setting.
	return subnetDisabledExit()
}
