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
	"archive/zip"
	"context"
	gojson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	humanize "github.com/dustin/go-humanize"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
	"github.com/pgsty/silo-pkg/v3/console"
)

var supportPerfFlags = append([]cli.Flag{
	cli.StringFlag{
		Name:  "size",
		Usage: "size of the object used for uploads/downloads",
		Value: "64MiB",
	},
	cli.BoolFlag{
		Name:  "verbose, v",
		Usage: "display per-server stats",
	},
	cli.StringFlag{
		Name:   "duration",
		Usage:  "requested measurement interval for net, site-replication, object and client tests",
		Value:  "10s",
		Hidden: true,
	},
	cli.IntFlag{
		Name:   "concurrent",
		Usage:  "number of concurrent requests per server",
		Value:  32,
		Hidden: true,
	},
	cli.StringFlag{
		Name:   "bucket",
		Usage:  "provide a custom bucket name to use (NOTE: bucket must be created prior)",
		Hidden: true, // Hidden for now.
	},
	cli.BoolFlag{
		Name:   "noclear",
		Usage:  "do not clear bucket after running object perf test",
		Hidden: true, // Hidden for now.
	},
	// Drive test specific flags.
	cli.StringFlag{
		Name:   "filesize",
		Usage:  "total amount of data read/written to each drive",
		Value:  "1GiB",
		Hidden: true,
	},
	cli.StringFlag{
		Name:   "blocksize",
		Usage:  "read/write block size",
		Value:  "4MiB",
		Hidden: true,
	},
	cli.BoolFlag{
		Name:   "serial",
		Usage:  "run tests on drive(s) one-by-one",
		Hidden: true,
	},
}, subnetCommonFlags...)

var supportPerfCmd = cli.Command{
	Name:            "perf",
	Usage:           "run performance tests against a SILO deployment",
	Action:          mainSupportPerf,
	OnUsageError:    onUsageError,
	Before:          setGlobalsFromContext,
	Flags:           supportPerfFlags,
	HideHelpCommand: true,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} [FLAGS] ALIAS
  {{.HelpName}} [FLAGS] TEST ALIAS

TESTS:
  The default suite runs net, drive, object and client in that order.
  It skips net when the server reports NotImplemented and drive when every
  drive reports "not implemented" with no throughput. Selecting either test
  explicitly makes that result an error. Other failures exit 1, including
  partial failures. Measurements already received are included in the report.
  Select site-replication explicitly to measure throughput between replicated sites.
  Incoming S3 requests wait during drive, object and distributed net measurements.

OUTPUT:
  --json writes one JSON document per test to stdout, in test order.
  Text mode saves a ZIP with a combined JSON report. Its optional "skipped"
  string lists all skipped tests in order, separated by "; ".

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
  1. Run the default suite on 'mysilo' and save a local ZIP
     {{.Prompt}} {{.HelpName}} mysilo

  2. Run only the upload test on an alias named 'client' and write JSON to stdout
     {{.Prompt}} {{.HelpName}} client client --json

  3. Run the default suite on that same alias
     {{.Prompt}} {{.HelpName}} client/
`,
}

// PerfTestOutput - stores the final output of performance test(s)
type PerfTestOutput struct {
	ObjectResults          *ObjTestResults             `json:"object,omitempty"`
	NetResults             *NetTestResults             `json:"network,omitempty"`
	SiteReplicationResults *SiteReplicationTestResults `json:"siteReplication,omitempty"`
	DriveResults           *DriveTestResults           `json:"drive,omitempty"`
	ClientResults          *ClientResult               `json:"client,omitempty"`
	Error                  string                      `json:"error,omitempty"`
	Skipped                string                      `json:"skipped,omitempty"`
}

// DriveTestResult - result of the drive performance test on a given endpoint
type DriveTestResult struct {
	Endpoint string             `json:"endpoint"`
	Perf     []madmin.DrivePerf `json:"perf,omitempty"`
	Error    string             `json:"error,omitempty"`
}

// DriveTestResults - results of drive performance test across all endpoints
type DriveTestResults struct {
	Results []DriveTestResult `json:"servers"`
}

// ObjTestResults - result of the object performance test
type ObjTestResults struct {
	ObjectSize int               `json:"objectSize"`
	Threads    int               `json:"threads"`
	PUTResults ObjPUTPerfResults `json:"PUT"`
	GETResults ObjGETPerfResults `json:"GET"`
}

// ObjStats - Object performance stats
type ObjStats struct {
	Throughput    uint64 `json:"throughput"`
	ObjectsPerSec uint64 `json:"objectsPerSec"`
}

// ObjStatServer - Server level object performance stats
type ObjStatServer struct {
	Endpoint string   `json:"endpoint"`
	Perf     ObjStats `json:"perf"`
	Error    string   `json:"error,omitempty"`
}

// ObjPUTPerfResults - Object PUT performance results
type ObjPUTPerfResults struct {
	Perf    ObjPUTStats     `json:"perf"`
	Servers []ObjStatServer `json:"servers"`
}

// ObjPUTStats - PUT stats of all the servers
type ObjPUTStats struct {
	Throughput    uint64         `json:"throughput"`
	ObjectsPerSec uint64         `json:"objectsPerSec"`
	Response      madmin.Timings `json:"responseTime"`
}

// ObjGETPerfResults - Object GET performance results
type ObjGETPerfResults struct {
	Perf    ObjGETStats     `json:"perf"`
	Servers []ObjStatServer `json:"servers"`
}

// ObjGETStats - GET stats of all the servers
type ObjGETStats struct {
	ObjPUTStats
	TTFB madmin.Timings `json:"ttfb,omitempty"`
}

// NetStats - Network performance stats
type NetStats struct {
	TX uint64 `json:"tx"`
	RX uint64 `json:"rx"`
}

// NetTestResult - result of the network performance test for given endpoint
type NetTestResult struct {
	Endpoint string   `json:"endpoint"`
	Perf     NetStats `json:"perf"`
	Error    string   `json:"error,omitempty"`
}

// NetTestResults - result of the network performance test across all endpoints
type NetTestResults struct {
	Results []NetTestResult `json:"servers"`
}

// ClientResult - result of the network from client to server
type ClientResult struct {
	BytesSent uint64 `json:"bytesSent"`
	TimeSpent int64  `json:"timeSpent"`
	Endpoint  string `json:"endpoint"`
	Error     string `json:"error"`
}

// SiteNetStats - status for siteNet
type SiteNetStats struct {
	TX              uint64        `json:"tx"` // transfer rate in bytes
	TXTotalDuration time.Duration `json:"txTotalDuration"`
	RX              uint64        `json:"rx"` // received rate in bytes
	RXTotalDuration time.Duration `json:"rxTotalDuration"`
	TotalConn       uint64        `json:"totalConn"`
}

// SiteReplicationTestNodeResult - result of the network performance test for site-replication
type SiteReplicationTestNodeResult struct {
	Endpoint string       `json:"endpoint"`
	Perf     SiteNetStats `json:"perf"`
	Error    string       `json:"error,omitempty"`
}

// SiteReplicationTestResults - result of the network performance test across all site-replication
type SiteReplicationTestResults struct {
	Results []SiteReplicationTestNodeResult `json:"servers"`
}

func objectTestVerboseResult(result *madmin.SpeedTestResult) (msg string) {
	msg += "PUT:\n"
	for _, node := range result.PUTStats.Servers {
		msg += fmt.Sprintf("   * %s: %s/s %s objs/s", node.Endpoint, humanize.IBytes(node.ThroughputPerSec), humanize.Comma(int64(node.ObjectsPerSec)))
		if node.Err != "" {
			msg += " Err: " + node.Err
		}
		msg += "\n"
	}

	msg += "GET:\n"
	for _, node := range result.GETStats.Servers {
		msg += fmt.Sprintf("   * %s: %s/s %s objs/s", node.Endpoint, humanize.IBytes(node.ThroughputPerSec), humanize.Comma(int64(node.ObjectsPerSec)))
		if node.Err != "" {
			msg += " Err: " + node.Err
		}
		msg += "\n"
	}

	return msg
}

func objectTestShortResult(result *madmin.SpeedTestResult) (msg string) {
	msg += fmt.Sprintf("Silo/MinIO %s, %d servers, %d drives, %s objects, %d threads",
		result.Version, result.Servers, result.Disks,
		humanize.IBytes(uint64(result.Size)), result.Concurrent)

	return msg
}

// String - dummy function to confirm to the 'message' interface. Not used.
func (p PerfTestOutput) String() string {
	return ""
}

// JSON - jsonified output of the perf tests
func (p PerfTestOutput) JSON() string {
	JSONBytes, e := json.MarshalIndent(p, "", "    ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON")
	return string(JSONBytes)
}

var errNoPerfSamples = errors.New("no measurements received")

func mainSupportPerf(ctx *cli.Context) error {
	args := ctx.Args()
	kind, isSubcommand := map[string]PerfTestType{
		"net":              NetPerfTest,
		"drive":            DrivePerfTest,
		"object":           ObjectPerfTest,
		"client":           ClientPerfTest,
		"site-replication": SiteReplicationPerfTest,
	}[args.First()]
	switch {
	case len(args) == 1 && !isSubcommand:
		return execSupportPerf(ctx, args[0], 0)
	case len(args) == 2 && isSubcommand:
		return execSupportPerf(ctx, args[1], kind)
	default:
		showCommandHelpAndExit(ctx, 1)
		return nil
	}
}

func convertDriveTestResult(dr madmin.DriveSpeedTestResult) DriveTestResult {
	return DriveTestResult{
		Endpoint: dr.Endpoint,
		Perf:     dr.DrivePerf,
		Error:    dr.Error,
	}
}

func convertDriveTestResults(driveResults []madmin.DriveSpeedTestResult) *DriveTestResults {
	if driveResults == nil {
		return nil
	}
	results := []DriveTestResult{}
	for _, dr := range driveResults {
		results = append(results, convertDriveTestResult(dr))
	}
	r := DriveTestResults{
		Results: results,
	}
	return &r
}

func convertClientResult(result *madmin.ClientPerfResult) *ClientResult {
	if result == nil || result.TimeSpent <= 0 {
		return nil
	}
	return &ClientResult{
		BytesSent: result.BytesSend,
		TimeSpent: result.TimeSpent,
		Endpoint:  result.Endpoint,
		Error:     result.Error,
	}
}

func convertSiteReplicationTestResults(netResults *madmin.SiteNetPerfResult) *SiteReplicationTestResults {
	if netResults == nil {
		return nil
	}
	results := []SiteReplicationTestNodeResult{}
	for _, nr := range netResults.NodeResults {
		results = append(results, SiteReplicationTestNodeResult{
			Endpoint: nr.Endpoint,
			Error:    nr.Error,
			Perf: SiteNetStats{
				TX:              nr.TX,
				TXTotalDuration: nr.TXTotalDuration,
				RX:              nr.RX,
				RXTotalDuration: nr.RXTotalDuration,
				TotalConn:       nr.TotalConn,
			},
		})
	}
	r := SiteReplicationTestResults{
		Results: results,
	}
	return &r
}

func convertNetTestResults(netResults *madmin.NetperfResult) *NetTestResults {
	if netResults == nil {
		return nil
	}
	results := []NetTestResult{}
	for _, nr := range netResults.NodeResults {
		results = append(results, NetTestResult{
			Endpoint: nr.Endpoint,
			Error:    nr.Error,
			Perf: NetStats{
				TX: nr.TX,
				RX: nr.RX,
			},
		})
	}
	r := NetTestResults{
		Results: results,
	}
	return &r
}

func convertObjStatServers(ss []madmin.SpeedTestStatServer) []ObjStatServer {
	out := []ObjStatServer{}
	for _, s := range ss {
		out = append(out, ObjStatServer{
			Endpoint: s.Endpoint,
			Perf: ObjStats{
				Throughput:    s.ThroughputPerSec,
				ObjectsPerSec: s.ObjectsPerSec,
			},
			Error: s.Err,
		})
	}
	return out
}

func convertPUTStats(stats madmin.SpeedTestStats) ObjPUTStats {
	return ObjPUTStats{
		Throughput:    stats.ThroughputPerSec,
		ObjectsPerSec: stats.ObjectsPerSec,
		Response:      stats.Response,
	}
}

func convertPUTResults(stats madmin.SpeedTestStats) ObjPUTPerfResults {
	return ObjPUTPerfResults{
		Perf:    convertPUTStats(stats),
		Servers: convertObjStatServers(stats.Servers),
	}
}

func convertGETResults(stats madmin.SpeedTestStats) ObjGETPerfResults {
	return ObjGETPerfResults{
		Perf: ObjGETStats{
			ObjPUTStats: convertPUTStats(stats),
			TTFB:        stats.TTFB,
		},
		Servers: convertObjStatServers(stats.Servers),
	}
}

func convertObjTestResults(objResult *madmin.SpeedTestResult) *ObjTestResults {
	if objResult == nil {
		return nil
	}
	result := ObjTestResults{
		ObjectSize: objResult.Size,
		Threads:    objResult.Concurrent,
	}
	result.PUTResults = convertPUTResults(objResult.PUTStats)
	result.GETResults = convertGETResults(objResult.GETStats)
	return &result
}

func updatePerfOutput(r PerfTestResult, out *PerfTestOutput) {
	var name string
	switch r.Type {
	case DrivePerfTest:
		name = "drive"
		out.DriveResults = convertDriveTestResults(r.DriveResult)
	case ObjectPerfTest:
		name = "object"
		out.ObjectResults = convertObjTestResults(r.ObjectResult)
	case NetPerfTest:
		name = "network"
		out.NetResults = convertNetTestResults(r.NetResult)
	case SiteReplicationPerfTest:
		name = "siteReplication"
		out.SiteReplicationResults = convertSiteReplicationTestResults(r.SiteReplicationResult)
	case ClientPerfTest:
		name = "client"
		out.ClientResults = convertClientResult(r.ClientResult)
	default:
		fatalIf(errDummy().Trace(), fmt.Sprintf("Invalid test type %d", r.Type))
	}
	if r.Skipped != "" {
		if out.Skipped != "" {
			out.Skipped += "; "
		}
		out.Skipped += r.Skipped
	}
	if r.Err != "" {
		if out.Error != "" {
			out.Error += "; "
		}
		out.Error += name + ": " + scrubSecretsFromOutput(r.Err)
	}
}

func convertPerfResult(r PerfTestResult) PerfTestOutput {
	out := PerfTestOutput{}
	updatePerfOutput(r, &out)
	return out
}

func convertPerfResults(results []PerfTestResult) PerfTestOutput {
	out := PerfTestOutput{}
	for _, r := range results {
		updatePerfOutput(r, &out)
	}
	return out
}

type perfTest struct {
	kind     PerfTestType
	query    url.Values
	duration time.Duration
}

func newPerfTest(cliCtx *cli.Context, kind PerfTestType) (perfTest, error) {
	t := perfTest{kind: kind, query: make(url.Values)}
	byteFlag := func(flag string) (uint64, error) {
		n, err := humanize.ParseBytes(cliCtx.String(flag))
		if err != nil {
			return 0, fmt.Errorf("%s: %w", flag, err)
		}
		if n == 0 {
			return 0, fmt.Errorf("%s must be positive", flag)
		}
		return n, nil
	}
	if kind == DrivePerfTest {
		for _, flag := range []string{"blocksize", "filesize"} {
			n, err := byteFlag(flag)
			if err != nil {
				return t, err
			}
			t.query.Set(flag, strconv.FormatUint(n, 10))
		}
		if cliCtx.Bool("serial") {
			t.query.Set("serial", "true")
		}
		return t, nil
	}
	dur, err := time.ParseDuration(cliCtx.String("duration"))
	if err != nil {
		return t, fmt.Errorf("duration: %w", err)
	}
	if dur <= 0 {
		return t, errors.New("duration must be positive")
	}
	t.duration = dur
	t.query.Set("duration", dur.String())
	if kind == ObjectPerfTest {
		size, err := byteFlag("size")
		if err != nil {
			return t, err
		}
		if size > math.MaxInt {
			return t, errors.New("object size is too large")
		}
		concurrent := cliCtx.Int("concurrent")
		if concurrent <= 0 {
			return t, errors.New("concurrency must be positive")
		}
		t.query.Set("size", strconv.FormatUint(size, 10))
		t.query.Set("concurrent", strconv.Itoa(concurrent))
		if !cliCtx.IsSet("concurrent") {
			t.query.Set("autotune", "true")
		} else if dur <= time.Second {
			return t, errors.New("fixed concurrency requires duration greater than one second")
		}
		if bucket := cliCtx.String("bucket"); bucket != "" {
			t.query.Set("bucket", bucket)
		}
		if cliCtx.Bool("noclear") {
			t.query.Set("noclear", "true")
		}
	}
	return t, nil
}

func (s *perfSession) collect(ctx context.Context, test perfTest, defaultRun bool, progress func(PerfTestResult)) PerfTestResult {
	m := perfMeasurement{result: PerfTestResult{Type: test.kind}, progress: progress}
	err := ctx.Err()
	if err == nil {
		switch test.kind {
		case NetPerfTest:
			err = s.net(ctx, test.query, defaultRun, &m)
		case DrivePerfTest:
			err = s.drive(ctx, test.query, defaultRun, &m)
		case ObjectPerfTest:
			err = s.object(ctx, test.query, &m)
		case SiteReplicationPerfTest:
			err = s.site(ctx, test.query, &m)
		case ClientPerfTest:
			err = s.client(ctx, test.duration, &m)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		m.problem("", perfErrorText(err, test.kind.Name()))
	}
	m.result.Err = strings.Join(m.reasons, "; ")
	m.result.Final = true
	return m.result
}

func (s *perfSession) interactive(ctx context.Context, cancel context.CancelFunc, test perfTest, defaultRun, verbose bool) PerfTestResult {
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := make(chan PerfTestResult)
	done := make(chan PerfTestResult, 1)
	send := func(r PerfTestResult) {
		select {
		case events <- r:
		case <-workerCtx.Done():
		}
	}
	ui := initSpeedTestUI()
	ui.result.Type = test.kind
	ui.cancel, ui.verbose = cancel, verbose
	ui.next = func() tea.Msg {
		select {
		case r := <-events:
			return r
		case <-workerCtx.Done():
			return nil
		}
	}
	p := tea.NewProgram(ui, tea.WithContext(ctx), tea.WithoutSignalHandler())
	go func() {
		r := s.collect(workerCtx, test, defaultRun, send)
		send(r)
		done <- r
	}()
	_, err := p.Run()
	stop()
	r := <-done
	if err != nil && ctx.Err() == nil {
		r.Err = strings.TrimSpace(r.Err + " " + scrubSecretsFromOutput(err.Error()))
	}
	return r
}

func execSupportPerf(cliCtx *cli.Context, target string, selected PerfTestType) error {
	kinds := []PerfTestType{NetPerfTest, DrivePerfTest, ObjectPerfTest, ClientPerfTest}
	defaultRun := selected == 0
	if !defaultRun {
		kinds = []PerfTestType{selected}
	}
	tests := make([]perfTest, 0, len(kinds))
	for _, kind := range kinds {
		test, err := newPerfTest(cliCtx, kind)
		fatalIf(probe.NewError(err), "Invalid performance test options")
		tests = append(tests, test)
	}
	session, err := newPerfSession(target)
	fatalIf(probe.NewError(err), "Unable to initialize admin client")
	ctx, cancel := context.WithCancel(globalContext)
	defer cancel()
	interactive, verbose := isInteractiveUI(), cliCtx.Bool("verbose")
	quiet := cliBoolFlag(cliCtx, "quiet")
	var results []PerfTestResult
	for _, test := range tests {
		if ctx.Err() != nil {
			return exitStatus(globalCancelExitStatus)
		}
		var r PerfTestResult
		if interactive {
			r = session.interactive(ctx, cancel, test, defaultRun, verbose)
		} else {
			r = session.collect(ctx, test, defaultRun, nil)
		}
		if ctx.Err() != nil {
			return exitStatus(globalCancelExitStatus)
		}
		results = append(results, r)
		switch {
		case globalJSON:
			printMsg(convertPerfResult(r))
		case !interactive && !quiet:
			ui := speedTestUI{result: r, verbose: verbose}
			console.Print(ui.View())
		case quiet && r.Skipped != "":
			fmt.Fprintln(os.Stderr, "Skipped:", r.Skipped)
		case quiet && r.Err != "":
			fmt.Fprintf(os.Stderr, "%s: %s\n", r.Type.Name(), r.Err)
		}
	}
	report := convertPerfResults(results)
	if !globalJSON {
		if ctx.Err() != nil {
			return exitStatus(globalCancelExitStatus)
		}
		alias, _ := url2Alias(target)
		info, err := session.clusterInfo(ctx, alias)
		if ctx.Err() != nil {
			return exitStatus(globalCancelExitStatus)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: omitting cluster.info: %s\n", scrubSecretsFromOutput(perfErrorText(err, "ServerInfo")))
		}
		name := fmt.Sprintf("%s-perf_%s", filepath.Clean(alias), UTCNow().Format("20060102150405"))
		if err := savePerfReport(report, name, info); err != nil {
			fmt.Fprintln(os.Stderr, scrubSecretsFromOutput(err.Error()))
			return exitStatus(globalErrorExitStatus)
		}
		console.Infof("Performance report saved at %s.zip\n", name)
	}
	if report.Error != "" {
		return exitStatus(globalErrorExitStatus)
	}
	return nil
}

func (s *perfSession) clusterInfo(parent context.Context, alias string) (*ClusterRegistrationInfo, error) {
	ctx, cancel := context.WithTimeout(parent, perfPhaseGrace)
	defer cancel()
	s.identity.ctx = ctx
	info, err := s.admin.ServerInfo(ctx)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(info.Servers) == 0 {
		return nil, errors.New("ServerInfo returned no servers")
	}
	reg := GetClusterRegInfo(info, alias)
	return &reg, nil
}

func writeJSONObjToZip(zipWriter *zip.Writer, obj any, filename string) error {
	writer, err := zipWriter.Create(filename)
	if err != nil {
		return err
	}
	return gojson.NewEncoder(writer).Encode(obj)
}

func writePerfArchive(dst io.WriteCloser, report PerfTestOutput, name string, info *ClusterRegistrationInfo) error {
	z := zip.NewWriter(dst)
	err := writeJSONObjToZip(z, report, name+".json")
	if err == nil && info != nil {
		err = writeJSONObjToZip(z, info, "cluster.info")
	}
	return errors.Join(err, z.Close(), dst.Close())
}

func savePerfReport(report PerfTestOutput, name string, info *ClusterRegistrationInfo) error {
	tmp, err := os.CreateTemp("", "mc-perf-*.zip")
	if err != nil {
		return err
	}
	if err = writePerfArchive(tmp, report, filepath.Base(name), info); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("writing performance report: %w", err)
	}
	dest := name + ".zip"
	if err = moveFileWithFlags(tmp.Name(), dest, os.O_EXCL); err != nil {
		return fmt.Errorf("unable to move %s to %s: %w", tmp.Name(), dest, err)
	}
	return nil
}
