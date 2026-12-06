package cmd

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/dustin/go-humanize"
	"github.com/minio/cli"
	json "github.com/minio/colorjson"
	"github.com/minio/madmin-go/v3"
	"github.com/minio/mc/pkg/probe"
	"github.com/olekukonko/tablewriter"
)

var batchStatusCmd = cli.Command{
	Name:            "status",
	Usage:           "summarize job events on Silo/MinIO server in real-time",
	Action:          mainBatchStatus,
	OnUsageError:    onUsageError,
	Before:          setGlobalsFromContext,
	Flags:           globalFlags,
	HideHelpCommand: true,
	CustomHelpTemplate: `NAME:
  {{.HelpName}} - {{.Usage}}

USAGE:
  {{.HelpName}} TARGET JOBID

DESCRIPTION:
  Watch an existing job until it completes or fails. Missing live metrics are
  reported as pending. After 30 seconds without job metrics, or if the stream
  ends, check the saved status and report an error if no terminal result exists.
  Individual status requests time out after 10 seconds.

  A retrieved complete, complete-with-skips, or failed result exits 0; inspect
  "status" and the skip counters for the job outcome. A paused job is waiting
  for server retry and is not terminal. Details are read from live metrics
  when available; otherwise saved details are refreshed every five seconds
  and at the terminal result. Unconfirmed terminal details are reported
  explicitly. An unavailable or missing job status exits nonzero.
  Retry this status command to resume observation of a queued or paused job.

FLAGS:
  {{range .VisibleFlags}}{{.}}
  {{end}}
EXAMPLES:
   1. Display current in-progress JOB events.
      {{.Prompt}} {{.HelpName}} mysilo/ KwSysDpxcBU9FNhGkn2dCf
`,
}

// batchJobStatusMessage container for batch job status messages
type batchJobStatusMessage struct {
	Status             string              `json:"status"`
	Metric             madmin.JobMetric    `json:"metric"`
	Details            *batchStatusDetails `json:"details,omitempty"`
	DetailsUnavailable string              `json:"detailsUnavailable,omitempty"`
}

// batchStatusDetails is the additive part of SILO's persisted batch status
// response. It is kept separate from madmin.JobMetric so the client remains
// compatible with older madmin-go and upstream servers.
type batchStatusDetails struct {
	VersionsSkippedLocked int64  `json:"versionsSkippedLocked,omitempty"`
	KeysRefused           int64  `json:"keysRefused,omitempty"`
	FailureReason         string `json:"failureReason,omitempty"`
	PausedReason          string `json:"pausedReason,omitempty"`
}

func (d batchStatusDetails) empty() bool {
	return d.VersionsSkippedLocked == 0 && d.KeysRefused == 0 &&
		d.FailureReason == "" && d.PausedReason == ""
}

type batchStatusMetric struct {
	madmin.JobMetric
	batchStatusDetails
	detailsPresent bool
}

type batchRealtimeMetrics struct {
	madmin.RealtimeMetrics
	Aggregated struct {
		BatchJobs *batchLiveJobs `json:"batchJobs,omitempty"`
	} `json:"aggregated"`
}

type batchLiveJobs struct {
	Jobs map[string]batchStatusMetric
}

func (metric *batchStatusMetric) UnmarshalJSON(data []byte) error {
	type plainMetric batchStatusMetric
	var decoded plainMetric
	wire := struct {
		*plainMetric
		VersionsSkippedLocked *int64 `json:"versionsSkippedLocked"`
	}{plainMetric: &decoded}
	if err := stdjson.Unmarshal(data, &wire); err != nil {
		return err
	}
	*metric = batchStatusMetric(decoded)
	if wire.VersionsSkippedLocked != nil {
		metric.VersionsSkippedLocked = *wire.VersionsSkippedLocked
	}
	metric.detailsPresent = wire.VersionsSkippedLocked != nil || !metric.empty()
	return nil
}

// JSON jsonified batchJobStatusMessage message
func (c batchJobStatusMessage) JSON() string {
	batchJobStatusMessageBytes, e := json.MarshalIndent(c, "", " ")
	fatalIf(probe.NewError(e), "Unable to marshal into JSON.")

	return string(batchJobStatusMessageBytes)
}

func (c batchJobStatusMessage) String() string {
	if c.Status == "pending" {
		return fmt.Sprintf("Job %s: pending (waiting for live metrics; the job may be queued)", c.Metric.JobID)
	}
	ui := initBatchJobMetricsUI(c.Metric.JobID)
	ui.metric, ui.status, ui.details, ui.quitting = c.Metric, c.Status, c.Details, true
	ui.detailsUnavailable = c.DetailsUnavailable
	return ui.View()
}

// checkBatchStatusSyntax - validate all the passed arguments
func checkBatchStatusSyntax(ctx *cli.Context) {
	if len(ctx.Args()) != 2 {
		showCommandHelpAndExit(ctx, 1) // last argument is exit code
	}
}

func mainBatchStatus(ctx *cli.Context) error {
	checkBatchStatusSyntax(ctx)

	aliasedURL := ctx.Args().Get(0)
	jobID := ctx.Args().Get(1)

	// Create a new MinIO Admin Client
	client, err := newAdminClient(aliasedURL)
	fatalIf(err.Trace(aliasedURL), "Unable to initialize admin client.")

	ctxt, cancel := context.WithCancel(globalContext)
	defer cancel()

	useUI := isInteractiveUI()
	if !useUI {
		e := watchBatchJobStatus(ctxt, client, jobID, batchStatusIdleTimeout, func(msg batchJobStatusMessage) {
			printMsg(msg)
		})
		fatalIf(probe.NewError(e).Trace(ctx.Args()...), "Unable to get current batch status")
		return nil
	}

	model := initBatchJobMetricsUI(jobID)
	ui := tea.NewProgram(model, tea.WithContext(ctxt), tea.WithoutSignalHandler())
	result := make(chan error, 1)
	go func() {
		e := watchBatchJobStatus(ctxt, client, jobID, batchStatusIdleTimeout, func(msg batchJobStatusMessage) {
			ui.Send(msg)
		})
		result <- e
		ui.Send(batchJobStatusDoneMsg{})
	}()
	_, e := ui.Run()
	cancel()
	statusErr := <-result
	if model.canceled {
		return cli.NewExitError("Batch status observation canceled", globalCancelExitStatus)
	}
	fatalIf(probe.NewError(e).Trace(aliasedURL), "Unable to display batch status")
	fatalIf(probe.NewError(statusErr).Trace(ctx.Args()...), "Unable to get current batch status")
	return nil
}

const (
	batchStatusRequestTimeout      = 10 * time.Second
	batchStatusIdleTimeout         = 30 * time.Second
	batchStatusDetailsPollInterval = 5 * time.Second
)

func batchStatusLabel(job madmin.JobMetric, details *batchStatusDetails) string {
	if job.Failed {
		return "failed"
	}
	if job.Complete {
		if details != nil && (details.VersionsSkippedLocked != 0 || details.KeysRefused != 0) {
			return "complete-with-skips"
		}
		return "complete"
	}
	if details != nil && details.PausedReason != "" {
		return "paused"
	}
	return "in-progress"
}

func newBatchStatusMessage(job madmin.JobMetric, details *batchStatusDetails) batchJobStatusMessage {
	if details != nil && details.empty() {
		details = nil
	}
	return batchJobStatusMessage{
		Status:  batchStatusLabel(job, details),
		Metric:  job,
		Details: details,
	}
}

func describeBatchStatus(ctx context.Context, client *madmin.AdminClient, jobID string) error {
	ctx, cancel := context.WithTimeout(ctx, batchStatusRequestTimeout)
	defer cancel()
	_, err := client.DescribeBatchJob(ctx, jobID)
	return err
}

func loadBatchStatus(ctx context.Context, client *madmin.AdminClient, jobID string) (madmin.JobMetric, *batchStatusDetails, error) {
	resp, err := executeAdminRequest(ctx, client, http.MethodGet, madmin.RequestData{
		QueryValues: url.Values{"jobId": {jobID}},
		RelPath:     "/v3/status-job",
	}, "batch status")
	if err != nil {
		return madmin.JobMetric{}, nil, err
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, 1<<20, "batch status")
	if err != nil {
		return madmin.JobMetric{}, nil, err
	}
	var status struct {
		LastMetric batchStatusMetric `json:"LastMetric"`
	}
	decoder := stdjson.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&status); err != nil {
		return madmin.JobMetric{}, nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return madmin.JobMetric{}, nil, errors.New("unexpected data after batch status response")
	}
	details := status.LastMetric.batchStatusDetails
	if details.empty() {
		return status.LastMetric.JobMetric, nil, nil
	}
	return status.LastMetric.JobMetric, &details, nil
}

func readBatchLiveMetrics(ctx context.Context, client *madmin.AdminClient, jobID string, emit func(batchRealtimeMetrics)) error {
	resp, err := executeAdminRequest(ctx, client, http.MethodGet, madmin.RequestData{
		RelPath: "/v3/metrics",
		QueryValues: url.Values{
			"types":    {strconv.FormatUint(uint64(madmin.MetricsBatchJobs), 10)},
			"n":        {"0"},
			"interval": {time.Second.String()},
			"by-jobID": {jobID},
		},
	}, "batch metrics")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	decoder := stdjson.NewDecoder(resp.Body)
	for {
		var sample batchRealtimeMetrics
		if err := decoder.Decode(&sample); err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		emit(sample)
		if sample.Final {
			return nil
		}
	}
}

// A metric and its extra fields form one snapshot. Never attach an earlier
// pause or partial counts to newer live progress, or replace a live terminal
// result with a saved nonterminal result.
//
// The server publishes the live metric from a copy it takes before it stamps
// and persists the job, so the live timestamp never exceeds the saved one and
// usually lags it until the job makes further progress, while the live
// counters are the ones that move. While the job runs, the live sample is
// therefore the progress and the saved status only contributes its details,
// such as a pause reason. A saved terminal snapshot is always reported as
// saved, with its details.
func batchStatusSnapshotMessage(live, persisted madmin.JobMetric, details *batchStatusDetails) (batchJobStatusMessage, bool) {
	if persisted.JobID == "" || live.JobID != "" && persisted.JobID != live.JobID || persisted.LastUpdate.Before(live.LastUpdate) || persisted.Complete && persisted.Failed {
		return newBatchStatusMessage(live, nil), false
	}
	if (live.Complete || live.Failed) && (persisted.Complete != live.Complete || persisted.Failed != live.Failed) {
		return newBatchStatusMessage(live, nil), false
	}
	metric := persisted
	if live.JobID != "" && !persisted.Complete && !persisted.Failed {
		metric = live
	}
	return newBatchStatusMessage(metric, details), true
}

// newestBatchMetric returns the metric with the later timestamp, or a when
// they tie.
func newestBatchMetric(a, b madmin.JobMetric) madmin.JobMetric {
	if b.LastUpdate.After(a.LastUpdate) {
		return b
	}
	return a
}

func savedStatusSupersedesTerminal(saved, live madmin.JobMetric) bool {
	return saved.JobID == live.JobID && !saved.Complete && !saved.Failed && saved.LastUpdate.After(live.LastUpdate)
}

// A saved running status can be stamped after live progress. It does, however,
// rule out a terminal result that predates it, including one seen by a probe.
func liveBatchStatusMessage(ctx context.Context, client *madmin.AdminClient, metric batchStatusMetric, saved *batchStatusDetailsResult) (batchJobStatusMessage, bool) {
	live := metric.JobMetric
	terminal := live.Complete || live.Failed
	if terminal && savedStatusSupersedesTerminal(saved.metric, live) {
		return batchJobStatusMessage{}, false
	}
	if !terminal && metric.detailsPresent {
		return newBatchStatusMessage(live, &metric.batchStatusDetails), true
	}
	if !terminal {
		msg, _ := batchStatusSnapshotMessage(live, saved.metric, saved.details)
		return msg, true
	}

	requestCtx, cancel := context.WithTimeout(ctx, batchStatusRequestTimeout)
	persisted, details, err := loadBatchStatus(requestCtx, client, live.JobID)
	cancel()
	if err == nil && savedStatusSupersedesTerminal(persisted, live) {
		*saved = batchStatusDetailsResult{metric: persisted, details: details}
		return batchJobStatusMessage{}, false
	}
	if metric.detailsPresent {
		return newBatchStatusMessage(live, &metric.batchStatusDetails), true
	}

	msg, valid := batchStatusSnapshotMessage(live, persisted, details)
	if err != nil || !valid {
		msg = newBatchStatusMessage(live, nil)
		msg.DetailsUnavailable = "saved details unavailable; skip counts and reasons could not be confirmed"
	}
	return msg, true
}

type batchStatusDetailsResult struct {
	metric  madmin.JobMetric
	details *batchStatusDetails
	err     error
}

// pollBatchStatusDetails refreshes fields that are intentionally absent from
// madmin's realtime metric type. It is best effort: a live stream remains the
// source of truth when a compatible status endpoint is unavailable.
func pollBatchStatusDetails(ctx context.Context, client *madmin.AdminClient, jobID string) (<-chan batchStatusDetailsResult, <-chan struct{}) {
	results := make(chan batchStatusDetailsResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(results)
		ticker := time.NewTicker(batchStatusDetailsPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				requestCtx, cancel := context.WithTimeout(ctx, batchStatusRequestTimeout)
				metric, details, err := loadBatchStatus(requestCtx, client, jobID)
				cancel()
				select {
				case results <- batchStatusDetailsResult{metric: metric, details: details, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return results, done
}

// watchBatchJobStatus observes only existing jobs. Missing telemetry is not a
// terminal job state; a bounded gap is resolved against the persisted status.
func watchBatchJobStatus(ctx context.Context, client *madmin.AdminClient, jobID string, idleTimeout time.Duration, emit func(batchJobStatusMessage)) error {
	err := describeBatchStatus(ctx, client, jobID)
	if madmin.ToErrorResponse(err).Code == "XMinioAdminNoSuchJob" {
		return batchStatusFallback(ctx, client, jobID, madmin.JobMetric{}, true, errors.New("no active job definition"), emit)
	}
	if err != nil {
		return fmt.Errorf("unable to describe job %q: %w", jobID, err)
	}

	streamCtx, cancel := context.WithCancel(ctx)
	samples := make(chan batchRealtimeMetrics)
	result := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		result <- readBatchLiveMetrics(streamCtx, client, jobID, func(sample batchRealtimeMetrics) {
			select {
			case samples <- sample:
			case <-streamCtx.Done():
			}
		})
	}()
	detailCtx, cancelDetails := context.WithCancel(streamCtx)
	detailResults, detailDone := pollBatchStatusDetails(detailCtx, client, jobID)
	defer func() {
		cancel()
		cancelDetails()
		<-stopped
		<-detailDone
	}()

	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	definitionCheck := time.NewTicker(idleTimeout)
	defer definitionCheck.Stop()
	pending := false
	var liveMetric madmin.JobMetric
	var liveDetails bool
	var saved batchStatusDetailsResult
	var cause error
	var missingDefinition bool
observe:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-definitionCheck.C:
			if liveMetric.JobID != "" {
				err := describeBatchStatus(streamCtx, client, jobID)
				if err != nil {
					missingDefinition = madmin.ToErrorResponse(err).Code == "XMinioAdminNoSuchJob"
					cause = fmt.Errorf("checking active job definition: %w", err)
					break observe
				}
			}
		case <-timer.C:
			cause = fmt.Errorf("no live metrics for job %q for %s", jobID, idleTimeout)
			break observe
		case err := <-result:
			if err == nil {
				err = errors.New("metrics stream ended before a terminal job status")
			} else {
				err = fmt.Errorf("live metrics stream failed: %w", err)
			}
			cause = err
			break observe
		case detail, ok := <-detailResults:
			if !ok {
				detailResults = nil
				continue
			}
			if liveDetails || detail.err != nil || detail.metric.JobID != jobID || detail.metric.LastUpdate.Before(saved.metric.LastUpdate) {
				continue
			}
			msg, valid := batchStatusSnapshotMessage(liveMetric, detail.metric, detail.details)
			if !valid {
				continue
			}
			previous := saved
			saved = detail
			// The saved snapshot does not advance the live floor: the live
			// stream is stamped before the job is saved, so its samples
			// legitimately carry an older timestamp than the saved status,
			// and they must keep flowing (and keep the idle timer reset)
			// after a poll. A saved terminal result is final whether or not
			// it carries details.
			if msg.Metric.Complete || msg.Metric.Failed {
				emit(msg)
				return nil
			}
			if detail.details == nil && previous.details == nil {
				continue
			}
			emit(msg)
		case sample := <-samples:
			metric, found := batchStatusMetric{}, false
			if sample.Aggregated.BatchJobs != nil {
				metric, found = sample.Aggregated.BatchJobs.Jobs[jobID]
			}
			job := metric.JobMetric
			if found && job.JobID != jobID {
				cause = fmt.Errorf("live metrics returned job ID %q instead of %q", job.JobID, jobID)
				break observe
			}
			if found && job.Complete && job.Failed {
				cause = errors.New("live metrics report both complete and failed")
				break observe
			}
			var msg batchJobStatusMessage
			var accepted bool
			if found && !job.LastUpdate.Before(liveMetric.LastUpdate) {
				msg, accepted = liveBatchStatusMessage(streamCtx, client, metric, &saved)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			if accepted {
				liveMetric = job
				liveDetails = metric.detailsPresent
				if liveDetails {
					cancelDetails()
				}
				emit(msg)
				if msg.Metric.Complete || msg.Metric.Failed {
					return nil
				}
				pending = false
				timer.Reset(idleTimeout)
			} else if !found && !pending {
				emit(batchJobStatusMessage{Status: "pending", Metric: madmin.JobMetric{JobID: jobID}})
				pending = true
			}
			if len(sample.Errors) > 0 {
				cause = fmt.Errorf("batch metrics unavailable: %s", strings.Join(sample.Errors, "; "))
				break observe
			}
			if sample.Final {
				cause = errors.New("metrics stream ended before a terminal job status")
				break observe
			}
		}
	}
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The saved status read now must not be older than anything already
	// observed, from the live stream or from an earlier poll.
	return batchStatusFallback(ctx, client, jobID, newestBatchMetric(liveMetric, saved.metric), missingDefinition, cause, emit)
}

func batchStatusFallback(ctx context.Context, client *madmin.AdminClient, jobID string, observed madmin.JobMetric, missingDefinition bool, cause error, emit func(batchJobStatusMessage)) error {
	statusCtx, cancel := context.WithTimeout(ctx, batchStatusRequestTimeout)
	job, details, err := loadBatchStatus(statusCtx, client, jobID)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		if job.JobID != jobID {
			return fmt.Errorf("job %q status unavailable: %w; persisted status returned job ID %q", jobID, cause, job.JobID)
		}
		if job.LastUpdate.Before(observed.LastUpdate) {
			return fmt.Errorf("job %q status unavailable: %w; persisted status is older than observed progress, retry batch status", jobID, cause)
		}
		if job.Complete && job.Failed {
			return fmt.Errorf("job %q status unavailable: %w; persisted status reports both complete and failed", jobID, cause)
		}
		if missingDefinition && !job.Complete && !job.Failed {
			return fmt.Errorf("job %q has no active definition or terminal report (canceled or expired): %w", jobID, cause)
		}
		emit(newBatchStatusMessage(job, details))
		if job.Complete || job.Failed {
			return nil
		}
		return fmt.Errorf("job %q status unavailable: %w; persisted status is still %s, retry batch status", jobID, cause, batchStatusLabel(job, details))
	}
	if madmin.ToErrorResponse(err).Code == "XMinioAdminNoSuchJob" {
		if !missingDefinition {
			describeErr := describeBatchStatus(ctx, client, jobID)
			missingDefinition = madmin.ToErrorResponse(describeErr).Code == "XMinioAdminNoSuchJob"
			if describeErr != nil && !missingDefinition {
				return fmt.Errorf("job %q status unavailable: %w", jobID, errors.Join(cause, err, describeErr))
			}
		}
		if missingDefinition {
			return fmt.Errorf("job %q is missing or expired: %w", jobID, errors.Join(cause, err))
		}
		return fmt.Errorf("job %q exists but its status is unavailable (it may be queued): %w; retry batch status", jobID, cause)
	}
	return fmt.Errorf("job %q persisted status unavailable: %w", jobID, errors.Join(cause, err))
}

type batchJobStatusDoneMsg struct{}

func initBatchJobMetricsUI(jobID string) *batchJobMetricsUI {
	s := spinner.New()
	s.Spinner = spinner.Points
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))
	return &batchJobMetricsUI{
		spinner: s,
		jobID:   jobID,
		status:  "pending",
	}
}

type batchJobMetricsUI struct {
	metric             madmin.JobMetric
	details            *batchStatusDetails
	spinner            spinner.Model
	quitting           bool
	canceled           bool
	jobID              string
	status             string
	detailsUnavailable string
}

func (m *batchJobMetricsUI) Init() tea.Cmd {
	return m.spinner.Tick
}

func (m *batchJobMetricsUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			m.quitting = true
			m.canceled = true
			return m, tea.Quit
		default:
			return m, nil
		}
	case batchJobStatusMessage:
		m.status = msg.Status
		m.details = msg.Details
		m.detailsUnavailable = msg.DetailsUnavailable
		if msg.Status == "pending" {
			return m, nil
		}
		m.metric = msg.Metric
		if msg.Metric.Complete || msg.Metric.Failed {
			m.quitting = true
			return m, tea.Quit
		}
		return m, nil
	case batchJobStatusDoneMsg:
		m.quitting = true
		return m, tea.Quit
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	default:
		return m, nil
	}
}

func (m *batchJobMetricsUI) View() string {
	var s strings.Builder

	// Set table header
	table := tablewriter.NewWriter(&s)
	table.SetAutoWrapText(false)
	table.SetAutoFormatHeaders(true)
	table.SetHeaderAlignment(tablewriter.ALIGN_LEFT)
	table.SetAlignment(tablewriter.ALIGN_LEFT)
	table.SetCenterSeparator("")
	table.SetColumnSeparator("")
	table.SetRowSeparator("")
	table.SetHeaderLine(false)
	table.SetBorder(false)
	table.SetTablePadding("\t") // pad with tabs
	table.SetNoWhiteSpace(true)

	var data [][]string
	addLine := func(prefix string, value any) {
		data = append(data, []string{
			prefix,
			whiteStyle.Render(fmt.Sprint(value)),
		})
	}

	if !m.quitting {
		s.WriteString(m.spinner.View())
	} else {
		if m.metric.Complete {
			s.WriteString(m.spinner.Style.Render((tickCell + tickCell + tickCell)))
		} else if m.metric.Failed {
			s.WriteString(m.spinner.Style.Render((crossTickCell + crossTickCell + crossTickCell)))
		}
	}
	s.WriteString("\n")

	addLine("JobID: ", m.jobID)
	addLine("Status: ", m.status)
	if m.detailsUnavailable != "" {
		addLine("Details: ", m.detailsUnavailable)
	}
	if m.details != nil {
		if m.details.VersionsSkippedLocked != 0 {
			addLine("VersionsSkippedLocked: ", m.details.VersionsSkippedLocked)
		}
		if m.details.KeysRefused != 0 {
			addLine("KeysRefused: ", m.details.KeysRefused)
		}
		if m.details.PausedReason != "" {
			addLine("PausedReason: ", m.details.PausedReason)
		}
		if m.details.FailureReason != "" {
			addLine("FailureReason: ", m.details.FailureReason)
		}
	}
	if m.status == "pending" {
		addLine("Waiting: ", "live metrics unavailable; the job may be queued")
	}
	switch {
	case m.metric.JobType == string(madmin.BatchJobReplicate) && m.metric.Replicate != nil:
		accElapsedTime := m.metric.LastUpdate.Sub(m.metric.StartTime)

		addLine("JobType: ", m.metric.JobType)
		addLine("Objects: ", m.metric.Replicate.Objects)
		addLine("Versions: ", m.metric.Replicate.Objects)
		addLine("FailedObjects: ", m.metric.Replicate.ObjectsFailed)
		addLine("DeleteMarker: ", m.metric.Replicate.DeleteMarkers)
		addLine("FailedDeleteMarker: ", m.metric.Replicate.DeleteMarkersFailed)
		if accElapsedTime > 0 {
			bytesTransferredPerSec := float64(m.metric.Replicate.BytesTransferred) / accElapsedTime.Seconds()
			objectsPerSec := float64(m.metric.Replicate.Objects) / accElapsedTime.Seconds()
			addLine("Throughput: ", fmt.Sprintf("%s/s", humanize.IBytes(uint64(bytesTransferredPerSec))))
			addLine("IOPs: ", fmt.Sprintf("%.2f objs/s", objectsPerSec))
		}
		addLine("Transferred: ", humanize.IBytes(uint64(m.metric.Replicate.BytesTransferred)))
		addLine("Elapsed: ", accElapsedTime.Round(time.Second).String())
		addLine("CurrObjName: ", m.metric.Replicate.Object)
	case m.metric.JobType == string(madmin.BatchJobExpire) && m.metric.Expired != nil:
		addLine("JobType: ", m.metric.JobType)
		addLine("Objects: ", m.metric.Expired.Objects)
		addLine("FailedObjects: ", m.metric.Expired.ObjectsFailed)
		addLine("DeleteMarker: ", m.metric.Expired.DeleteMarkers)
		addLine("FailedDeleteMarker: ", m.metric.Expired.DeleteMarkersFailed)
		addLine("CurrObjName: ", m.metric.Expired.Object)

		if !m.metric.LastUpdate.IsZero() {
			accElapsedTime := m.metric.LastUpdate.Sub(m.metric.StartTime)
			addLine("Elapsed: ", accElapsedTime.String())
		}
	case m.metric.JobType == string(madmin.BatchJobCatalog) && m.metric.Catalog != nil:
		addLine("JobType: ", m.metric.JobType)
		addLine("ObjectsScannedCount: ", m.metric.Catalog.ObjectsScannedCount)
		addLine("ObjectsMatchedCount: ", m.metric.Catalog.ObjectsMatchedCount)
		lastScanned := fmt.Sprintf("%s/%s", m.metric.Catalog.LastBucketScanned, m.metric.Catalog.LastObjectScanned)
		addLine("LastScanned: ", lastScanned)
		lastMatched := fmt.Sprintf("%s/%s", m.metric.Catalog.LastBucketMatched, m.metric.Catalog.LastObjectMatched)
		addLine("LastMatched: ", lastMatched)
		accElapsedTime := m.metric.LastUpdate.Sub(m.metric.StartTime)
		addLine("RecordsWrittenCount: ", m.metric.Catalog.RecordsWrittenCount)
		addLine("OutputObjectsCount: ", m.metric.Catalog.OutputObjectsCount)
		addLine("Elapsed: ", accElapsedTime.Round(time.Second).String())
		if accElapsedTime > 0 {
			addLine("Scan Speed: ", fmt.Sprintf("%f objects/s", float64(m.metric.Catalog.ObjectsScannedCount)/accElapsedTime.Seconds()))
		}
		if m.metric.Catalog.ErrorMsg != "" {
			addLine("Error: ", m.metric.Catalog.ErrorMsg)
		}
	}

	table.AppendBulk(data)
	table.Render()

	if m.quitting {
		s.WriteString("\n")
	}
	return s.String()
}
