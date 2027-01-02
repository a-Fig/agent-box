package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/digest"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

const (
	cloudProbeTimeout  = 15 * time.Second
	cloudFollowWaitSec = 25
	cloudMaxBodyBytes  = 1 << 20
)

// cloudRetryFor is how long following a job rides out a runner that answers 408 or 5xx, and how
// long a submission answered with 303 is looked for. A variable for tests.
var cloudRetryFor = 2 * time.Minute

// cloudHTTPClient never follows redirects so auth headers from token_file are
// never forwarded to another host or scheme.
var cloudHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type cloudHost struct {
	host    fleetHost
	do      func(*http.Request) (*http.Response, error)
	headers map[string]string
	app     *App
	sandbox *sandboxHost // set where box is the runner
	// counted is the picked candidate's, for start: set when the fleet controller counts this host.
	counted *spendCount
}

type cloudTokenFile struct {
	Headers map[string]string `json:"headers"`
}

type cloudErrorEnvelope struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

type cloudBudget struct {
	Month      string  `json:"month"`
	SpentUSD   float64 `json:"spentUSD"`
	RunningUSD float64 `json:"runningUSD"`
	CapUSD     float64 `json:"capUSD"`
	CreditUSD  float64 `json:"creditUSD"`
	WarnAt     float64 `json:"warnAt"`
	// SettledUSD is SpentUSD without the owner's correction, from a runner that is box.
	SettledUSD *float64 `json:"settledUSD,omitempty"`
}

type cloudProbeResponse struct {
	Protocol      int          `json:"protocol"`
	Sizes         []string     `json:"sizes"`
	Running       int          `json:"running"`
	MaxConcurrent int          `json:"maxConcurrent"`
	Paused        bool         `json:"paused"`
	MaxTimeoutSec int          `json:"maxTimeoutSec"`
	KeepSec       *int         `json:"keepSec,omitempty"` // a Modal runner from before #564 leaves it out
	Budget        *cloudBudget `json:"budget"`
	// SpentAdjust is the correction the runner adds to spentUSD; one from before #838 leaves it out.
	SpentAdjust *dash.SpentAdjust `json:"spentAdjust,omitempty"`
	// LimitsError is box's own: why the runner didn't take the host's limits (probeWithLimits).
	LimitsError string `json:"-"`
}

type cloudJobSpec struct {
	ID         string               `json:"id"`
	Repo       string               `json:"repo"`
	Ref        string               `json:"ref"`
	Cmd        []string             `json:"cmd"`
	Env        map[string]string    `json:"env"`
	TimeoutSec int                  `json:"timeoutSec"`
	Size       string               `json:"size"`
	Reason     string               `json:"reason"`
	Source     *dash.SourceRevision `json:"source"`
	ReportCmd  string               `json:"reportCmd,omitempty"`
	HistoryKey string               `json:"historyKey,omitempty"`
	// Counted says the fleet controller checked the cap and the jobs at once. Only box as the runner
	// is told; a runner of its own checks its own count as well.
	Counted bool `json:"counted,omitempty"`
}

// cloudReports is where a cloud job keeps its test reports, seen from its checkout: only the runner
// knows the full path. The names are those digest.Script reads.
const cloudReports = "../.box/job"

// cloudCommand wraps a job's command as jobrun does on a box, so its test runs leave the reports
// that the job's reportCmd cuts down for the digest.
//
// upload is the address a run that keeps files sends them to (#855), else "". The command is then
// timed in here, so that one killed at its timeout keeps its files too, as on a box. What it kept,
// or that the upload failed, is in the log, and the exit code stays the command's.
func cloudCommand(o RunOpts, upload string) []string {
	setup := `mkdir -p ../.box && basename "$PWD" >` + cloudReports + `.repo && export ` + digest.JobVar + `="$(cd ../.box && pwd)/job"` + "\n"
	if upload == "" {
		return []string{setup + digest.Wrappers + jobrun.ShellCommand(o.Cmd)}
	}
	timedOut := ""
	if o.Timeout > 0 {
		timedOut = fmt.Sprintf("  [ $__box_code = 124 ] && printf '\\n[box] timed out after %%s\\n' %s\n", jobrun.Shq(shortDuration(o.Timeout)))
	}
	files := cloudReports + ".files.tgz"
	// curl 8.5 doesn't retry when the answer goes to /dev/null: it can't truncate it first.
	kept := fmt.Sprintf(`__box_http=$(curl -s -o %[1]s.answer -w '%%{http_code}' --retry 2 --retry-all-errors --max-time 100 --retry-max-time 120 -T %[1]s %[2]s)
      case $__box_http in
      201 | 409) echo "box: kept $__box_kept: box_pull gets them by job ID until %[3]s, after the job's machine goes too" ;; # 409: an earlier try got there
      *) echo "box: the files to keep couldn't be uploaded (HTTP $__box_http), so none were kept" ;;
      esac`, files, jobrun.Shq(upload), jobrun.KeepUntil(o.KeepFor))
	return []string{setup + "( eval -- " + jobrun.Shq(jobrun.Payload(nil, o.Cmd, o.Timeout)) + " )\n__box_code=$?\n" + timedOut +
		jobrun.KeepTar(cloudReports, o.Keep, kept) + "exit $__box_code"}
}

// cloudUploadTime is what a run that keeps files gets past its timeout to pack and upload them.
const cloudUploadTime = 4 * time.Minute

// cloudReportCmd prints the job's reports cut down for the digest. They are packed because the
// runner keeps only the first 64 KiB, and 60 failed vitest tests are more than that.
func cloudReportCmd() string {
	return "(\n" + digest.Script(cloudReports) + ") | gzip | base64 -w0"
}

// cloudDigest writes the digest from what cloudReportCmd printed, or "" when there is none. A
// report that was cut short still gives what came before the cut.
func cloudDigest(report string) string {
	z, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(report)))
	if err != nil {
		return ""
	}
	b, _ := io.ReadAll(z)
	return digest.Parse(string(b))
}

type cloudJobCost struct {
	USD    float64 `json:"usd"`
	CPUSec float64 `json:"cpuSec"`
	GPUSec float64 `json:"gpuSec"`
}

// cloudCost summarizes a cloud run's estimated spend and monthly budget.
type cloudCost struct {
	Host     string  `json:"host,omitempty"`
	Kind     string  `json:"kind,omitempty"`
	USD      float64 `json:"usd"`
	MonthUSD float64 `json:"monthUSD"`
	CapUSD   float64 `json:"capUSD,omitempty"`
	WarnAt   float64 `json:"warnAt,omitempty"`
}

func costLine(c *cloudCost) string {
	if c == nil {
		return ""
	}
	host := c.Host
	if host == "" {
		host = c.Kind
	}
	if host == "" {
		host = "cloud"
	}
	if c.CapUSD <= 0 {
		if c.MonthUSD > 0 {
			return fmt.Sprintf("%s · ~$%.2f · ~$%.2f this month", host, c.USD, c.MonthUSD)
		}
		return fmt.Sprintf("%s · ~$%.2f", host, c.USD)
	}
	if c.MonthUSD >= c.CapUSD {
		return fmt.Sprintf("warning: %s · ~$%.2f · monthly cap reached (~$%.2f of $%.2f)", host, c.USD, c.MonthUSD, c.CapUSD)
	}
	left := c.CapUSD - c.MonthUSD
	if c.WarnAt > 0 && c.MonthUSD/c.CapUSD >= c.WarnAt {
		return fmt.Sprintf("warning: %s · ~$%.2f · ~$%.2f of $%.2f cap left", host, c.USD, left, c.CapUSD)
	}
	return fmt.Sprintf("%s · ~$%.2f · ~$%.2f of $%.2f cap left", host, c.USD, left, c.CapUSD)
}

// makeCost is what the job cost. month is the host's month by the fleet controller, nil when only
// the runner counts.
func (c *cloudHost) makeCost(j cloudJob, month *cloudBudget) *cloudCost {
	if j.Cost == nil {
		return nil
	}
	cost := &cloudCost{
		Host: c.host.Name,
		Kind: c.host.Kind,
		USD:  j.Cost.USD,
	}
	if month == nil {
		month = j.Budget
	}
	if month != nil {
		cost.MonthUSD = month.SpentUSD
		cost.CapUSD = month.CapUSD
		cost.WarnAt = month.WarnAt
	}
	return cost
}

type cloudJob struct {
	ID        string        `json:"id"`
	State     string        `json:"state"`
	Exit      *int          `json:"exit"`
	Attempt   int           `json:"attempt"`
	StartedAt *time.Time    `json:"startedAt"`
	EndedAt   *time.Time    `json:"endedAt"`
	LogBytes  int64         `json:"logBytes"`
	Tail      string        `json:"tail"`
	Report    string        `json:"report,omitempty"` // what reportCmd printed
	Mode      string        `json:"mode"`
	Cost      *cloudJobCost `json:"cost,omitempty"`
	Budget    *cloudBudget  `json:"budget,omitempty"`
}

// times is when the job started and ended: its ID's time and now, until the runner says.
func (j cloudJob) times(bareID string, now time.Time) (start, end time.Time) {
	start, end = jobStart(bareID), now
	if j.StartedAt != nil && !j.StartedAt.IsZero() {
		start = *j.StartedAt
	}
	if j.EndedAt != nil && !j.EndedAt.IsZero() {
		end = *j.EndedAt
	}
	return start, end
}

func (j cloudJob) took(bareID string, now time.Time) int64 {
	start, end := j.times(bareID, now)
	return max(int64(0), int64(end.Sub(start)/time.Second))
}

func (j cloudJob) exitCode() int {
	switch {
	case j.Exit != nil:
		return *j.Exit
	case j.State == "cancelled":
		return exitDetached
	}
	return 0
}

func (j cloudJob) info(bareID string) JobInfo {
	start, _ := j.times(bareID, time.Time{})
	box, _, _ := strings.Cut(bareID, ".")
	return JobInfo{Job: bareID, Box: box, State: mapCloudJobState(j.State), Code: j.Exit, Started: start.UTC(), LogBytes: j.LogBytes}
}

type cloudJobList struct {
	Jobs []cloudJob `json:"jobs"`
}

type cloudCancelResponse struct {
	Cancelled bool `json:"cancelled"`
	Exit      int  `json:"exit"`
}

type cloudPauseState struct {
	Paused bool `json:"paused"`
}

type cloudStopResponse struct {
	Stopped int `json:"stopped"`
}

type cloudHTTPStatusError struct {
	status int
	code   string
	msg    string
}

func (e *cloudHTTPStatusError) Error() string {
	return e.msg
}

// passingStatus: the runner, or the proxy in front of it, failed this request without saying
// anything about the job (#635).
func passingStatus(status int) bool {
	return status == http.StatusRequestTimeout || status >= 500
}

func (a *App) newCloudHost(host fleetHost) (*cloudHost, error) {
	headers, err := loadCloudHeaders(host.TokenFile)
	if err != nil {
		return nil, err
	}
	do := a.HTTP
	if do == nil {
		do = cloudHTTPClient.Do
	}
	var sandbox *sandboxHost
	if k, ok := sandboxKindOf(host.Kind); ok {
		if sandbox, err = newSandboxHost(host.Name, a.StateDir, k.New(host, headers, do), a.Now); err != nil {
			return nil, err
		}
		do, headers = sandbox.do, nil
	}
	return &cloudHost{
		host:    host,
		do:      do,
		headers: headers,
		app:     a,
		sandbox: sandbox,
	}, nil
}

func loadCloudHeaders(tokenFile string) (map[string]string, error) {
	if tokenFile == "" {
		return nil, errors.New("cloud host requires token_file")
	}
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read token file %s: %w", tokenFile, err)
	}
	var tf cloudTokenFile
	if err := json.Unmarshal(raw, &tf); err != nil {
		return nil, fmt.Errorf("parse token file %s: %s", tokenFile, err.Error())
	}
	headers := make(map[string]string, len(tf.Headers))
	for k, v := range tf.Headers {
		if strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("token file %s contains an empty header name", tokenFile)
		}
		headers[k] = v
	}
	return headers, nil
}

func (c *cloudHost) doRequest(ctx context.Context, method, reqPath, contentType string, body io.Reader) (*http.Response, error) {
	endpoint := strings.TrimRight(c.host.Endpoint, "/")
	req, err := http.NewRequestWithContext(ctx, method, endpoint+reqPath, body)
	if err != nil {
		return nil, err
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, &cloudHTTPStatusError{status: resp.StatusCode, msg: fmt.Sprintf("cloud runner refused HTTP redirect (%d)", resp.StatusCode)}
	}
	return resp, nil
}

func (c *cloudHost) doJSON(ctx context.Context, method, reqPath string, reqBody, out any) error {
	var body io.Reader
	var contentType string
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	resp, err := c.doRequest(ctx, method, reqPath, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, cloudMaxBodyBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		env := readCloudError(resp.StatusCode, raw)
		return &cloudHTTPStatusError{status: resp.StatusCode, code: env.Error, msg: env.Message}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func readCloudError(status int, body []byte) cloudErrorEnvelope {
	var env cloudErrorEnvelope
	if json.Unmarshal(body, &env) != nil {
		env = cloudErrorEnvelope{}
	}
	if env.Message == "" {
		if env.Error != "" {
			env.Message = env.Error
		} else {
			env.Message = fmt.Sprintf("runner answered %d", status)
		}
	}
	return env
}

func (c *cloudHost) probeStatus(ctx context.Context) (fleetCandidate, cloudProbeResponse) {
	probeCtx, cancel := context.WithTimeout(ctx, cloudProbeTimeout)
	defer cancel()

	cand := fleetCandidate{
		Host:          c.host,
		Priority:      c.host.Priority,
		BoxdAvailable: false,
	}
	var p cloudProbeResponse
	if err := c.doJSON(probeCtx, http.MethodGet, "/v1/probe", nil, &p); err != nil {
		cand.Error = firstLine(err.Error())
		return cand, cloudProbeResponse{}
	}
	if p.Protocol != 1 {
		cand.Reachable = true
		cand.Error = fmt.Sprintf("unsupported runner protocol %d", p.Protocol)
		return cand, p
	}

	cand.Reachable = true
	cand.Mode = string(mode.Full)
	cand.MaxTimeout = time.Duration(p.MaxTimeoutSec) * time.Second
	cand.setRoom(p)
	return cand, p
}

// setRoom says what a cloud host can take, by the figures in p.
func (cand *fleetCandidate) setRoom(p cloudProbeResponse) {
	cand.Sizes, cand.Unavailable = nil, ""
	room := max(0, p.MaxConcurrent-p.Running)
	for _, name := range p.Sizes {
		sz, ok := mode.LookupSize(name)
		if !ok {
			continue
		}
		if sz.GPU {
			cand.HasGPU = true
		}
		cand.Sizes = append(cand.Sizes, SizeRoom{
			Size: sz,
			Fits: room,
		})
	}
	switch {
	case p.Paused:
		cand.Unavailable = "cloud paused"
	case p.Budget != nil && p.Budget.CapUSD > 0 && p.Budget.SpentUSD+p.Budget.RunningUSD >= p.Budget.CapUSD:
		spent := p.Budget.SpentUSD + p.Budget.RunningUSD
		cand.Unavailable = fmt.Sprintf("monthly cap reached (~$%.2f of $%.2f)", spent, p.Budget.CapUSD)
	case p.Running >= p.MaxConcurrent:
		cand.Unavailable = fmt.Sprintf("cloud busy (%d/%d running)", p.Running, p.MaxConcurrent)
	}
}

// smallerBundle is the bundle to send: without the commits the runner has in the repo's history
// (#876). A runner from before that answers 404, and gets the full one.
func (c *cloudHost) smallerBundle(ctx context.Context, prepared *fleetRun) string {
	if prepared.repo.OriginKey == "" {
		return prepared.snap.bundle
	}
	return c.app.bundleWithout(ctx, prepared.snap, func(recent string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, cloudProbeTimeout)
		defer cancel()
		ask := map[string]any{"key": prepared.repo.OriginKey, "commits": strings.Fields(recent)}
		var got struct {
			Have []string `json:"have"`
		}
		err := c.doJSON(ctx, http.MethodPost, "/v1/history", ask, &got)
		return got.Have, err
	})
}

func (c *cloudHost) start(ctx context.Context, o RunOpts, sz mode.Size, prepared *fleetRun, maxTimeout time.Duration) (JobResult, *turnAwayInfo, error) {
	if prepared == nil || prepared.snap.bundle == "" {
		return JobResult{Code: 1}, nil, errors.New("cloud run requires a prepared worktree snapshot")
	}
	bareID := prepared.repo.Name + "." + prepared.ref
	pubID, err := qualifyJobID(c.host, bareID)
	if err != nil {
		return JobResult{Box: prepared.repo.Name, Code: 1}, nil, err
	}

	env := o.Env
	if env == nil {
		env = map[string]string{}
	}
	timeoutSec := int(o.Timeout.Round(time.Second) / time.Second)
	if o.Timeout > 0 && timeoutSec == 0 {
		timeoutSec = 1
	}
	upload := ""
	if len(o.Keep) > 0 {
		if upload, err = c.keptUpload(ctx, bareID, o.KeepFor); err != nil {
			return JobResult{State: statePaused, Code: exitPaused}, &turnAwayInfo{msg: "nowhere to keep this run's files: " + firstLine(err.Error())}, nil
		}
		if longest := int(maxTimeout / time.Second); timeoutSec > 0 && longest > timeoutSec {
			timeoutSec = min(timeoutSec+int(cloudUploadTime/time.Second), longest)
		}
	}
	size := sz.Name
	if sz.GPU {
		size = mode.GPUSize // the one size a runner gives the GPU
	}
	spec := cloudJobSpec{
		ID:         bareID,
		Repo:       prepared.repo.Name,
		Ref:        prepared.ref,
		Cmd:        cloudCommand(o, upload),
		Env:        env,
		TimeoutSec: timeoutSec,
		Size:       size,
		Reason:     o.Reason,
		Source:     prepared.snap.source,
		ReportCmd:  cloudReportCmd(),
		HistoryKey: prepared.repo.OriginKey,
		Counted:    c.counted != nil && c.sandbox != nil,
	}

	if o.trace != nil {
		o.trace.setup.Repo = prepared.repo.Name
		o.trace.setup.Host = c.host.Name
		o.trace.setup.HostKind = c.host.Kind
		o.trace.setup.BoxMode = "cloud"
		o.trace.setup.SnapshotMs = prepared.snap.took.Milliseconds()
	}
	incStart := time.Now()
	bundle := c.smallerBundle(ctx, prepared)
	if o.trace != nil {
		o.trace.setup.IncCheckMs = time.Since(incStart).Milliseconds()
		o.trace.setBundle(prepared.snap.bundle, bundle)
	}
	f, err := os.Open(bundle)
	if err != nil {
		return JobResult{Code: 1}, nil, err
	}
	defer f.Close()
	if lost := c.app.confirmStart(ctx, prepared.ticket, pubID, &c.host, true, c.starting(size, timeoutSec, maxTimeout)); lost != nil {
		return JobResult{State: statePaused, Code: exitPaused}, lost, ctx.Err()
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", `form-data; name="spec"`)
			h.Set("Content-Type", "application/json")
			w, err := mw.CreatePart(h)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(w).Encode(spec); err != nil {
				return err
			}
			if w, err = mw.CreateFormFile("bundle", filepath.Base(bundle)); err != nil {
				return err
			}
			if _, err := io.Copy(w, f); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()

	follow := func() (JobResult, *turnAwayInfo, error) {
		if o.trace != nil {
			o.trace.markSetupDone(time.Now())
		}
		fmt.Fprintf(c.app.Err, "box: job %s on %s%s\n", pubID.ID, pubID.Box, onHost(c.host.Name))
		c.reportJobStart(ctx, pubID, prepared.info, size, sz.GPU, prepared.snap.source)
		r, err := c.follow(ctx, pubID, o.Wait, prepared.snap.source)
		return r, nil, err
	}

	uploadStart := time.Now()
	resp, err := c.doRequest(ctx, http.MethodPost, "/v1/jobs", mw.FormDataContentType(), pr)
	pr.Close()
	if o.trace != nil {
		o.trace.setup.UploadMs = time.Since(uploadStart).Milliseconds()
	}
	hostCopy := c.host
	unconfirmed := JobResult{Job: pubID.ID, Box: pubID.Box, Host: c.host.Name, Code: 1, Source: prepared.snap.source, fleetHost: &hostCopy}
	if err != nil {
		// Modal answers a request that has taken over 150 seconds with 303, and goes on with it: the
		// job can turn up some seconds later (#876).
		var se *cloudHTTPStatusError
		if errors.As(err, &se) && se.status == http.StatusSeeOther {
			fmt.Fprintf(c.app.Err, "box: the upload took too long for %s to answer; looking for job %s for up to %s\n", c.host.Name, pubID.ID, shortDuration(cloudRetryFor))
			if c.jobStarted(ctx, bareID, cloudRetryFor) {
				return follow()
			}
		}
		if ctx.Err() != nil {
			return unconfirmed, nil, ctx.Err()
		}
		return unconfirmed, nil, fmt.Errorf("%s: submission could not be confirmed; check box jobs: %w", c.host.Name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, cloudMaxBodyBytes))
	if err != nil {
		if ctx.Err() != nil {
			return unconfirmed, nil, ctx.Err()
		}
		return unconfirmed, nil, fmt.Errorf("%s: submission could not be confirmed; check box jobs: %w", c.host.Name, err)
	}

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
		var submitted cloudJob
		if err := json.Unmarshal(body, &submitted); err != nil {
			return JobResult{Job: pubID.ID, Box: pubID.Box, Host: c.host.Name, Code: 1, Source: prepared.snap.source, fleetHost: &hostCopy},
				nil, fmt.Errorf("%s: submission could not be confirmed; check box jobs: %w", c.host.Name, err)
		}
		return follow()
	case http.StatusPaymentRequired, http.StatusConflict, http.StatusLocked:
		env := readCloudError(resp.StatusCode, body)
		return JobResult{State: statePaused, Code: exitPaused}, &turnAwayInfo{msg: env.Message, capped: resp.StatusCode == http.StatusPaymentRequired}, nil
	case http.StatusBadRequest:
		env := readCloudError(resp.StatusCode, body)
		return JobResult{Code: 2}, nil, fmt.Errorf("%s: %s", c.host.Name, env.Message)
	default:
		env := readCloudError(resp.StatusCode, body)
		if passingStatus(resp.StatusCode) {
			// The job may have started all the same. The runner marks one it couldn't start lost.
			if c.jobStarted(ctx, bareID, 0) {
				return follow()
			}
			if ctx.Err() != nil {
				return unconfirmed, nil, ctx.Err()
			}
			return unconfirmed, nil, fmt.Errorf("%s: submission could not be confirmed; check box jobs (%s)", c.host.Name, env.Message)
		}
		return JobResult{Code: 1}, nil, fmt.Errorf("%s: %s", c.host.Name, env.Message)
	}
}

// jobStarted reports whether the runner has the job and hasn't lost it. One that isn't there yet is
// asked for again until patience runs out.
func (c *cloudHost) jobStarted(ctx context.Context, bareID string, patience time.Duration) bool {
	for began := time.Now(); ; {
		checkCtx, cancel := context.WithTimeout(ctx, cloudProbeTimeout)
		j, err := c.job(checkCtx, bareID, 0)
		cancel()
		if err == nil {
			return j.State != "lost"
		}
		if time.Since(began) >= patience {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(c.app.watchWait(2 * time.Second)):
		}
	}
}

func (c *cloudHost) follow(ctx context.Context, pubID jobID, wait time.Duration, source *dash.SourceRevision) (JobResult, error) {
	hostCopy := c.host
	r := JobResult{
		Job:       pubID.ID,
		Box:       pubID.Box,
		Host:      c.host.Name,
		Code:      1,
		Source:    source,
		throwaway: true,
		fleetHost: &hostCopy,
	}

	followCtx := ctx
	var deadline time.Time
	if wait > 0 {
		var cancel context.CancelFunc
		followCtx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
		deadline = time.Now().Add(wait)
	}

	var logOffset int64
	kept := &lineTail{}
	out := io.MultiWriter(c.app.Out, kept)
	drain := func(dctx context.Context) error {
		var err error
		logOffset, err = c.readLog(dctx, pubID.Bare, logOffset, out)
		var se *cloudHTTPStatusError
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			return nil
		}
		return err
	}

	// retry waits out a passing failure, and gives up once they have gone on for cloudRetryFor.
	var failingSince time.Time
	retry := func(ctx context.Context, err error) error {
		var se *cloudHTTPStatusError
		if !errors.As(err, &se) || !passingStatus(se.status) {
			return err
		}
		if failingSince.IsZero() {
			failingSince = time.Now()
		}
		if time.Since(failingSince) >= cloudRetryFor {
			return fmt.Errorf("%s: %w; job %s may still be running (box job %s)", c.host.Name, err, pubID.ID, pubID.ID)
		}
		select {
		case <-ctx.Done():
		case <-time.After(c.app.watchWait(2 * time.Second)):
		}
		return ctx.Err()
	}
	// drainAll is drain through passing failures; a retry goes on from what was read.
	drainAll := func(ctx context.Context) error {
		for {
			err := drain(ctx)
			if err == nil {
				return nil
			}
			if err := retry(ctx, err); err != nil {
				return err
			}
		}
	}

	for followCtx.Err() == nil {
		waitSec := cloudFollowWaitSec
		if wait > 0 {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			waitSec = min(cloudFollowWaitSec, max(1, int((rem+time.Second-1)/time.Second)))
		}
		startedCall := time.Now()
		j, err := c.job(followCtx, pubID.Bare, waitSec)
		if err != nil {
			if followCtx.Err() != nil {
				break
			}
			if err := retry(followCtx, err); err != nil && followCtx.Err() == nil {
				return r, err
			}
			continue
		}

		switch j.State {
		case "done", "cancelled":
			drainCtx, cancelDrain := c.app.probeCtx(ctx)
			if j.LogBytes > logOffset {
				if derr := drainAll(drainCtx); derr != nil && logOffset == 0 && j.Tail != "" {
					_, _ = io.WriteString(out, j.Tail)
				}
			} else if logOffset == 0 && j.Tail != "" {
				_, _ = io.WriteString(out, j.Tail)
			}
			cancelDrain()

			month := c.reportEnd(ctx, pubID, j)
			r.State, r.Code, r.Digest, r.Cost = stateDone, j.exitCode(), cloudDigest(j.Report), c.makeCost(j, month)
			var endedAt *time.Time
			if j.EndedAt != nil && !j.EndedAt.IsZero() {
				t := j.EndedAt.UTC()
				endedAt = &t
				r.ended = t
			}
			completion := completionExited
			if j.State == "cancelled" && c.app.exists(pubID.ID, ".notified") {
				completion = completionCancelled
			}
			c.app.recordEnd(pubID.ID, jobEnd{
				Host:       c.host.Name,
				Code:       r.Code,
				Took:       j.took(pubID.Bare, c.app.Now()),
				Tail:       keepTail(kept.lastLines(1 << 20)),
				Digest:     r.Digest,
				Completion: completion,
				Source:     source,
				Cost:       r.Cost,
				EndedAt:    endedAt,
				Locator:    &fleetHost{Name: c.host.Name, Kind: c.host.Kind, Endpoint: c.host.Endpoint, Mode: c.host.Mode},
			})
			return r, nil
		case "lost":
			if j.LogBytes > logOffset {
				drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
				_ = drainAll(drainCtx)
				cancelDrain()
			} else if logOffset == 0 && j.Tail != "" {
				_, _ = io.WriteString(out, j.Tail)
			}
			r.Cost = c.makeCost(j, c.reportEnd(ctx, pubID, j))
			r.State, r.Code = statePaused, exitPaused
			return r, fmt.Errorf("%s lost job %s: it ended without an exit code, so run it again if you need its result", c.host.Name, pubID.ID)
		}

		if j.LogBytes > logOffset {
			if err := drainAll(followCtx); err != nil && followCtx.Err() == nil {
				return r, err
			}
		}
		failingSince = time.Time{}
		if time.Since(startedCall) < 50*time.Millisecond {
			select {
			case <-followCtx.Done():
			case <-time.After(c.app.watchWait(50 * time.Millisecond)):
			}
		}
	}

	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	fmt.Fprintln(c.app.Err, stillRunning(pubID.ID, wait, true))
	r.State, r.Code = stateDetached, exitDetached
	return r, nil
}

func (c *cloudHost) job(ctx context.Context, bareID string, waitSec int) (cloudJob, error) {
	reqPath := "/v1/jobs/" + url.PathEscape(bareID)
	if waitSec > 0 {
		waitSec = min(waitSec, cloudFollowWaitSec)
		reqPath += "?wait=" + strconv.Itoa(waitSec)
	}
	var j cloudJob
	err := c.doJSON(ctx, http.MethodGet, reqPath, nil, &j)
	var se *cloudHTTPStatusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return cloudJob{}, fmt.Errorf("no job %s", bareID)
	}
	return j, err
}

func (c *cloudHost) logChunk(ctx context.Context, bareID string, offset, limit int64) (dash.LogChunk, error) {
	reqPath := fmt.Sprintf("/v1/jobs/%s/log?offset=%d&limit=%d", url.PathEscape(bareID), offset, limit)
	var chunk dash.LogChunk
	err := c.doJSON(ctx, http.MethodGet, reqPath, nil, &chunk)
	return chunk, err
}

func decodeLogChunkData(chunk dash.LogChunk) ([]byte, error) {
	if chunk.DataBase64 != "" {
		return base64.StdEncoding.DecodeString(chunk.DataBase64)
	}
	return []byte(chunk.Data), nil
}

// readLog writes the job's log to w from offset to its end so far, and returns the offset it
// reached, also with an error, so a caller can go on from there.
func (c *cloudHost) readLog(ctx context.Context, bareID string, offset int64, w io.Writer) (int64, error) {
	for {
		chunk, err := c.logChunk(ctx, bareID, offset, dash.MaxLogChunk)
		if err != nil {
			return offset, err
		}
		raw, err := decodeLogChunkData(chunk)
		if err != nil {
			return offset, err
		}
		if len(raw) > 0 {
			if _, err := w.Write(raw); err != nil {
				return offset, err
			}
		}
		if chunk.Offset > offset {
			offset = chunk.Offset
		} else {
			offset += int64(len(raw))
		}
		if chunk.EOF || len(raw) == 0 {
			return offset, nil
		}
	}
}

func (c *cloudHost) page(ctx context.Context, bareID string, offset, limit int64) (Page, error) {
	if !validJob.MatchString(bareID) {
		return Page{}, fmt.Errorf("bad job id %q", bareID)
	}
	if offset < 0 || limit < 0 {
		return Page{}, errors.New("offset and limit can't be negative")
	}
	if offset > math.MaxInt64-maxPage {
		return Page{}, errors.New("offset is too large")
	}
	if limit == 0 {
		limit = defaultPage
	}
	limit = min(limit, int64(dash.MaxLogChunk))

	j, err := c.job(ctx, bareID, 0)
	if err != nil {
		return Page{}, err
	}

	chunk, err := c.logChunk(ctx, bareID, offset, limit)
	if err != nil {
		var se *cloudHTTPStatusError
		if errors.As(err, &se) && se.status == http.StatusNotFound && j.State == "queued" {
			chunk = dash.LogChunk{Offset: offset, EOF: true}
		} else {
			return Page{}, err
		}
	}
	raw, err := decodeLogChunkData(chunk)
	if err != nil {
		return Page{}, err
	}
	text := string(raw)

	info := j.info(bareID)
	nextOffset := chunk.Offset
	if nextOffset < offset {
		nextOffset = offset + int64(len(text))
	}
	info.LogBytes = max(chunk.LogBytes, j.LogBytes, nextOffset)
	more := !chunk.EOF || nextOffset < info.LogBytes || info.State == jobRunning || info.State == jobStarting

	return Page{
		JobInfo:    info,
		Offset:     offset,
		NextOffset: nextOffset,
		More:       more,
		Text:       text,
	}, nil
}

func mapCloudJobState(state string) string {
	switch state {
	case "done", "cancelled":
		return jobDone
	case "lost":
		return jobDied
	case "running":
		return jobRunning
	case "queued":
		return jobStarting
	default:
		return state
	}
}

func (c *cloudHost) readTail(ctx context.Context, bareID string, j cloudJob) string {
	if j.LogBytes > 0 {
		dctx, cancel := c.app.probeCtx(ctx)
		defer cancel()
		tail := &lineTail{}
		_, _ = c.readLog(dctx, bareID, max(int64(0), j.LogBytes-keptTail), tail)
		if got := keepTail(tail.lastLines(1 << 20)); got != "" {
			return got
		}
	}
	return keepTail(j.Tail)
}

func (c *cloudHost) listJobs(ctx context.Context, limit int) ([]JobInfo, error) {
	raw, err := c.list(ctx, limit)
	if err != nil {
		return nil, err
	}
	jobs := make([]JobInfo, 0, len(raw))
	for _, j := range raw {
		jobs = append(jobs, j.info(j.ID))
	}
	return jobs, nil
}

func (c *cloudHost) list(ctx context.Context, limit int) ([]cloudJob, error) {
	if limit <= 0 {
		limit = 20
	}
	var out cloudJobList
	if err := c.doJSON(ctx, http.MethodGet, "/v1/jobs?limit="+strconv.Itoa(limit), nil, &out); err != nil {
		return nil, err
	}
	return out.Jobs, nil
}

func (c *cloudHost) cancel(ctx context.Context, bareID string) (cloudCancelResponse, error) {
	var out cloudCancelResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/jobs/"+url.PathEscape(bareID)+"/cancel", nil, &out)
	var se *cloudHTTPStatusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return cloudCancelResponse{}, fmt.Errorf("no job %s", bareID)
	}
	return out, err
}

func (c *cloudHost) pull(ctx context.Context, bareID, relPath string) (io.ReadCloser, error) {
	reqPath := fmt.Sprintf("/v1/jobs/%s/file?path=%s", url.PathEscape(bareID), url.QueryEscape(relPath))
	resp, err := c.doRequest(ctx, http.MethodGet, reqPath, "", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, cloudMaxBodyBytes))
	env := readCloudError(resp.StatusCode, raw)
	return nil, fmt.Errorf("pull %s from %s: %s", relPath, bareID, env.Message)
}

func (c *cloudHost) pullToDir(ctx context.Context, bareID, remote, local string) (string, error) {
	if remote == "" || strings.ContainsAny(remote, "\x00\n") {
		return "", errors.New("give a remote path")
	}
	if isWindowsPath(remote) {
		return "", fmt.Errorf("remote path %q is a Windows path, not a path in the Linux box (in Git Bash, pass a relative path)", remote)
	}
	if local == "" {
		return "", errors.New("give a local directory")
	}
	slash := filepath.ToSlash(remote)
	if path.IsAbs(slash) {
		return "", errors.New("cloud pull takes a path relative to the job checkout")
	}
	rel := path.Clean(slash)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("can't pull %s", remote)
	}
	name := path.Base(rel)
	if !localPullName(name) {
		return "", fmt.Errorf("can't use %q as a local file name", name)
	}
	local, err := filepath.Abs(local)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(local, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(local, name)
	if _, err := os.Lstat(dest); err == nil {
		return "", fmt.Errorf("%s already exists; remove it or pull into another directory", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if c.host.Mode == "" || c.host.Mode == cloudModeFunction {
		got, err := c.pullKept(ctx, bareID, rel, name, local, dest, errFunctionJob)
		if err == errFunctionJob {
			err = fmt.Errorf("%w, and this computer's fleet controller, if it has one, has none of this job's: it ran without keep, hasn't ended, or they expired. The owner can have later jobs keep every file for a while, at about 3x the CPU and memory price: box hosts set %s --mode sandbox --keep 10m", err, c.host.Name)
		}
		return got, err
	}
	got, err := c.pullSandbox(ctx, bareID, rel, name, local, dest)
	if err != nil {
		return c.pullKept(ctx, bareID, rel, name, local, dest, err)
	}
	return got, nil
}

// errFunctionJob is why a function-mode job's machine gives no files.
var errFunctionJob = errors.New("a function-mode cloud job keeps only its keep paths")

// keptUpload asks the fleet controller where a job may upload the files it keeps (#855).
func (c *cloudHost) keptUpload(ctx context.Context, bareID string, keepFor time.Duration) (string, error) {
	client, err := c.app.configuredControllerClient()
	if err != nil {
		return "", err
	}
	if client == nil {
		return "", errors.New("no fleet controller is set up")
	}
	return client.KeptUpload(ctx, bareID, keepFor)
}

// pullKept gets rel from the copy of the job's keep paths that the fleet controller has, or answers
// jobErr, why the job's own machine can't give it, when the controller has none.
func (c *cloudHost) pullKept(ctx context.Context, bareID, rel, name, local, dest string, jobErr error) (string, error) {
	client, err := c.app.configuredControllerClient()
	if err != nil {
		return "", fmt.Errorf("%w; the fleet controller, which may have its kept files, can't be asked: %v", jobErr, err)
	}
	if client == nil {
		return "", jobErr
	}
	resp, err := client.Kept(ctx, bareID)
	if s := apiStatus(err); s == http.StatusNotFound || s == http.StatusNotImplemented {
		return "", jobErr
	}
	if err != nil {
		return "", fmt.Errorf("%w; the fleet controller's copy of its kept files can't be read: %v", jobErr, err)
	}
	defer resp.Body.Close()
	return c.app.unpackKept(resp, "the fleet controller", "kept", rel, name, local, dest, jobErr)
}

// pullSandbox gets rel from the job's sandbox, while the service still has it.
func (c *cloudHost) pullSandbox(ctx context.Context, bareID, rel, name, local, dest string) (string, error) {
	rc, err := c.pull(ctx, bareID, rel)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	staging, err := os.MkdirTemp(local, ".box-pull-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)

	_, matched, err := c.app.extractTar(rc, rel, staging, true)
	if err != nil {
		return "", fmt.Errorf("pull %s from %s: %w", rel, bareID, err)
	}
	if !matched {
		return "", fmt.Errorf("pull %s from %s: the runner sent no regular file or directory named %q", rel, bareID, name)
	}
	return c.app.publishPull(staging, rel, name, local, dest)
}

func (c *cloudHost) pause(ctx context.Context, paused bool) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/pause", cloudPauseState{Paused: paused}, &cloudPauseState{})
}

func (c *cloudHost) stop(ctx context.Context) (int, error) {
	var out cloudStopResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/stop", nil, &out); err != nil {
		return 0, err
	}
	return out.Stopped, nil
}
