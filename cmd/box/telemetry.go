package main

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/mask"
)

// Local client-side flight recorder (#916): appends compact, secret-scrubbed
// JSONL events under <cache>/agent-box/telemetry/events-YYYY-MM-DD.jsonl so
// `box stats` can surface performance, Agent Experience (AX), and result
// delivery wins without sending any data off this machine.

const (
	telemetryVersion       = 1
	telemetryKeep          = 30 * 24 * time.Hour
	telemetryPruneInterval = 24 * time.Hour
	telemetryMaxFieldLen   = 160

	evTool     = "tool"
	evRunSetup = "run.setup"
	evDelivery = "delivery"
)

type telemetryEvent struct {
	V         int                `json:"v"`
	At        time.Time          `json:"at"`
	Type      string             `json:"type"`
	AttemptID string             `json:"attemptId,omitempty"`
	Job       string             `json:"job,omitempty"`
	Client    string             `json:"client,omitempty"`
	Session   string             `json:"session,omitempty"`
	Tool      *toolTelemetry     `json:"tool,omitempty"`
	Setup     *setupTelemetry    `json:"setup,omitempty"`
	Delivery  *deliveryTelemetry `json:"delivery,omitempty"`
}

type toolTelemetry struct {
	Name            string `json:"name"`
	DurMs           int64  `json:"durMs"`
	RespBytes       int    `json:"respBytes"`
	IsError         bool   `json:"isError,omitempty"`
	ErrKind         string `json:"errKind,omitempty"`
	Warnings        int    `json:"warnings,omitempty"`
	SafetyNet       bool   `json:"safetyNet,omitempty"`
	ClientCancelled bool   `json:"clientCancelled,omitempty"`

	State      string `json:"state,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	Size       string `json:"size,omitempty"`
	GPU        bool   `json:"gpu,omitempty"`
	NewBox     bool   `json:"new,omitempty"`
	Held       bool   `json:"held,omitempty"`
	Push       *bool  `json:"push,omitempty"`
	PinnedHost bool   `json:"pinnedHost,omitempty"`

	JobMode        string `json:"jobMode,omitempty"` // list, follow, page
	WaitZero       bool   `json:"waitZero,omitempty"`
	RedundantPoll  bool   `json:"redundantPoll,omitempty"`
	PostPushReread bool   `json:"postPushReread,omitempty"`

	Digest string `json:"digest,omitempty"` // pass, fail, none, other
}

type setupTelemetry struct {
	Repo         string `json:"repo,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Host         string `json:"host,omitempty"`
	HostKind     string `json:"hostKind,omitempty"` // incus, modal, daytona
	Size         string `json:"size,omitempty"`
	GPU          bool   `json:"gpu,omitempty"`
	BoxMode      string `json:"boxMode,omitempty"` // new, reused, started, ready, queued, cloud
	RouteMs      int64  `json:"routeMs,omitempty"`
	WakeMs       int64  `json:"wakeMs,omitempty"`
	SnapshotMs   int64  `json:"snapshotMs,omitempty"`
	BoxMs        int64  `json:"boxMs,omitempty"`
	IncCheckMs   int64  `json:"incCheckMs,omitempty"`
	UploadMs     int64  `json:"uploadMs,omitempty"`
	TotalSetupMs int64  `json:"totalSetupMs"`
	BundleBytes  int64  `json:"bundleBytes,omitempty"`
	SentBytes    int64  `json:"sentBytes,omitempty"`
	IncHit       bool   `json:"incHit,omitempty"`
	Fallbacks    int    `json:"fallbacks,omitempty"`
	QueuedStart  bool   `json:"queuedStart,omitempty"` // true for the eventual host start of a fleet-queued ticket
	Outcome      string `json:"outcome"`               // started, queued, refused, error
	FailPhase    string `json:"failPhase,omitempty"`
	Why          string `json:"why,omitempty"`
}

type deliveryTelemetry struct {
	Host               string `json:"host,omitempty"`
	HostKind           string `json:"hostKind,omitempty"`
	Method             string `json:"method"` // inline, held, push, hook, box_job, safety_net, superseded, cancelled
	State              string `json:"state"`  // done, lost, dropped, cancelled
	ExitCode           *int   `json:"exitCode,omitempty"`
	EndedToDeliveredMs int64  `json:"endedToDeliveredMs,omitempty"`
	BusyPolls          int    `json:"busyPolls,omitempty"`
	SendRetries        int    `json:"sendRetries,omitempty"`
	Batched            int    `json:"batched,omitempty"`
	Superseded         int    `json:"superseded,omitempty"`
	Digest             string `json:"digest,omitempty"`
	TailBytes          int    `json:"tailBytes,omitempty"`

	QueueMs   *int64 `json:"queueMs,omitempty"`
	BoxMs     *int64 `json:"boxMs,omitempty"`
	WaitMs    *int64 `json:"waitMs,omitempty"`
	SyncMs    *int64 `json:"syncMs,omitempty"`
	CommandMs *int64 `json:"commandMs,omitempty"`
}

// runTrace accumulates timing and outcome details across one App.Run call.
// It is nil outside App.Run and always touched on a single goroutine.
type runTrace struct {
	attemptID string
	began     time.Time
	setupDone time.Time
	job       string
	setup     setupTelemetry
}

func newRunTrace(attemptID string, began time.Time) *runTrace {
	return &runTrace{attemptID: attemptID, began: began}
}

func (t *runTrace) markSetupDone(at time.Time) {
	if t != nil && t.setupDone.IsZero() {
		t.setupDone = at
	}
}

func (t *runTrace) setBundle(fullPath, sentPath string) {
	if t == nil {
		return
	}
	if fullPath != "" {
		if st, err := os.Stat(fullPath); err == nil {
			t.setup.BundleBytes = st.Size()
		}
	}
	if sentPath != "" {
		if st, err := os.Stat(sentPath); err == nil {
			t.setup.SentBytes = st.Size()
		}
	}
	if t.setup.SentBytes == 0 && t.setup.BundleBytes > 0 {
		t.setup.SentBytes = t.setup.BundleBytes
	}
	t.setup.IncHit = fullPath != "" && sentPath != "" && sentPath != fullPath &&
		t.setup.BundleBytes > 0 && t.setup.SentBytes > 0 && t.setup.SentBytes < t.setup.BundleBytes
}

// telemetryDir is where local flight-recorder JSONL files live, or "" when
// App has no state directory (e.g. unit tests without StateDir).
func (a *App) telemetryDir() string {
	if a.StateDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.StateDir), "telemetry")
}

// telemetryOff reports whether local telemetry is disabled by BOX_TELEMETRY.
func (a *App) telemetryOff() bool {
	switch strings.ToLower(strings.TrimSpace(a.getenv("BOX_TELEMETRY"))) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

func (a *App) newAttemptID() string {
	if a.telemetryDir() == "" || a.telemetryOff() {
		return ""
	}
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	return now().UTC().Format("20060102-150405") + "-" + randHex()
}

// canonicalToolName returns name when it is a registered MCP tool, else "unknown",
// so unvalidated client input is never persisted verbatim.
func canonicalToolName(name string) string {
	for _, t := range tools {
		if t.Name == name {
			return name
		}
	}
	return "unknown"
}

// canonicalSize returns the normalized box size name, "" if empty, or "invalid"
// when the caller passed an unrecognized size.
func canonicalSize(raw string) string {
	if raw == "" {
		return ""
	}
	if sz, err := lookupSize(raw); err == nil {
		return sz.Name
	}
	return "invalid"
}

// recordTelemetry appends one best-effort event to today's telemetry JSONL
// file. Any error is silently ignored so telemetry never affects callers.
func (a *App) recordTelemetry(ev telemetryEvent) {
	dir := a.telemetryDir()
	if dir == "" || a.telemetryOff() {
		return
	}
	ev.V = telemetryVersion
	if ev.At.IsZero() {
		if a.Now != nil {
			ev.At = a.Now()
		} else {
			ev.At = time.Now()
		}
	}
	ev.At = ev.At.UTC()
	if ev.Client == "" {
		ev.Client = cmp.Or(a.Client.Name, "cli")
	}
	if ev.Session == "" {
		ev.Session, _ = a.session()
	}
	scrubTelemetry(&ev)

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ev); err != nil {
		return
	}
	path := filepath.Join(dir, "events-"+ev.At.Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(buf.Bytes())
	_ = f.Close()
	a.maybePruneTelemetry(dir, ev.At)
}

func scrubTelemetry(ev *telemetryEvent) {
	clean := func(s string) string {
		if s == "" {
			return ""
		}
		s = strings.TrimSpace(mask.Mask(plainText(s)))
		if len(s) > telemetryMaxFieldLen {
			s = strings.ToValidUTF8(s[:telemetryMaxFieldLen], "")
		}
		return s
	}
	ev.AttemptID = clean(ev.AttemptID)
	if ev.Job != "" {
		if id, err := parseJobID(ev.Job); err == nil && len(id.ID) <= maxQualifiedJobIDLength {
			ev.Job = clean(id.ID)
		} else {
			ev.Job = ""
		}
	}
	ev.Client = clean(ev.Client)
	ev.Session = clean(ev.Session)
	if ev.Tool != nil {
		ev.Tool.Name = canonicalToolName(ev.Tool.Name)
		ev.Tool.ErrKind = clean(ev.Tool.ErrKind)
		ev.Tool.State = clean(ev.Tool.State)
		ev.Tool.Size = canonicalSize(ev.Tool.Size)
		ev.Tool.JobMode = clean(ev.Tool.JobMode)
		ev.Tool.Digest = clean(ev.Tool.Digest)
	}
	if ev.Setup != nil {
		ev.Setup.Repo = clean(ev.Setup.Repo)
		ev.Setup.Kind = clean(ev.Setup.Kind)
		ev.Setup.Host = clean(ev.Setup.Host)
		ev.Setup.HostKind = clean(ev.Setup.HostKind)
		ev.Setup.Size = clean(ev.Setup.Size)
		ev.Setup.BoxMode = clean(ev.Setup.BoxMode)
		ev.Setup.Outcome = clean(ev.Setup.Outcome)
		ev.Setup.FailPhase = clean(ev.Setup.FailPhase)
		ev.Setup.Why = clean(ev.Setup.Why)
	}
	if ev.Delivery != nil {
		ev.Delivery.Host = clean(ev.Delivery.Host)
		ev.Delivery.HostKind = clean(ev.Delivery.HostKind)
		ev.Delivery.Method = clean(ev.Delivery.Method)
		ev.Delivery.State = clean(ev.Delivery.State)
		ev.Delivery.Digest = clean(ev.Delivery.Digest)
	}
}

func (a *App) maybePruneTelemetry(dir string, now time.Time) {
	stamp := filepath.Join(dir, "pruned")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < telemetryPruneInterval {
		return
	}
	// Only advance the stamp once every expired file was removed, so a file
	// held open by a concurrent `box stats` reader on Windows is retried.
	if pruneTelemetryDir(dir, now, telemetryKeep) {
		_ = writeFile(stamp, []byte(now.UTC().Format(time.RFC3339)+"\n"))
		_ = os.Chtimes(stamp, now, now)
	}
}

func pruneTelemetryDir(dir string, now time.Time, keep time.Duration) bool {
	cut := now.UTC().Add(-keep).Truncate(24 * time.Hour)
	files, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	allOK := true
	for _, f := range files {
		base := filepath.Base(f)
		dayStr := strings.TrimSuffix(strings.TrimPrefix(base, "events-"), ".jsonl")
		day, err := time.Parse("2006-01-02", dayStr)
		if err != nil {
			continue
		}
		if day.Before(cut) {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				allOK = false
			}
		}
	}
	delivFiles, _ := filepath.Glob(filepath.Join(dir, "delivered", "*.deliv"))
	for _, f := range delivFiles {
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		if fi.ModTime().Before(cut) {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				allOK = false
			}
		}
	}
	return allOK
}

// readTelemetry reads telemetry events in [since, until] from dir, skipping
// corrupt lines or unsupported schema versions.
func readTelemetry(dir string, since, until time.Time) ([]telemetryEvent, error) {
	if dir == "" {
		return nil, nil
	}
	files, err := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	sinceDay := since.UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	untilDay := until.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	var out []telemetryEvent
	for _, path := range files {
		base := filepath.Base(path)
		dayStr := strings.TrimSuffix(strings.TrimPrefix(base, "events-"), ".jsonl")
		day, err := time.Parse("2006-01-02", dayStr)
		if err != nil || day.Before(sinceDay) || day.After(untilDay) {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 32<<10), 1<<20)
		for sc.Scan() {
			b := bytes.TrimSpace(sc.Bytes())
			if len(b) == 0 {
				continue
			}
			var ev telemetryEvent
			if json.Unmarshal(b, &ev) != nil || ev.V != telemetryVersion {
				continue
			}
			if !since.IsZero() && ev.At.Before(since) {
				continue
			}
			if !until.IsZero() && ev.At.After(until) {
				continue
			}
			out = append(out, ev)
		}
		_ = f.Close()
	}
	return out, nil
}

// classifyDigest categorizes a job's digest string for AX reporting.
func classifyDigest(digest string) string {
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return "none"
	}
	if testsFailed(digest) {
		return "fail"
	}
	if testsPassed(digest) {
		return "pass"
	}
	return "other"
}

// classifyToolError buckets a tool error or refusal into a stable AX error kind.
func classifyToolError(msg, state string, isErr bool) string {
	if !isErr && state != stateRefused && state != statePaused && state != jobDied {
		return ""
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "secret") || strings.Contains(low, "refused env") ||
		strings.Contains(low, "looks like a secret") || strings.Contains(low, "token, secret"):
		return "secret_env"
	case strings.Contains(low, "bad arguments") || strings.Contains(low, "is required") ||
		strings.Contains(low, "are required") ||
		strings.Contains(low, "characters:") || strings.Contains(low, "must be") ||
		strings.Contains(low, "give port or off") || strings.Contains(low, "give note too") ||
		strings.Contains(low, "takes a duration") || strings.Contains(low, "unknown size") ||
		strings.Contains(low, "bad box name") || strings.Contains(low, "cannot be used with") ||
		strings.Contains(low, "don't mix") || strings.Contains(low, "unknown tool") ||
		strings.Contains(low, "keepfor") || strings.Contains(low, "no command given") ||
		strings.Contains(low, "invalid") && strings.Contains(low, "path"):
		return "validation"
	case strings.Contains(low, "my pc"):
		return "mypc"
	case strings.Contains(low, "gpu") && (strings.Contains(low, "in use") || strings.Contains(low, "no gpu")):
		return "gpu_busy"
	case state == stateRefused || strings.Contains(low, "no room") || strings.Contains(low, "cap reached") ||
		strings.Contains(low, "cloud busy") || strings.Contains(low, "full"):
		return "capacity"
	case strings.Contains(low, "no job ") || strings.Contains(low, "not found") || strings.Contains(low, "no such"):
		return "not_found"
	case strings.Contains(low, "cancelled") || strings.Contains(low, "canceled"):
		return "cancelled"
	case strings.Contains(low, "timed out") || strings.Contains(low, "deadline exceeded"):
		return "timeout"
	case strings.Contains(low, "unreachable") || strings.Contains(low, "connection refused") ||
		strings.Contains(low, "out of reach") || strings.Contains(low, "offline") ||
		strings.Contains(low, "dial tcp") || strings.Contains(low, "eof"):
		return "unreachable"
	case state == jobDied || strings.Contains(low, "is lost") || strings.Contains(low, "died"):
		return "lost"
	case state == statePaused:
		return "paused"
	default:
		return "other"
	}
}

// hostKindOf normalizes a fleetHost into "incus", "modal", "daytona", etc.
func hostKindOf(h *fleetHost) string {
	if h == nil || h.Kind == "" {
		return "incus"
	}
	return h.Kind
}

// fillDeliveryPhases populates structured phase milliseconds from timingLine text.
func fillDeliveryPhases(d *deliveryTelemetry, timing string) {
	if d == nil || timing == "" {
		return
	}
	_, rest, ok := strings.Cut(timing, ": ")
	if !ok {
		return
	}
	for part := range strings.SplitSeq(rest, " · ") {
		fields := strings.Fields(part)
		if len(fields) < 2 || fields[1] == "?" {
			continue
		}
		dur, err := parseElapsedMs(fields[1])
		if err != nil {
			continue
		}
		v := dur
		switch fields[0] {
		case "queue":
			d.QueueMs = &v
		case "box":
			d.BoxMs = &v
		case "wait":
			d.WaitMs = &v
		case "sync":
			d.SyncMs = &v
		case "command":
			d.CommandMs = &v
		}
	}
}

// parseElapsedMs parses elapsed() strings like "45s", "6m12s", or "1h02m03s" to ms.
func parseElapsedMs(s string) (int64, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, strconv.ErrRange
	}
	return d.Milliseconds(), nil
}

// canonicalDeliveryKey resolves moved tickets and normalizes bare vs qualified
// job IDs on the same host to one stable key so delivery deduplication and
// post-push reread detection agree regardless of which ID form a caller passed.
func (a *App) canonicalDeliveryKey(job string) (resolved, key string, ok bool) {
	if job == "" {
		return "", "", false
	}
	if next := a.movedTo(job); next != "" {
		job = next
	}
	id, err := parseJobID(job)
	if err != nil || len(id.ID) > maxQualifiedJobIDLength {
		return "", "", false
	}
	tag := id.hostTag
	if tag == "" {
		// A bare ID belongs to the host saved with the job: the default host may
		// have changed since.
		host := fleetHost{Remote: a.Remote, Project: a.Project}
		if rec, err := a.readWatchRecord(id.ID); err == nil && rec.Host != nil {
			host = *rec.Host
		}
		if t, err := jobHostTag(host); err == nil {
			tag = t
		}
	}
	return id.ID, tag + "~" + id.Bare, true
}

func (a *App) deliveryMarkerPath(job string) (resolved, path string, ok bool) {
	dir := a.telemetryDir()
	if dir == "" {
		return "", "", false
	}
	resolved, key, ok := a.canonicalDeliveryKey(job)
	if !ok {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(key))
	return resolved, filepath.Join(dir, "delivered", hex.EncodeToString(sum[:16])+".deliv"), true
}

// deliveryMethod returns the recorded delivery method for job ("inline",
// "held", "push", "hook", "box_job", "cancelled", "superseded"), or "" if none.
func (a *App) deliveryMethod(job string) string {
	_, p, ok := a.deliveryMarkerPath(job)
	if !ok {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// wasPushedOrHeld reports whether job was already delivered asynchronously via
// push, hook, or held box_run (as opposed to an inline return or manual read).
func (a *App) wasPushedOrHeld(job string) bool {
	switch a.deliveryMethod(job) {
	case "push", "hook", "held":
		return true
	case "inline", "cancelled", "superseded":
		return false
	}
	// A box_job claim can follow a push that left only .notified (telemetry was
	// off, or an older box sent it), so .notified still decides.
	switch a.notifiedBy(job) {
	case "watcher", "hook", "box_run":
		return true
	}
	return false
}

// claimDelivery atomically claims the first delivery telemetry event for job
// (after resolving any fleet ticket move and normalizing bare/qualified IDs)
// under <telemetry>/delivered/. Returns false if telemetry is off or another
// path already recorded delivery.
func (a *App) claimDelivery(job, method string) (resolved string, ok bool) {
	dir := a.telemetryDir()
	if dir == "" || a.telemetryOff() || job == "" {
		return job, false
	}
	resolved, markerPath, ok := a.deliveryMarkerPath(job)
	if !ok {
		return "", false
	}
	delivDir := filepath.Dir(markerPath)
	if err := os.MkdirAll(delivDir, 0o700); err != nil {
		return resolved, false
	}
	tmp, err := os.CreateTemp(delivDir, ".claim-*")
	if err != nil {
		return resolved, false
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.WriteString(method)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return resolved, false
	}
	err = os.Link(tmp.Name(), markerPath)
	return resolved, err == nil
}

// recordDelivery logs a deliveryTelemetry event once per job, computing
// endedToDeliveredMs from endedAt when non-zero.
func (a *App) recordDelivery(attemptID, job string, endedAt time.Time, d deliveryTelemetry) {
	resolved, ok := a.claimDelivery(job, d.Method)
	if !ok {
		return
	}
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	at := now().UTC()
	if !endedAt.IsZero() && d.EndedToDeliveredMs == 0 && at.After(endedAt) {
		d.EndedToDeliveredMs = at.Sub(endedAt).Milliseconds()
	}
	a.recordTelemetry(telemetryEvent{
		At:        at,
		Type:      evDelivery,
		AttemptID: attemptID,
		Job:       resolved,
		Delivery:  &d,
	})
}

func telemetryIntPtr(n int) *int { return &n }

func mcpResponseBytes(res map[string]any) int {
	if res == nil {
		return 0
	}
	b, err := json.Marshal(res)
	if err != nil {
		return 0
	}
	return len(b)
}

func mcpResultText(res map[string]any) string {
	if res == nil {
		return ""
	}
	if c, ok := res["content"].([]map[string]any); ok && len(c) > 0 {
		if s, ok := c[0]["text"].(string); ok {
			return s
		}
	}
	if sc, ok := res["structuredContent"].(map[string]any); ok {
		if s, ok := sc["error"].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
