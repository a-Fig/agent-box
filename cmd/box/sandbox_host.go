package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// A sandbox service (Daytona, E2B) rents Linux machines by the second and has nowhere to run a
// runner of ours, so box is the runner: sandboxHost answers the runner-v1 protocol
// (docs/runner-protocol.md) inside this process, and cloudHost talks to it as it does to Modal's.
// What a hosted runner would know, the jobs, the month's spend, the cap and the pause, is in a
// state file on this machine, so each machine has its own. Where there is a fleet controller it adds
// the machines' spend and jobs up, and checks the cap (cloud_spend.go).
//
// No process of ours stays with a job. A script in the sandbox runs it and writes down how it
// ended, whoever asks about the job reads that, and the sandbox's own time limit ends it if nobody
// asks again.

// sandboxRef finds one sandbox again. Host and Token are the provider's own, for a service that
// gives each sandbox an address or key.
type sandboxRef struct {
	ID    string `json:"id"`
	Host  string `json:"host,omitempty"`
	Token string `json:"token,omitempty"`
}

type sandboxSpec struct {
	Job   string
	Size  mode.Size
	Image string
	TTL   time.Duration // the service deletes the sandbox after this, whatever happens to us
	// Repo is the job's repo (cloudJobSpec.HistoryKey). A service with storage that outlives its
	// sandboxes mounts that repo's own folder of it at sandboxHistory; "" means none.
	Repo string
}

// sandboxInfo is a sandbox box started, found by the label it was created with.
type sandboxInfo struct {
	Ref sandboxRef
	Job string
}

type sandboxLimits struct {
	Sizes        []string
	MaxLife      time.Duration // the longest a sandbox can live
	MaxSandboxes int           // the most at once
	KeepFree     bool          // a kept sandbox costs nothing and isn't using up MaxLife
	// ReadableAfter is how long after its time limit a sandbox still answers exec and read, for a
	// service that pauses it then instead of deleting it.
	ReadableAfter time.Duration
}

// sandboxProvider is one sandbox service. Errors are *cloudHTTPStatusError with the service's own
// status where it answered, and errSandboxGone when the sandbox no longer exists. Commands run as
// root.
type sandboxProvider interface {
	limits() sandboxLimits
	// rate is what a sandbox of this size costs, in USD a second.
	rate(size mode.Size) float64
	// check says whether the service takes our key.
	check(ctx context.Context) error
	// image returns the image or template for size, building it when the account has none yet.
	image(ctx context.Context, size mode.Size) (string, error)
	// create starts a sandbox and returns once it takes commands.
	create(ctx context.Context, spec sandboxSpec) (sandboxRef, error)
	// list returns the account's sandboxes that box started, on this machine or another.
	list(ctx context.Context) ([]sandboxInfo, error)
	// extend makes the sandbox live d from now.
	extend(ctx context.Context, ref sandboxRef, d time.Duration) error
	// keep holds an ended job's files for d from now, then deletes them. Only box pull uses the
	// sandbox after it, and calls keep again with the time left.
	keep(ctx context.Context, ref sandboxRef, d time.Duration) error
	// kill deletes the sandbox; one already gone is no error.
	kill(ctx context.Context, ref sandboxRef) error
	// exec runs a bash script and returns its stdout.
	exec(ctx context.Context, ref sandboxRef, script string) (out []byte, exit int, err error)
	// write creates the file at p, and its directory.
	write(ctx context.Context, ref sandboxRef, p string, body io.ReadSeeker) error
	read(ctx context.Context, ref sandboxRef, p string) (io.ReadCloser, error)
}

var errSandboxGone = errors.New("the sandbox no longer exists")

const (
	sandboxRoot        = "/work" // the checkout is /work/<repo>, and our files /work/.agent-box
	sandboxHistory     = "/box-history"
	sandboxStartTTL    = 30 * time.Minute
	sandboxGrace       = 5 * time.Minute  // for the checkout before the job and the report after it
	sandboxUnseen      = 30 * time.Minute // how long an ended job waits for someone to read its result
	sandboxExecTimeout = time.Minute
	sandboxRestoreWait = 10 * time.Minute // for a repo's history, before the upload
	sandboxLaunchWait  = 2 * time.Minute  // how long after its start a job may have no process yet
	sandboxMaxLog      = 64 << 20         // the most of an ended job's log that is copied here
	sandboxMaxReport   = 64 << 10
	sandboxTail        = 2 << 10
	sandboxGoneMessage = "Sandbox is no longer kept; files are unavailable."
)

type sandboxConfig struct {
	CapUSD        float64          `json:"capUSD"`
	MaxConcurrent int              `json:"maxConcurrent"`
	MaxTimeoutSec int              `json:"maxTimeoutSec"`
	KeepSec       int              `json:"keepSec"`
	SpentAdjust   dash.SpentAdjust `json:"spentAdjust"`
	Mode          string           `json:"mode"`
}

type sandboxState struct {
	Config *sandboxConfig `json:"config,omitempty"`
	Paused bool           `json:"paused,omitempty"`
	Jobs   []*sandboxJob  `json:"jobs"`
}

type sandboxJob struct {
	ID         string     `json:"id"`
	Size       string     `json:"size"`
	State      string     `json:"state"` // runner-v1's
	Exit       *int       `json:"exit,omitempty"`
	Sandbox    sandboxRef `json:"sandbox"`
	RateUSD    float64    `json:"rateUSD"`
	TimeoutSec int        `json:"timeoutSec"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	// Deadline is when the service deletes the sandbox if we do nothing more.
	Deadline time.Time `json:"deadline"`
	// BilledTo is when the sandbox stops costing, known once the job ended.
	BilledTo  *time.Time `json:"billedTo,omitempty"`
	KeepUntil *time.Time `json:"keepUntil,omitempty"`
	// Cancelling says a cancel is deleting the sandbox, so its absence means cancelled, not lost.
	Cancelling bool  `json:"cancelling,omitempty"`
	LogBytes   int64 `json:"logBytes"`
}

func (j *sandboxJob) active() bool { return j.State == "queued" || j.State == "running" }

// endUnread ends a job that left no exit code, which is what a cancel leaves too.
func (j *sandboxJob) endUnread(at, billedTo time.Time) {
	j.State, j.EndedAt, j.BilledTo = "lost", &at, &billedTo
	if j.Cancelling {
		code := 137
		j.State, j.Exit = "cancelled", &code
	}
}

func (j *sandboxJob) billed(now time.Time) time.Duration {
	if j.Sandbox.ID == "" && j.active() {
		return 0
	}
	end := now
	if j.BilledTo != nil {
		end = *j.BilledTo
	} else if end.After(j.Deadline) {
		end = j.Deadline
	}
	return max(0, end.Sub(j.CreatedAt))
}

func (j *sandboxJob) cost(now time.Time) float64 { return j.RateUSD * j.billed(now).Seconds() }

type sandboxHost struct {
	name string
	dir  string // state.json, its lock and logs/
	root string // sandboxRoot, or a test's directory
	hist string // sandboxHistory, or a test's directory
	p    sandboxProvider
	now  func() time.Time
	// maxLog is sandboxMaxLog, or a test's.
	maxLog int64

	mu   sync.Mutex
	seen map[string]int64 // job ID to the log size last reported, so a wait ends when it grows
}

func newSandboxHost(name, stateDir string, p sandboxProvider, now func() time.Time) (*sandboxHost, error) {
	if stateDir == "" {
		return nil, errors.New("no state directory to keep this host's jobs and spend in")
	}
	if now == nil {
		now = time.Now
	}
	return &sandboxHost{name: name, dir: filepath.Join(stateDir, "cloud", name), root: sandboxRoot, hist: sandboxHistory, p: p, now: now, maxLog: sandboxMaxLog, seen: map[string]int64{}}, nil
}

// do answers a runner-v1 request, as a runner's HTTP server would.
func (h *sandboxHost) do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	ctx := req.Context()
	status, body, err := h.route(req)
	if ctx.Err() != nil {
		if rc, ok := body.(io.Closer); ok {
			rc.Close()
		}
		return nil, ctx.Err()
	}
	if err != nil {
		status, body = sandboxErrorReply(err)
	}
	resp := &http.Response{
		StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, ContentLength: -1, Request: req,
	}
	if rc, ok := body.(io.ReadCloser); ok {
		resp.Header.Set("Content-Type", "application/x-tar")
		resp.Body = rc
		return resp, nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp.Header.Set("Content-Type", "application/json")
	resp.ContentLength = int64(len(raw))
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

func runnerError(status int, code, format string, args ...any) error {
	return &cloudHTTPStatusError{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

// sandboxErrorReply: a service that couldn't be reached says nothing about the job, so it is a 502,
// which the client retries.
func sandboxErrorReply(err error) (int, cloudErrorEnvelope) {
	var se *cloudHTTPStatusError
	if !errors.As(err, &se) {
		return http.StatusBadGateway, cloudErrorEnvelope{Error: "unavailable", Message: err.Error()}
	}
	code := se.code
	if code == "" {
		code = "provider"
	}
	return se.status, cloudErrorEnvelope{Error: code, Message: se.msg}
}

// providerError turns a service's answer about a job we have into the runner's. Its 404 or 409
// would read as the runner's own, and being over its rate limit passes.
func providerError(err error) error {
	var se *cloudHTTPStatusError
	if !errors.As(err, &se) || passingStatus(se.status) || se.status == http.StatusUnauthorized {
		return err
	}
	status := http.StatusFailedDependency
	if se.status == http.StatusTooManyRequests {
		status = http.StatusBadGateway
	}
	return &cloudHTTPStatusError{status: status, code: "provider", msg: se.msg}
}

// startError is providerError for a job that didn't start: what may work on another host now, or
// here later, turns the run away instead of failing it.
func startError(err error) error {
	status := http.StatusConflict
	var se *cloudHTTPStatusError
	if errors.As(err, &se) && !passingStatus(se.status) && se.status != http.StatusTooManyRequests {
		switch se.status {
		case http.StatusPaymentRequired, http.StatusUnauthorized:
			status = se.status
		default:
			status = http.StatusFailedDependency
		}
	}
	return runnerError(status, "provider", "couldn't start a sandbox: %v", err)
}

func (h *sandboxHost) route(req *http.Request) (int, any, error) {
	ctx := req.Context()
	_, rest, _ := strings.Cut(req.URL.EscapedPath(), "/v1/")
	parts := strings.Split(rest, "/")
	for i, p := range parts {
		var err error
		if parts[i], err = url.PathUnescape(p); err != nil {
			return 0, nil, runnerError(http.StatusBadRequest, "invalid", "bad path")
		}
	}
	q := req.URL.Query()
	number := func(key string, def int64) int64 {
		if n, err := strconv.ParseInt(q.Get(key), 10, 64); err == nil && n >= 0 {
			return n
		}
		return def
	}
	reply := func(v any, err error) (int, any, error) { return http.StatusOK, v, err }

	switch req.Method + " " + parts[0] {
	case "GET probe":
		return reply(h.probe(ctx))
	case "POST pause":
		var body cloudPauseState
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return 0, nil, runnerError(http.StatusBadRequest, "invalid", "bad pause request: %v", err)
		}
		return reply(body, h.update(ctx, func(st *sandboxState) error { st.Paused = body.Paused; return nil }))
	case "POST stop":
		return reply(h.stop(ctx))
	case "PUT config":
		return reply(h.configure(ctx, req.Body))
	case "POST history":
		return reply(h.history(req.Body))
	case "POST jobs":
		if len(parts) == 1 {
			return h.submit(req)
		}
	case "GET jobs":
		if len(parts) == 1 {
			return reply(h.list(ctx, int(number("limit", 20))))
		}
	}
	if parts[0] != "jobs" || len(parts) < 2 || len(parts) > 3 {
		return 0, nil, runnerError(http.StatusNotFound, "not_found", "no such route")
	}
	st, err := h.load(ctx)
	if err != nil {
		return 0, nil, err
	}
	j := st.job(parts[1])
	if j == nil {
		return 0, nil, runnerError(http.StatusNotFound, "not_found", "No such job %s.", parts[1])
	}
	switch req.Method + " " + strings.Join(parts[2:], "") {
	case "GET ":
		return reply(h.get(ctx, *j, int(number("wait", 0))))
	case "GET log":
		return reply(h.log(ctx, *j, number("offset", 0), number("limit", dash.MaxLogChunk)))
	case "POST cancel":
		return reply(h.cancel(ctx, *j))
	case "GET file":
		return reply(h.file(ctx, *j, q.Get("path")))
	}
	return 0, nil, runnerError(http.StatusNotFound, "not_found", "no such route")
}

// State.

func (st *sandboxState) job(id string) *sandboxJob {
	for _, j := range st.Jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (st *sandboxState) activeJobs() []*sandboxJob {
	var out []*sandboxJob
	for _, j := range st.Jobs {
		if j.active() {
			out = append(out, j)
		}
	}
	return out
}

// budget counts a job in the month its sandbox started.
func (st *sandboxState) budget(now time.Time) *cloudBudget {
	month := now.UTC().Format("2006-01")
	b := &cloudBudget{Month: month, CapUSD: st.Config.CapUSD, WarnAt: 0.75}
	for _, j := range st.Jobs {
		if j.CreatedAt.UTC().Format("2006-01") != month {
			continue
		}
		if j.active() {
			b.RunningUSD += j.cost(now)
		} else {
			b.SpentUSD += j.cost(now)
		}
	}
	settled := b.SpentUSD
	b.SettledUSD = &settled
	if adj := st.Config.SpentAdjust; adj.Month == month {
		// What settled spend can't absorb comes off running jobs', so the total is the owner's figure.
		spent := b.SpentUSD + adj.USD
		b.SpentUSD, b.RunningUSD = max(0, spent), max(0, b.RunningUSD+min(0, spent))
	}
	return b
}

func (h *sandboxHost) withState(ctx context.Context, save bool, fn func(*sandboxState) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lock, err := openLocked(ctx, filepath.Join(h.dir, ".lock"))
	if err != nil {
		return fmt.Errorf("lock %s's state: %w", h.name, err)
	}
	defer lock.Close()
	st := &sandboxState{}
	p := filepath.Join(h.dir, "state.json")
	raw, err := os.ReadFile(p)
	if err == nil {
		err = json.Unmarshal(raw, st)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Starting afresh would forget the month's spend and any running sandbox.
		return runnerError(http.StatusFailedDependency, "state", "read %s: %v", p, err)
	}
	if st.Config == nil {
		c := h.defaultConfig()
		st.Config = &c
	}
	if err := fn(st); err != nil || !save {
		return err
	}
	st.Jobs = slices.DeleteFunc(st.Jobs, h.forget)
	raw, err = json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return retryInUse(func() error { return writeSecretFile(p, raw) })
}

// forget drops a job a month after it ended, and its log. By then its month's spend is over.
func (h *sandboxHost) forget(j *sandboxJob) bool {
	if j.active() || h.now().Sub(j.CreatedAt) < 31*24*time.Hour {
		return false
	}
	os.Remove(h.logPath(j.ID))
	os.Remove(h.reportPath(j.ID))
	return true
}

func (h *sandboxHost) update(ctx context.Context, fn func(*sandboxState) error) error {
	return h.withState(ctx, true, fn)
}

func (h *sandboxHost) load(ctx context.Context) (*sandboxState, error) {
	var st *sandboxState
	err := h.withState(ctx, false, func(s *sandboxState) error { st = s; return nil })
	return st, err
}

// updateJob changes job id if it is still active, and returns it as it is then.
func (h *sandboxHost) updateJob(ctx context.Context, id string, fn func(*sandboxJob)) (sandboxJob, error) {
	var out sandboxJob
	err := h.update(ctx, func(st *sandboxState) error {
		j := st.job(id)
		if j == nil {
			return runnerError(http.StatusNotFound, "not_found", "No such job %s.", id)
		}
		if j.active() {
			fn(j)
		}
		out = *j
		return nil
	})
	return out, err
}

func (h *sandboxHost) logPath(id string) string    { return filepath.Join(h.dir, "logs", id+".log") }
func (h *sandboxHost) reportPath(id string) string { return filepath.Join(h.dir, "logs", id+".report") }

func (h *sandboxHost) defaultConfig() sandboxConfig {
	l := h.p.limits()
	c := sandboxConfig{CapUSD: 25, MaxConcurrent: min(4, l.MaxSandboxes), KeepSec: 300, Mode: cloudModeSandbox}
	c.MaxTimeoutSec = min(3600, l.longestJob(c.KeepSec))
	return c
}

// longestJob is the longest timeout, in seconds, that a sandbox's life has room for with keepSec
// after it.
func (l sandboxLimits) longestJob(keepSec int) int {
	if l.KeepFree {
		keepSec = 0
	}
	return int((l.MaxLife - sandboxGrace).Seconds()) - keepSec
}

// configure takes the settings given and leaves the others.
func (h *sandboxHost) configure(ctx context.Context, body io.Reader) (sandboxConfig, error) {
	var out sandboxConfig
	raw, err := io.ReadAll(io.LimitReader(body, cloudMaxBodyBytes))
	if err != nil {
		return out, err
	}
	l := h.p.limits()
	bad := func(format string, args ...any) error {
		return runnerError(http.StatusBadRequest, "invalid", format, args...)
	}
	err = h.update(ctx, func(st *sandboxState) error {
		c := *st.Config
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return bad("bad config: %v", err)
		}
		switch {
		case c.CapUSD < 0:
			return bad("capUSD must be a non-negative number.")
		case c.MaxConcurrent < 1 || c.MaxConcurrent > l.MaxSandboxes:
			return bad("maxConcurrent must be between 1 and %d.", l.MaxSandboxes)
		case c.MaxTimeoutSec < 1:
			return bad("maxTimeoutSec must be at least 1.")
		case c.KeepSec < 0:
			return bad("keepSec must not be negative.")
		case c.Mode != cloudModeSandbox:
			return bad("mode must be %q: every job here runs in a sandbox.", cloudModeSandbox)
		case c.MaxTimeoutSec > l.longestJob(c.KeepSec):
			return bad("maxTimeoutSec can be at most %d with keepSec %d: a sandbox lives at most %s.", max(0, l.longestJob(c.KeepSec)), c.KeepSec, l.MaxLife)
		}
		st.Config, out = &c, c
		return nil
	})
	return out, err
}

func (h *sandboxHost) probe(ctx context.Context) (cloudProbeResponse, error) {
	if err := h.p.check(ctx); err != nil {
		return cloudProbeResponse{}, err
	}
	st, err := h.load(ctx)
	if err != nil {
		return cloudProbeResponse{}, err
	}
	if len(st.activeJobs()) >= st.Config.MaxConcurrent {
		if st, err = h.refresh(ctx, st); err != nil {
			return cloudProbeResponse{}, err
		}
	}
	return cloudProbeResponse{
		Protocol: 1, Sizes: h.p.limits().Sizes, Running: len(st.activeJobs()), MaxConcurrent: st.Config.MaxConcurrent,
		Paused: st.Paused, MaxTimeoutSec: st.Config.MaxTimeoutSec, KeepSec: &st.Config.KeepSec, SpentAdjust: &st.Config.SpentAdjust, Budget: st.budget(h.now()),
	}, nil
}

// refresh asks after every active job, since one that ended counts as running until someone does.
// A job that can't be asked after stays as it was.
func (h *sandboxHost) refresh(ctx context.Context, st *sandboxState) (*sandboxState, error) {
	active := st.activeJobs()
	if len(active) == 0 {
		return st, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second) // callers give the whole answer 10 s
	defer cancel()
	var wg sync.WaitGroup
	for _, j := range active {
		wg.Go(func() { _, _, _ = h.observe(ctx, *j, 0, 0) })
	}
	wg.Wait()
	return h.load(context.WithoutCancel(ctx))
}

// Jobs.

func (h *sandboxHost) view(j sandboxJob, st *sandboxState, seen sandboxSeen) cloudJob {
	now := h.now()
	secs := j.billed(now).Seconds()
	out := cloudJob{
		ID: j.ID, State: j.State, Exit: j.Exit, Attempt: 1, StartedAt: j.StartedAt, EndedAt: j.EndedAt,
		LogBytes: j.LogBytes, Mode: cloudModeSandbox, Budget: st.budget(now),
		Cost: &cloudJobCost{USD: j.cost(now)},
	}
	if sz, ok := mode.LookupSize(j.Size); ok {
		out.Cost.CPUSec = secs * float64(sz.CPUs)
	}
	if j.active() {
		out.LogBytes, out.Tail = seen.size, seen.tail
		return out
	}
	if tail, _, err := h.localLog(j.ID, max(0, j.LogBytes-sandboxTail), sandboxTail); err == nil {
		out.Tail = tailText(tail, j.LogBytes > sandboxTail)
	}
	return out
}

// tailText drops the part of a character that a cut left at the start.
func tailText(b []byte, cut bool) string {
	for i := 0; cut && i < 3 && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b = b[1:]
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

func (h *sandboxHost) list(ctx context.Context, limit int) (cloudJobList, error) {
	out := cloudJobList{Jobs: []cloudJob{}}
	st, err := h.load(ctx)
	if err != nil {
		return out, err
	}
	if st, err = h.refresh(ctx, st); err != nil {
		return out, err
	}
	jobs := slices.Clone(st.Jobs)
	slices.SortStableFunc(jobs, func(a, b *sandboxJob) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, j := range jobs[:min(len(jobs), max(1, limit))] {
		out.Jobs = append(out.Jobs, h.view(*j, st, sandboxSeen{}))
	}
	return out, nil
}

func (h *sandboxHost) get(ctx context.Context, j sandboxJob, wait int) (cloudJob, error) {
	h.mu.Lock()
	last := h.seen[j.ID]
	h.mu.Unlock()
	j, seen, err := h.observe(ctx, j, min(wait, cloudFollowWaitSec), last)
	if err != nil {
		return cloudJob{}, err
	}
	h.mu.Lock()
	h.seen[j.ID] = seen.size
	h.mu.Unlock()
	st, err := h.load(ctx)
	if err != nil {
		return cloudJob{}, err
	}
	out := h.view(j, st, seen)
	if raw, err := os.ReadFile(h.reportPath(j.ID)); err == nil && !j.active() {
		out.Report = string(raw)
	}
	return out, nil
}

// admit checks a new job. counted says the fleet controller has checked it against every laptop's
// spend and jobs, which this machine's own count doesn't know.
func (h *sandboxHost) admit(st *sandboxState, counted bool) error {
	b := st.budget(h.now())
	active := len(st.activeJobs())
	switch {
	case st.Paused:
		return runnerError(http.StatusLocked, "paused", "Runner is paused; not accepting new jobs.")
	case b.CapUSD == 0, !counted && b.SpentUSD+b.RunningUSD >= b.CapUSD: // a cap of 0 takes no job
		return runnerError(http.StatusPaymentRequired, "budget", "Monthly spend cap ($%.2f) reached.", b.CapUSD)
	case !counted && active >= st.Config.MaxConcurrent:
		return runnerError(http.StatusConflict, "busy", "Runner is at maxConcurrent (%d/%d).", active, st.Config.MaxConcurrent)
	}
	return nil
}

func (h *sandboxHost) submit(req *http.Request) (int, any, error) {
	ctx := req.Context()
	spec, bundle, err := h.readSubmission(req)
	if bundle != nil {
		defer os.Remove(bundle.Name())
		defer bundle.Close()
	}
	if err != nil {
		return 0, nil, err
	}
	sz, ok := mode.LookupSize(spec.Size)
	if !ok || !slices.Contains(h.p.limits().Sizes, spec.Size) {
		return 0, nil, runnerError(http.StatusBadRequest, "invalid", "Invalid size %q; expected one of %s.", spec.Size, strings.Join(h.p.limits().Sizes, ", "))
	}
	st, err := h.load(ctx)
	if err != nil {
		return 0, nil, err
	}
	if st.job(spec.ID) == nil && len(st.activeJobs()) >= st.Config.MaxConcurrent {
		if _, err := h.refresh(ctx, st); err != nil {
			return 0, nil, err
		}
	}

	var known *cloudJob
	var ttl time.Duration
	now := h.now()
	err = h.update(ctx, func(st *sandboxState) error {
		j := st.job(spec.ID)
		if j != nil && j.State == "lost" && j.StartedAt == nil && !j.BilledTo.After(now) {
			// It was turned away here, and its turn in the queue came again.
			st.Jobs = slices.DeleteFunc(st.Jobs, func(o *sandboxJob) bool { return o == j })
			j = nil
		}
		if j != nil {
			v := h.view(*j, st, sandboxSeen{})
			known = &v
			return nil
		}
		if spec.TimeoutSec == 0 {
			spec.TimeoutSec = st.Config.MaxTimeoutSec
		}
		if spec.TimeoutSec > st.Config.MaxTimeoutSec {
			return runnerError(http.StatusBadRequest, "timeout_cap", "Requested timeoutSec (%d) exceeds runner maxTimeoutSec (%d).", spec.TimeoutSec, st.Config.MaxTimeoutSec)
		}
		if err := h.admit(st, spec.Counted); err != nil {
			return err
		}
		keep := time.Duration(st.Config.KeepSec) * time.Second
		ttl = min(time.Duration(spec.TimeoutSec)*time.Second+sandboxGrace+max(keep, sandboxUnseen), h.p.limits().MaxLife)
		st.Jobs = append(st.Jobs, &sandboxJob{
			ID: spec.ID, Size: spec.Size, State: "queued", RateUSD: h.p.rate(sz), TimeoutSec: spec.TimeoutSec,
			CreatedAt: now, Deadline: now.Add(sandboxStartTTL),
		})
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	if known != nil {
		return http.StatusOK, known, nil
	}

	ref, step, err := h.start(ctx, spec, sz, bundle, ttl)
	if err == nil {
		return http.StatusCreated, map[string]string{"id": spec.ID, "state": "queued"}, nil
	}
	// Whatever failed, the sandbox goes.
	after := context.WithoutCancel(ctx)
	killed := h.killQuietly(after, ref) && !(step == sandboxCreating && ref.ID == "" && unanswered(err))
	j, uerr := h.updateJob(after, spec.ID, func(j *sandboxJob) {
		if step == sandboxLaunching && !killed {
			return // the job may be running, and its record is what finds it again
		}
		ended, billedTo := h.now(), j.Deadline
		if killed {
			billedTo = ended
			j.StartedAt = nil // so its next turn in the queue starts it anew
		}
		j.endUnread(ended, billedTo)
	})
	if uerr == nil {
		switch {
		case j.State == "done": // another box process read its result already
			return http.StatusCreated, map[string]string{"id": spec.ID, "state": "queued"}, nil
		case j.State == "cancelled": // not turned away, which would run it elsewhere
			return 0, nil, runnerError(http.StatusFailedDependency, "cancelled", "Job %s was cancelled while it started.", spec.ID)
		case j.active(): // nor this, which would run it twice
			return 0, nil, runnerError(http.StatusBadGateway, "unavailable", "job %s may have started, and its sandbox couldn't be deleted: %v", spec.ID, err)
		}
	}
	return 0, nil, errors.Join(startError(err), uerr)
}

// unanswered says a request may have been carried out although it failed.
func unanswered(err error) bool {
	var se *cloudHTTPStatusError
	return !errors.As(err, &se) || passingStatus(se.status) && se.status != http.StatusServiceUnavailable
}

// killQuietly reports whether the sandbox is gone. One that isn't goes at its Deadline.
func (h *sandboxHost) killQuietly(ctx context.Context, ref sandboxRef) bool {
	if ref.ID == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return h.p.kill(ctx, ref) == nil
}

// readSubmission reads the spec, and spools the bundle to a file so its size is known.
func (h *sandboxHost) readSubmission(req *http.Request) (*cloudJobSpec, *os.File, error) {
	bad := func(err error) error {
		return runnerError(http.StatusBadRequest, "invalid", "bad submission: %v", err)
	}
	mr, err := req.MultipartReader()
	if err != nil {
		return nil, nil, bad(err)
	}
	var spec *cloudJobSpec
	var bundle *os.File
	for {
		var part *multipart.Part
		if part, err = mr.NextPart(); err != nil {
			break
		}
		switch part.FormName() {
		case "spec":
			spec = &cloudJobSpec{}
			err = json.NewDecoder(part).Decode(spec)
		case "bundle":
			if bundle == nil {
				if bundle, err = os.CreateTemp("", "box-bundle-"); err == nil {
					_, err = io.Copy(bundle, part)
				}
			}
		}
		if err != nil {
			break
		}
	}
	switch {
	case err != io.EOF:
		return nil, bundle, bad(err)
	case spec == nil || bundle == nil:
		return nil, bundle, bad(errors.New("it needs a spec and a bundle"))
	}
	_, err = bundle.Seek(0, io.SeekStart)
	return spec, bundle, err
}

// sandboxStep is how far start got.
type sandboxStep int

const (
	sandboxPreparing sandboxStep = iota
	sandboxCreating              // the service was asked for a sandbox
	sandboxLaunching             // the sandbox was told to run the job
)

// start makes the job's sandbox and launches the job in it. The ref it returns with an error is a
// sandbox to delete.
func (h *sandboxHost) start(ctx context.Context, spec *cloudJobSpec, sz mode.Size, bundle io.ReadSeeker, ttl time.Duration) (sandboxRef, sandboxStep, error) {
	image, err := h.p.image(ctx, sz)
	if err != nil {
		return sandboxRef{}, sandboxPreparing, err
	}
	step := sandboxCreating
	created := h.now()
	ref, err := h.p.create(ctx, sandboxSpec{Job: spec.ID, Size: sz, Image: image, TTL: sandboxStartTTL, Repo: spec.HistoryKey})
	if err != nil {
		return ref, step, err
	}
	// Recorded at once: cancel and the bill need it if the rest is slow or we die.
	j, err := h.updateJob(context.WithoutCancel(ctx), spec.ID, func(j *sandboxJob) {
		j.Sandbox, j.CreatedAt, j.Deadline = ref, created, created.Add(sandboxStartTTL)
	})
	if err != nil {
		return ref, step, err
	}
	if !j.active() {
		return ref, step, errors.New("the job was cancelled")
	}
	if err := h.restore(ctx, ref, spec, bundle); err != nil {
		return ref, step, err
	}
	if err := h.p.write(ctx, ref, h.control("repo.bundle"), bundle); err != nil {
		return ref, step, fmt.Errorf("upload the checkout: %w", err)
	}
	if err := h.p.write(ctx, ref, h.control("run.sh"), strings.NewReader(h.runScript(spec))); err != nil {
		return ref, step, fmt.Errorf("upload the job: %w", err)
	}
	// Recorded before the sandbox gets its long life, so that if we die from here on, whoever asks
	// next looks into the sandbox: it finds the job, or that nothing launched it.
	j, err = h.updateJob(context.WithoutCancel(ctx), spec.ID, func(j *sandboxJob) {
		started := h.now()
		j.State, j.StartedAt, j.Deadline = "running", &started, started.Add(ttl)
	})
	if err != nil {
		return ref, step, err
	}
	if !j.active() {
		return ref, step, errors.New("the job was cancelled")
	}
	if err := h.p.extend(ctx, ref, ttl); err != nil {
		return ref, step, fmt.Errorf("set the sandbox's time limit: %w", err)
	}
	step = sandboxLaunching
	_, exit, err := h.exec(ctx, ref, h.launchScript())
	if err == nil && exit != 0 {
		err = fmt.Errorf("the job's script didn't start (exit %d)", exit)
	}
	return ref, step, err
}

// history answers which of a repo's commits a job can get back. It goes by what the last job saw,
// since only a sandbox can look.
func (h *sandboxHost) history(body io.Reader) (map[string][]string, error) {
	var ask struct {
		Key     string
		Commits []string
	}
	if err := json.NewDecoder(body).Decode(&ask); err != nil {
		return nil, runnerError(http.StatusBadRequest, "invalid", "bad history request: %v", err)
	}
	held := h.readHistory()[ask.Key]
	have := slices.DeleteFunc(ask.Commits, func(c string) bool { return !slices.Contains(held, c) })
	return map[string][]string{"have": have}, nil
}

// readHistory is, by repo, the commits its history held when a job last looked (historyScript).
func (h *sandboxHost) readHistory() map[string][]string {
	all := map[string][]string{}
	if raw, err := os.ReadFile(h.historyPath()); err == nil {
		json.Unmarshal(raw, &all)
	}
	return all
}

// setHistory runs inside update, whose lock orders the writers.
func (h *sandboxHost) setHistory(repo string, commits []string) error {
	all := h.readHistory()
	all[repo] = commits
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return retryInUse(func() error { return writeSecretFile(h.historyPath(), raw) })
}

// historyPath isn't state.json because an older box, such as a running session's MCP server, writes
// that back without what it doesn't know.
func (h *sandboxHost) historyPath() string { return filepath.Join(h.dir, "history.json") }

// restore puts the commits that the bundle leaves out into the job's checkout. If the history no
// longer has them, the run is turned away and the next one sends the full bundle.
func (h *sandboxHost) restore(ctx context.Context, ref sandboxRef, spec *cloudJobSpec, bundle io.ReadSeeker) error {
	needs, err := bundleNeeds(bundle)
	if err != nil || len(needs) == 0 {
		return err
	}
	execCtx, cancel := context.WithTimeout(ctx, sandboxRestoreWait)
	defer cancel()
	_, exit, err := h.p.exec(execCtx, ref, h.restoreScript(spec, needs))
	if err == nil && exit == 0 {
		return nil
	}
	if err == nil {
		err = errors.New("it no longer has the commits this run left out")
	}
	return errors.Join(fmt.Errorf("couldn't get the repo's history there, so the next run sends all of it: %w", err),
		h.update(context.WithoutCancel(ctx), func(*sandboxState) error { return h.setHistory(spec.HistoryKey, nil) }))
}

// bundleNeeds is the commits a bundle builds on without holding them.
func bundleNeeds(bundle io.ReadSeeker) ([]string, error) {
	if _, err := bundle.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var needs []string
	for r := bufio.NewReader(bundle); ; {
		line, err := r.ReadString('\n')
		if err != nil || line == "\n" { // the header's end
			_, err := bundle.Seek(0, io.SeekStart)
			return needs, err
		}
		if rest, ok := strings.CutPrefix(line, "-"); ok {
			commit, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
			needs = append(needs, commit)
		}
	}
}

func (h *sandboxHost) exec(ctx context.Context, ref sandboxRef, script string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, sandboxExecTimeout)
	defer cancel()
	return h.p.exec(ctx, ref, script)
}

// observe asks a job's sandbox how it is, waiting up to wait seconds for it to end or for its log
// to outgrow last, and records an end it finds. An ended job answers from this machine.
func (h *sandboxHost) observe(ctx context.Context, j sandboxJob, wait int, last int64) (sandboxJob, sandboxSeen, error) {
	if !j.active() {
		return j, sandboxSeen{size: j.LogBytes}, nil
	}
	if h.now().After(j.Deadline.Add(h.p.limits().ReadableAfter)) {
		// Its time limit passed, and nobody read how it ended.
		j, err := h.lost(ctx, j)
		return j, sandboxSeen{size: j.LogBytes}, err
	}
	if j.State == "queued" {
		if wait > 0 { // another box process is starting it
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		return j, sandboxSeen{}, ctx.Err()
	}
	out, exit, err := h.exec(ctx, j.Sandbox, h.statusScript(min(wait, 20), last))
	if errors.Is(err, errSandboxGone) {
		j, err := h.lost(ctx, j)
		return j, sandboxSeen{size: j.LogBytes}, err
	}
	if err != nil {
		return j, sandboxSeen{}, providerError(err)
	}
	seen, ok := parseSandboxSeen(out)
	if exit != 0 || !ok {
		return j, sandboxSeen{}, fmt.Errorf("couldn't read the job's state in its sandbox (exit %d)", exit)
	}
	if seen.unstarted && j.StartedAt != nil && h.now().Sub(*j.StartedAt) > sandboxLaunchWait {
		j, err := h.lost(ctx, j) // box died before it launched the job
		return j, sandboxSeen{size: j.LogBytes}, err
	}
	if seen.exit == nil && (seen.alive || seen.unstarted) {
		return j, seen, nil
	}
	if j, err = h.finish(ctx, j, seen, false); err != nil {
		return j, seen, err
	}
	seen.size = j.LogBytes
	return j, seen, nil
}

// lost ends a job whose result can't be read. It deletes the sandbox first, in case it is there after
// all. While that fails the job stays on the books, until the Deadline ends the sandbox anyway.
func (h *sandboxHost) lost(ctx context.Context, j sandboxJob) (sandboxJob, error) {
	if j.Sandbox.ID != "" {
		if err := h.p.kill(ctx, j.Sandbox); err != nil && h.now().Before(j.Deadline) {
			return j, fmt.Errorf("delete a lost job's sandbox: %w", providerError(err))
		}
	}
	return h.updateJob(context.WithoutCancel(ctx), j.ID, func(j *sandboxJob) {
		now := h.now()
		billedTo := now
		if billedTo.After(j.Deadline) {
			billedTo = j.Deadline
		}
		j.endUnread(now, billedTo)
	})
}

// finish saves an ended job's log and report here, records its end, and then has the service keep
// the sandbox only as long as box pull may want it. If the log can't be copied it may leave all that
// for the next asker, but not when last says there may be none.
func (h *sandboxHost) finish(ctx context.Context, j sandboxJob, seen sandboxSeen, last bool) (sandboxJob, error) {
	tmp, size, err := h.copyLog(ctx, j, seen.tail)
	defer os.Remove(tmp)
	if err != nil && !last && h.retryLog(ctx, seen, err) {
		return j, fmt.Errorf("read the ended job's log: %w", providerError(err))
	}
	if len(seen.report) > 0 {
		if err := retryInUse(func() error { return writeSecretFile(h.reportPath(j.ID), seen.report) }); err != nil {
			return j, err
		}
	}
	// From here on it finishes even if the caller goes away.
	ctx = context.WithoutCancel(ctx)
	var keep time.Duration
	first := false
	err = h.update(ctx, func(st *sandboxState) error {
		rec := st.job(j.ID)
		if rec == nil {
			return runnerError(http.StatusNotFound, "not_found", "No such job %s.", j.ID)
		}
		if rec.active() {
			if err := h.keepLog(j.ID, tmp); err != nil {
				return err
			}
			first = true
			now := h.now()
			ended := now
			if seen.ended != nil {
				ended = *seen.ended
			}
			rec.endUnread(ended, rec.Deadline) // billed to there until keep or kill below says otherwise
			rec.LogBytes = size
			if seen.repo != "" {
				h.setHistory(seen.repo, seen.history) // without it the next run uploads more
			}
			if seen.exit != nil {
				rec.State, rec.Exit = "done", seen.exit
				keep = time.Duration(st.Config.KeepSec) * time.Second
			}
		}
		j = *rec
		return nil
	})
	if err != nil || !first {
		return j, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	until := h.now()
	if keep > 0 && h.p.keep(ctx, j.Sandbox, keep) == nil {
		until = until.Add(keep)
	} else {
		keep = 0
		if !h.killQuietly(ctx, j.Sandbox) {
			return j, nil
		}
	}
	err = h.update(ctx, func(st *sandboxState) error {
		rec := st.job(j.ID)
		if rec == nil {
			return nil
		}
		billed := until
		if h.p.limits().KeepFree {
			billed = until.Add(-keep)
		}
		rec.BilledTo = &billed
		if keep > 0 {
			rec.KeepUntil = &until
		}
		j = *rec
		return nil
	})
	return j, err
}

// retryLog says whether an ended job whose log couldn't be copied is worth leaving for the next
// asker: for a minute after its end, if the failure may pass. After that its exit code matters more.
func (h *sandboxHost) retryLog(ctx context.Context, seen sandboxSeen, err error) bool {
	if ctx.Err() != nil {
		return true // this asker left or ran out of time, which says nothing about the log
	}
	var se *cloudHTTPStatusError
	if errors.Is(err, errSandboxGone) || errors.As(providerError(err), &se) && !passingStatus(se.status) {
		return false
	}
	return seen.ended != nil && h.now().Sub(*seen.ended) < time.Minute
}

// copyLog copies the job's log to a file beside where keepLog puts it, and returns its name and size.
// If the log is too long or reading it fails, the copy is what was read, a line that says so, and
// tail, the log's end.
func (h *sandboxHost) copyLog(ctx context.Context, j sandboxJob, tail string) (string, int64, error) {
	dir := filepath.Dir(h.logPath(j.ID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(dir, ".log-")
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var n int64
	rc, rerr := h.p.read(ctx, j.Sandbox, h.control("log"))
	if rerr == nil {
		n, rerr = io.Copy(f, io.LimitReader(rc, h.maxLog+1))
		rc.Close()
	}
	note := ""
	switch {
	case rerr != nil && n+int64(len(tail)) > 0:
		note = "the rest of this log couldn't be copied"
	case n > h.maxLog:
		note = fmt.Sprintf("this log is longer than the %d MiB box keeps", h.maxLog>>20)
	}
	if note != "" {
		if tail != "" {
			note += "; it ends with:"
		}
		m, err := fmt.Fprintf(f, "\n[box] %s\n%s", note, tail)
		n += int64(m)
		rerr = errors.Join(rerr, err)
	}
	return f.Name(), n, errors.Join(rerr, f.Close())
}

// keepLog makes copyLog's copy the job's log. A process does so as it records the job's end, with the
// state locked, so one that finds the end recorded doesn't put its partial copy over a whole one.
func (h *sandboxHost) keepLog(id, tmp string) error {
	if tmp == "" {
		return nil
	}
	return retryInUse(func() error { return os.Rename(tmp, h.logPath(id)) })
}

func (h *sandboxHost) localLog(id string, offset, limit int64) ([]byte, int64, error) {
	f, err := os.Open(h.logPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	b, err := io.ReadAll(io.NewSectionReader(f, offset, limit))
	return b, fi.Size(), err
}

func (h *sandboxHost) log(ctx context.Context, j sandboxJob, offset, limit int64) (dash.LogChunk, error) {
	limit = max(1, min(limit, dash.MaxLogChunk))
	var data []byte
	var size int64
	var err error
	switch {
	case !j.active():
		data, size, err = h.localLog(j.ID, offset, limit)
	case j.State == "running":
		var out []byte
		var exit int
		out, exit, err = h.exec(ctx, j.Sandbox, h.logScript(offset, limit))
		if errors.Is(err, errSandboxGone) {
			err = nil // the job's own state says what became of it
			break
		}
		if err != nil {
			return dash.LogChunk{}, providerError(err)
		}
		head, body, ok := strings.Cut(string(out), "\n")
		if ok && exit == 0 {
			if size, err = strconv.ParseInt(head, 10, 64); err == nil {
				data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(body))
			}
		} else {
			err = fmt.Errorf("couldn't read the job's log in its sandbox (exit %d)", exit)
		}
	}
	if err != nil {
		return dash.LogChunk{}, err
	}
	next := offset + int64(len(data))
	chunk := dash.LogChunk{Offset: next, Data: string(data), EOF: next >= size, LogBytes: max(size, next)}
	if !utf8.Valid(data) {
		chunk.Data, chunk.DataBase64 = strings.ToValidUTF8(chunk.Data, "\uFFFD"), base64.StdEncoding.EncodeToString(data)
	}
	return chunk, nil
}

func (h *sandboxHost) cancel(ctx context.Context, j sandboxJob) (cloudCancelResponse, error) {
	j, err := h.end(ctx, j)
	if err != nil {
		return cloudCancelResponse{}, err
	}
	if j.Exit == nil {
		return cloudCancelResponse{}, runnerError(http.StatusFailedDependency, "lost", "job %s was lost: it left no exit code", j.ID)
	}
	return cloudCancelResponse{Cancelled: j.State == "cancelled", Exit: *j.Exit}, nil
}

// end cancels a job, unless it has ended by itself, and returns it as it ended.
func (h *sandboxHost) end(ctx context.Context, j sandboxJob) (sandboxJob, error) {
	if j.State == "running" { // it may have ended since anyone asked, with a result to keep
		seeCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		now, seen, err := h.observe(seeCtx, j, 0, 0)
		stop()
		switch {
		case err == nil:
			j = now
		case seen.exit != nil: // it ended, but its log is slow or can't be read: keep what there is
			saveCtx, stop := context.WithTimeout(ctx, 20*time.Second)
			defer stop()
			return h.finish(saveCtx, j, seen, true)
		}
	}
	if !j.active() {
		return j, nil
	}
	j, err := h.updateJob(ctx, j.ID, func(j *sandboxJob) { j.Cancelling = true })
	if err != nil || !j.active() {
		return j, err
	}
	var tmp string
	var size int64
	if j.State == "running" {
		saveCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		tmp, size, _ = h.copyLog(saveCtx, j, "") // what it printed so far; the cancel matters more
		defer os.Remove(tmp)
		cancel()
	}
	if j.Sandbox.ID != "" {
		if err := h.p.kill(ctx, j.Sandbox); err != nil {
			return j, fmt.Errorf("the sandbox couldn't be deleted, so job %s may still be running: %w", j.ID, providerError(err))
		}
	}
	// A job that is still starting has no sandbox yet: its submit sees this and deletes the one it made.
	var out sandboxJob
	err = h.update(context.WithoutCancel(ctx), func(st *sandboxState) error {
		rec := st.job(j.ID)
		if rec == nil {
			return runnerError(http.StatusNotFound, "not_found", "No such job %s.", j.ID)
		}
		if rec.active() || rec.State == "cancelled" { // a follower may have seen the sandbox go first
			now, code := h.now(), 137
			rec.State, rec.Exit, rec.EndedAt, rec.BilledTo = "cancelled", &code, &now, &now
			if size > rec.LogBytes && h.keepLog(j.ID, tmp) == nil {
				rec.LogBytes = size
			}
		}
		out = *rec
		return nil
	})
	return out, err
}

// stop cancels this machine's jobs and deletes every other sandbox on the account that box started:
// ones kept for box pull, ones whose record was lost, and other machines' too. It is the brake.
func (h *sandboxHost) stop(ctx context.Context) (cloudStopResponse, error) {
	var out cloudStopResponse
	st, err := h.load(ctx)
	if err != nil {
		return out, err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error
	each := func(fn func() (bool, error)) {
		wg.Go(func() {
			counted, err := fn()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
			} else if counted {
				out.Stopped++
			}
		})
	}
	for _, j := range st.activeJobs() {
		each(func() (bool, error) {
			ended, err := h.end(ctx, *j)
			return ended.State == "cancelled", err
		})
	}
	wg.Wait()
	left, err := h.p.list(ctx)
	if err != nil {
		return out, errors.Join(append(errs, fmt.Errorf("list the account's sandboxes: %w", providerError(err)))...)
	}
	now, err := h.load(ctx)
	if err != nil {
		return out, errors.Join(append(errs, err)...)
	}
	for _, s := range left {
		j := st.job(s.Job)
		if j != nil && j.active() {
			// Its sandbox was deleted with it above, and the service's list lags. A job that was
			// still starting may have got a sandbox since, and one that had ended keeps its own.
			if rec := now.job(s.Job); rec != nil && rec.State == "cancelled" && rec.Sandbox.ID == s.Ref.ID {
				continue
			}
		}
		each(func() (bool, error) {
			if err := h.p.kill(ctx, s.Ref); err != nil {
				return false, fmt.Errorf("delete sandbox %s: %w", s.Ref.ID, providerError(err))
			}
			return j == nil, nil
		})
	}
	wg.Wait()
	err = h.update(ctx, func(st *sandboxState) error {
		now := h.now()
		for _, j := range st.Jobs {
			if !j.active() && j.KeepUntil != nil && j.KeepUntil.After(now) {
				j.KeepUntil = &now
				if j.BilledTo.After(now) {
					j.BilledTo = &now
				}
			}
		}
		return nil
	})
	return out, errors.Join(append(errs, err)...)
}

// file streams a tar of one path in the job's checkout.
func (h *sandboxHost) file(ctx context.Context, j sandboxJob, rel string) (io.ReadCloser, error) {
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || strings.ContainsAny(rel, "\x00\\") || clean == ".." || strings.HasPrefix(clean, "../") {
		return nil, runnerError(http.StatusBadRequest, "invalid", "path must be relative to the checkout.")
	}
	gone := runnerError(http.StatusConflict, "gone", sandboxGoneMessage)
	if !j.active() && (j.KeepUntil == nil || !h.now().Before(*j.KeepUntil)) || j.State == "queued" {
		return nil, gone
	}
	repo, _, _ := strings.Cut(j.ID, ".")
	target := path.Join(h.root, repo, clean)
	tmp := h.control(fmt.Sprintf("pull-%d.tar", time.Now().UnixNano()))
	out, exit, err := h.exec(ctx, j.Sandbox, pullScript(target, tmp))
	switch {
	case errors.Is(err, errSandboxGone):
		return nil, gone
	case err != nil:
		return nil, providerError(err)
	case exit == 3:
		return nil, runnerError(http.StatusNotFound, "not_found", "%s is not in the job's checkout.", rel)
	case exit != 0:
		return nil, runnerError(http.StatusFailedDependency, "tar", "couldn't pack %s: %s", rel, firstLine(string(out)))
	}
	rc, err := h.p.read(ctx, j.Sandbox, tmp)
	if err != nil {
		return nil, providerError(err)
	}
	return &keptReader{ReadCloser: rc, done: func() {
		if j.KeepUntil == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if left := j.KeepUntil.Sub(h.now()); left > 0 {
			_ = h.p.keep(ctx, j.Sandbox, left)
		} else {
			h.killQuietly(ctx, j.Sandbox)
		}
	}}, nil
}

// keptReader runs done once the reader is closed.
type keptReader struct {
	io.ReadCloser
	done func()
	once sync.Once
}

func (r *keptReader) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.done)
	return err
}
