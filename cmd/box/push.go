package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mask"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Push: a job that outlives box_run's inline wait is followed by a detached
// "box watch" process on the laptop. When the job ends, the watcher sends the
// result into the agent's T3 thread, so the agent can end its turn instead of
// waiting. docs/DESIGN.md ("Pushing results to the agent") has the why.
//
// The rule behind all of it: a duplicate notice is fine, a lost one is not.
//
// The laptop keeps a few small files per job in App.StateDir:
//
//	<job>.json       the record: thread, reason, command, worktree, qualified host locator
//	<job>.watch      the watcher's lease: "<token> <expiry>", renewed while it lives
//	<job>.ended      the job's end (exit code or lost, took, tail), written
//	                 before anything is sent
//	<job>.sending    a lease held while a send is under way
//	<job>.notified   the end reached the agent: made after t3 accepted the
//	                 push, by box_job or box job when it gives the session its
//	                 end, or by
//	                 box_cancel. Until it exists the end is still owed.
//	<job>.paused     the watcher already pushed the paused message
//	<job>.superseded a later run of the same command whose push tells this
//	                 job's end instead (push_supersede.go)
//
//	<job>.result     the exit code and output tail box read, pushed or not
//	                 (recordEnd), so box_job can give them after the box has gone
//	<job>.plan       a queued job's run, env values included, while it may still
//	                 move to another host (queue_move.go)
//	<job>.moving     a lease held while it moves

// deliverWait is the first wait between a detached watcher's tries to deliver a result T3
// didn't take (closed or restarting), doubling up to deliverWaitMax; it tries for
// watchDeliverFor, then leaves the result to the next box mcp's reconcile (#254).
const (
	deliverWait     = 30 * time.Second
	deliverWaitMax  = 5 * time.Minute
	watchDeliverFor = 24 * time.Hour
	deliverWakePoll = 5 * time.Second
)

// inlineWait is how long box_run follows a job, counted from the command's
// start, before it returns "running".
const inlineWait = 30 * time.Second

const (
	leaseBeat  = 20 * time.Second
	watchLease = 90 * time.Second
	sendLease  = 2 * time.Minute
	sendTry    = 60 * time.Second
	recordKeep = 7 * 24 * time.Hour
	tempKeep   = time.Hour
	tailLines  = 20
	// endedLines is how much of the tail a failure with no digest is pushed with.
	endedLines = 10
	// endedLinesAfterDigest is how many of the log's last lines follow a
	// failure digest; reasonChars is how much of the reason a push's first
	// line keeps.
	endedLinesAfterDigest = 3
	reasonChars           = 80
	endedKeep             = jobrun.EndedKeep
)

// Pusher sends a message into a T3 thread as its next turn, and says whether
// the thread is in a turn now. T3 queues what is sent to a busy thread and
// can't take it back, so the watcher asks first (waitUntilIdle).
type Pusher interface {
	Send(ctx context.Context, thread, message string) error
	Busy(ctx context.Context, thread string) (bool, error)
}

// t3CLI sends through the local T3 launcher with the message on stdin.
type t3CLI struct{ path, baseDir string }

func (c t3CLI) threadArgs(verb string, rest ...string) []string {
	args := []string{"thread", verb}
	if c.baseDir != "" {
		args = append(args, "--base-dir", c.baseDir)
	}
	return append(args, rest...)
}

func (c t3CLI) Busy(ctx context.Context, thread string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTry)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.path, c.threadArgs("show", "--messages", "0", "--json", thread)...)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("t3 thread show: %w", err)
	}
	return parseBusy(out)
}

// parseBusy reads t3 thread show --json. A thread with a question open for the
// user counts as busy, since T3 takes a message as the answer. Most such
// threads have an active run, but a question can outlive its run (Codex's
// async ones, and after T3 restarts).
func parseBusy(show []byte) (bool, error) {
	var v struct {
		Thread *struct {
			ActiveRunID string   `json:"activeRunId"`
			Questions   []string `json:"pendingQuestionRequestIds"` // left out when there are none
		} `json:"thread"`
	}
	if err := json.Unmarshal(show, &v); err != nil {
		return false, fmt.Errorf("t3 thread show: %w", err)
	}
	if v.Thread == nil {
		return false, errors.New("t3 thread show: no thread in its answer")
	}
	return v.Thread.ActiveRunID != "" || len(v.Thread.Questions) > 0, nil
}

func (c t3CLI) Send(ctx context.Context, thread, message string) error {
	ctx, cancel := context.WithTimeout(ctx, sendTry)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.path, c.threadArgs("send", thread, "-")...)
	cmd.Stdin = strings.NewReader(message)
	hideWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("t3 thread send: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

// findT3 locates T3 Code's CLI: the path T3 exports, else the launcher it
// writes under ~/.t3/bin (Codex starts MCP servers with a bare environment).
func findT3(getenv func(string) string) string {
	cands := []string{getenv("T3CODE_CLI_PATH")}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".t3", "bin", "t3.cmd"), filepath.Join(home, ".t3", "bin", "t3"))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// defaultStateDir is %LOCALAPPDATA%\agent-box\jobs on Windows.
func defaultStateDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "agent-box", "jobs")
}

// spawnWatcher starts `box watch` detached, so it outlives this process. On
// Windows it first tries to break away from this process's job object, which
// would kill the watcher with the MCP server. Codex starts MCP servers in a
// job that forbids that (access denied, seen 2026-11-25), so the watcher then
// starts inside it: it lives as long as the MCP server, which Codex keeps for
// its session, and if it dies the safety net restarts it (safetyNet).
func spawnWatcher(stateDir, job string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(stateDir, job+".watchlog"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	return startDetached(func(breakaway bool) error {
		cmd := exec.Command(exe, "watch", "--state", stateDir, job)
		cmd.Stdout, cmd.Stderr = logf, logf
		detach(cmd, breakaway)
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	})
}

// errWatcherInJob is the success of a watcher started inside the MCP
// client's job object: it dies with the MCP server, so the push is only as
// good as the server's life, and the agent is told so.
var errWatcherInJob = errors.New("the watcher runs inside the MCP client's job object")

// startDetached starts a process with breakaway, and again without it when
// the job object refuses breakaway (then errWatcherInJob).
func startDetached(start func(breakaway bool) error) error {
	err := start(true)
	if err != nil && breakawayDenied(err) {
		if err = start(false); err == nil {
			return errWatcherInJob
		}
	}
	if err != nil {
		return fmt.Errorf("can't start a detached watcher: %w", err)
	}
	return nil
}

// jobRecord is <job>.json.
type jobRecord struct {
	Job       string               `json:"job"`
	Thread    string               `json:"thread"` // the session the result is for
	T3BaseDir string               `json:"t3BaseDir,omitempty"`
	Host      *jobLocator          `json:"host,omitempty"`
	Source    *dash.SourceRevision `json:"source,omitempty"`
	// Session is Claude Code's session ID, when box_run ran under Claude
	// Code: box hook tells only that session, not a claude started inside it.
	Session  string `json:"session,omitempty"`
	Reason   string `json:"reason"`
	Command  string `json:"command"`
	Worktree string `json:"worktree"`
	GPU      bool   `json:"gpu"`
	New      bool   `json:"new"` // a throwaway box, kept endedKeep after the job
	// Queued is a job box_run handed to boxd's queue: the watcher follows it
	// through the queue first (waitQueued).
	Queued bool `json:"queued,omitempty"`
	// Env is a hash of the run's env, so a run with other env isn't a rerun.
	Env string `json:"env,omitempty"`
	// Moved is the job this one became when it moved to another host's queue, and MovedFrom the
	// one it was (queue_move.go).
	Moved     string `json:"moved,omitempty"`
	MovedFrom string `json:"movedFrom,omitempty"`
}

type jobLocator struct {
	Name         string `json:"name,omitempty"`
	Remote       string `json:"remote"`
	Project      string `json:"project"`
	DashboardURL string `json:"dashboard_url,omitempty"`
	Priority     int    `json:"priority,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	TokenFile    string `json:"token_file,omitempty"`
	Mode         string `json:"mode,omitempty"`
	ControllerID string `json:"controller_id,omitempty"`
	Role         string `json:"role,omitempty"`
}

func locateJobHost(h fleetHost) *jobLocator {
	return &jobLocator{
		Name:         h.Name,
		Remote:       h.Remote,
		Project:      h.Project,
		DashboardURL: h.DashboardURL,
		Priority:     h.Priority,
		Kind:         h.Kind,
		Endpoint:     h.Endpoint,
		TokenFile:    h.TokenFile,
		Mode:         h.Mode,
		ControllerID: h.ControllerID,
		Role:         h.Role,
	}
}

func (rec jobRecord) noticeJob() string {
	job := rec.Job
	if rec.Host != nil {
		job += onHost(rec.Host.Name)
	}
	if rec.MovedFrom != "" {
		job += " (was " + rec.MovedFrom + ")"
	}
	return job
}

func (rec jobRecord) watchHost(id jobID) (fleetHost, error) {
	if rec.Host == nil {
		return fleetHost{}, fmt.Errorf("no saved host for qualified job %s", id.ID)
	}
	host := fleetHost{
		Name:         rec.Host.Name,
		Remote:       rec.Host.Remote,
		Project:      rec.Host.Project,
		DashboardURL: rec.Host.DashboardURL,
		Priority:     rec.Host.Priority,
		Kind:         rec.Host.Kind,
		Endpoint:     rec.Host.Endpoint,
		TokenFile:    rec.Host.TokenFile,
		Mode:         rec.Host.Mode,
		ControllerID: rec.Host.ControllerID,
		Role:         rec.Host.Role,
	}
	tag, err := jobHostTag(host)
	if err != nil || (id.hostTag != "" && tag != id.hostTag) {
		return fleetHost{}, fmt.Errorf("saved host does not match job %s", id.ID)
	}
	if host.DashboardURL != "" && !validDashboardURL(host.DashboardURL) {
		return fleetHost{}, fmt.Errorf("invalid saved dashboard URL for job %s", id.ID)
	}
	if rec.Queued && id.hostTag != "" && host.Project != mode.Project {
		return fleetHost{}, fmt.Errorf("boxd cannot follow queued job %s in project %q", id.ID, host.Project)
	}
	return host, nil
}

func (a *App) watchTarget(rec jobRecord, id jobID) (*App, error) {
	if id.hostTag == "" && rec.Host == nil {
		return a, nil
	}
	host, err := rec.watchHost(id)
	if err != nil {
		return nil, err
	}
	return a.jobHostApp(host), nil
}

func (a *App) readWatchRecord(job string) (jobRecord, error) {
	var rec jobRecord
	if err := readJSON(a.statePath(job, ".json"), &rec); err != nil {
		return jobRecord{}, fmt.Errorf("no record of %s: %w", job, err)
	}
	if rec.Job != job {
		return jobRecord{}, fmt.Errorf("record does not match job %s", job)
	}
	return rec, nil
}

// jobEnd is <job>.ended: everything needed to send the end again.
type jobEnd struct {
	Code int  `json:"code"`
	Lost bool `json:"lost,omitempty"`
	// Dropped is a queued job that left the queue without running.
	Dropped    bool                 `json:"dropped,omitempty"`
	Took       int64                `json:"tookSeconds"`
	Tail       string               `json:"tail,omitempty"`
	Digest     string               `json:"digest,omitempty"`     // a test run's failure digest
	Timing     string               `json:"timing,omitempty"`     // where the run's time went (#255)
	Used       string               `json:"used,omitempty"`       // what it used of its box (#177)
	Completion string               `json:"completion,omitempty"` // observed along with the exit file
	Source     *dash.SourceRevision `json:"source,omitempty"`
	Host       string               `json:"host,omitempty"`
	Locator    *jobLocator          `json:"hostLocator,omitempty"` // identifies the target for bare job IDs
	Cost       *cloudCost           `json:"cost,omitempty"`
	Paused     []string             `json:"paused,omitempty"` // when box saw it paused (#319)
	// LogBytes is the log's whole length when box read the end, and <job>.log
	// its last keptLog bytes, so box_job pages them once the box is gone (#258).
	LogBytes int64 `json:"logBytes,omitempty"`

	endedAt time.Time // when the job ended, when endedElsewhere knows; not saved
}

// Early provenance builds stored the locator in the host field.
func (e *jobEnd) UnmarshalJSON(data []byte) error {
	type plainEnd jobEnd
	fields := struct {
		*plainEnd
		Host json.RawMessage `json:"host"`
	}{plainEnd: (*plainEnd)(e)}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields.Host) == 0 {
		return nil
	}
	if fields.Host[0] == '{' && e.Locator == nil {
		return json.Unmarshal(fields.Host, &e.Locator)
	}
	return json.Unmarshal(fields.Host, &e.Host)
}

const (
	completionExited    = "exited"
	completionCancelled = "cancelled"
)

// thread is the T3 thread of this session, or "".
func (a *App) thread() string {
	if id, src := a.session(); src == "t3" {
		return id
	}
	return ""
}

// canPush says whether a job's result can be pushed to this session.
func (a *App) canPush() bool {
	return a.thread() != "" && a.StateDir != "" && a.Push != nil && a.Spawn != nil
}

func (a *App) statePath(job, ext string) string { return filepath.Join(a.StateDir, job+ext) }

// writeFile replaces path whole: a uniquely named temporary file, then a rename.
func writeFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// claimBy creates <job><ext> exclusively, with who inside. It reports whether
// this call made it; an error is a filesystem failure, not "already there".
// The file is written whole under a unique temporary name and hard-linked into
// place, so it is never seen empty and only one link wins.
func (a *App) claimBy(job, ext, who string) (bool, error) {
	if a.StateDir == "" {
		return false, errors.New("no state directory")
	}
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(a.StateDir, ".claim-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.WriteString(who)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return false, err
	}
	switch err := os.Link(tmp.Name(), a.statePath(job, ext)); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrExist):
		return false, nil
	default:
		return false, err
	}
}

func (a *App) exists(job, ext string) bool {
	_, err := os.Stat(a.statePath(job, ext))
	return err == nil
}

// markRead marks a pushed job notified once box_job or box job has given its
// end to an agent session in the push's T3 profile: the session the push was
// for, or another one, such as a subagent's thread or a later session (#515).
// The agent has the details, so the watcher needn't push them again, and box
// job deletes a throwaway at once, so a later push would say a box is kept
// that is gone (#76). A duplicate turn costs more than a relayed result, but
// nothing else tells the push's own session once another one has read it
// (safetyNet skips a notified job), so a reader in another thread is told to
// pass the result on. A read from a person's terminal, with no thread, leaves
// the push to go. If the watcher pushed it in the same moment, the agent gets
// it twice.
func (a *App) markRead(job string, r JobResult, err error, who string) {
	if err != nil || r.State != stateDone || a.StateDir == "" || a.thread() == "" {
		return
	}
	rec, err := a.readWatchRecord(job)
	if err != nil || !rec.inProfile(a.t3BaseDir()) {
		return
	}
	if rec.Thread == "" || rec.Thread == a.thread() {
		a.markNotified(job, who)
		return
	}
	claimed, err := a.claimBy(job, ".notified", who+" in thread "+a.thread())
	if err != nil {
		a.warn("box: warning: recording that " + job + " was delivered: " + err.Error())
	} else if claimed {
		a.warn("box: " + job + " is thread " + rec.Thread + "'s run, and this read stops its push: pass the result on if that thread needs it.")
	}
}

// markNotified says the end reached the agent. A failure to write it only
// risks a duplicate notice, so it is a warning.
func (a *App) markNotified(job, who string) {
	if a.StateDir == "" {
		return
	}
	if who == "cancel" {
		if tag, err := jobHostTag(fleetHost{Remote: a.Remote, Project: a.Project}); err == nil {
			who += "\n" + tag
		}
	}
	if _, err := a.claimBy(job, ".notified", who); err != nil {
		a.warn("box: warning: recording that " + job + " was delivered: " + err.Error())
	}
}

// A lease is a file "<token> <expiry unix nanos>" made exclusively. A lease
// past its expiry may be taken over. Its holder renews it with its token.
var errLeaseHeld = errors.New("lease held")

func (a *App) leaseText(token string, ttl time.Duration) string {
	return token + " " + strconv.FormatInt(a.Now().Add(ttl).UnixNano(), 10)
}

func (a *App) readLease(job, ext string) (token string, expiry time.Time, ok bool) {
	b, err := os.ReadFile(a.statePath(job, ext))
	if err != nil {
		return "", time.Time{}, false
	}
	t, e, found := strings.Cut(string(b), " ")
	n, err := strconv.ParseInt(strings.TrimSpace(e), 10, 64)
	if !found || err != nil {
		return "", time.Time{}, true // a lease nobody can read: treat as expired
	}
	return t, time.Unix(0, n), true
}

func (a *App) leaseHeld(job, ext string) bool {
	_, exp, ok := a.readLease(job, ext)
	return ok && exp.After(a.Now())
}

func (a *App) acquireLease(ctx context.Context, job, ext string, ttl time.Duration) (string, error) {
	lock, err := a.lockLeases(ctx)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if a.leaseHeld(job, ext) {
		return "", errLeaseHeld
	}
	if err := retryInUse(func() error { return os.Remove(a.statePath(job, ext)) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	token := strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	won, err := a.claimBy(job, ext, a.leaseText(token, ttl))
	if err != nil {
		return "", err
	}
	if !won {
		return "", errLeaseHeld
	}
	return token, nil
}

// renewLease extends a lease this token holds; false means it was lost. When the lock or the file
// is only busy, the lease still stands and the next beat renews it: a watcher that stopped for that
// left its job's end untold.
func (a *App) renewLease(job, ext, token string, ttl time.Duration) bool {
	lock, err := a.lockLeasesBriefly()
	if err != nil {
		return true
	}
	defer lock.Close()
	if t, _, ok := a.readLease(job, ext); !ok || t != token {
		return false
	}
	// Into the same file: the text's length never changes, and a file that is replaced is missing
	// for a moment on Windows, so a reader (leaseHeld takes no lock) saw a held lease as free (#672).
	f, err := os.OpenFile(a.statePath(job, ext), os.O_WRONLY, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	f.WriteString(a.leaseText(token, ttl))
	return true
}

func (a *App) releaseLease(job, ext, token string) {
	lock, err := a.lockLeasesBriefly()
	if err != nil {
		return
	}
	defer lock.Close()
	if t, _, ok := a.readLease(job, ext); ok && t == token {
		retryInUse(func() error { return os.Remove(a.statePath(job, ext)) })
	}
}

// startWatch records a running or queued job and starts its watcher. It
// says whether the result will be pushed.
func (a *App) startWatch(info jobMeta, job string, gpu, throwaway, queued bool) bool {
	return a.startWatchRecord(info, job, nil, gpu, throwaway, queued)
}

func (a *App) startWatchOnHost(info jobMeta, job string, host fleetHost, gpu, throwaway, queued bool) bool {
	locator := locateJobHost(host)
	return a.startWatchRecord(info, job, locator, gpu, throwaway, queued)
}

func (a *App) startWatchRecord(info jobMeta, job string, host *jobLocator, gpu, throwaway, queued bool) bool {
	if !a.canPush() {
		return false
	}
	id, err := parseJobID(job)
	if err == nil && id.hostTag == "" && host != nil {
		err = fmt.Errorf("saved fleet host requires a qualified job ID")
	}
	baseDir := a.t3BaseDir()
	if err == nil && id.hostTag == "" {
		host = &jobLocator{Remote: a.Remote, Project: a.Project, DashboardURL: a.dashboardURL}
	}
	rec := jobRecord{Job: job, Host: host, Source: info.Source, Thread: a.thread(), T3BaseDir: baseDir, Session: a.getenv("CLAUDE_CODE_SESSION_ID"), Reason: info.Reason, Command: info.Command, Worktree: info.Agent.Worktree, GPU: gpu, New: throwaway, Queued: queued, Env: info.envKey}
	if err == nil && (id.hostTag != "" || rec.Host != nil) {
		_, err = rec.watchHost(id)
	}
	if err != nil {
		a.warn("box: warning: no push for " + job + ": " + err.Error())
		return false
	}
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		a.warn("box: warning: no push for " + job + ": " + err.Error())
		return false
	}
	if err := writeJSON(a.statePath(job, ".json"), rec); err != nil {
		a.warn("box: warning: no push for " + job + ": " + err.Error())
		return false
	}
	a.supersede(rec) // before the watcher starts, which could push this job before it's done
	err = a.Spawn(a.StateDir, job)
	if errors.Is(err, errWatcherInJob) && a.holdsRuns() {
		err = nil // the call gives the end; a notice of its backup would be stale by then
	}
	if errors.Is(err, errWatcherInJob) {
		recovery := "Call box_job " + job + " to recover the result after a restart."
		if rec.T3BaseDir != "" {
			recovery = "Box retries when this T3 profile starts Box MCP again. You can also call box_job " + job + "."
		}
		a.warn("box: notice: this watcher stops with Box MCP. " + recovery)
		err = nil
	}
	if err != nil {
		os.Remove(a.statePath(job, ".json"))
		a.warn("box: warning: no push for " + job + ": " + err.Error())
		return false
	}
	return true
}

// safetyNet runs at the start of every box_* call. It restarts watchers that
// are gone (a laptop sleep or reboot kills them) and returns a line about
// jobs of this session that have ended and not reached the agent yet, or "".
// A job stays in the line until its .notified exists. skip is a job the call
// is about to report itself.
func (a *App) safetyNet(skip string) string {
	thread := a.thread()
	if thread == "" || a.StateDir == "" {
		return ""
	}
	ents, err := os.ReadDir(a.StateDir)
	if err != nil {
		return ""
	}
	baseDir := a.t3BaseDir()
	done := notifiedJobs(ents)
	var lines []string
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".claim-") || strings.HasPrefix(name, ".tmp-") {
			if info, err := e.Info(); err == nil && a.Now().Sub(info.ModTime()) > tempKeep {
				os.Remove(filepath.Join(a.StateDir, name)) // left by a crashed writer
			}
			continue
		}
		if strings.HasSuffix(name, ".hookseen") {
			if info, err := e.Info(); err == nil && a.Now().Sub(info.ModTime()) > recordKeep {
				os.Remove(filepath.Join(a.StateDir, name)) // written by a box from before #649
			}
			continue
		}
		job, ok := strings.CutSuffix(name, ".json")
		if !ok {
			continue
		}
		if done[job] {
			// Its record is read only to prune it once it is old.
			if info, err := e.Info(); err != nil || a.Now().Sub(info.ModTime()) <= recordKeep {
				continue
			}
		}
		id, err := parseJobID(job)
		if err != nil {
			continue
		}
		rec, err := a.readWatchRecord(job)
		if err != nil || !rec.inProfile(baseDir) {
			continue
		}
		notified := a.exists(job, ".notified")
		if info, err := e.Info(); err == nil && a.Now().Sub(info.ModTime()) > recordKeep && (rec.T3BaseDir == "" || notified) {
			a.pruneWatchRecord(job)
			continue
		}
		if rec.Thread != thread || job == skip || notified {
			continue
		}
		target, err := a.watchTarget(rec, id)
		if err != nil {
			a.warn("box: warning: cannot restart the watcher: " + err.Error())
			continue
		}
		if end, ok := target.readJobEnd(id, ".ended", rec.Host != nil); ok {
			if a.heldBySupersede(job) || a.attached(job) {
				continue // a newer run's push tells it, or its own box_run call
			}
			if end.Lost {
				lines = append(lines, fmt.Sprintf("%s lost (exit 75)", job))
			} else {
				lines = append(lines, fmt.Sprintf("%s exit %d", job, end.Code))
			}
			if a.leaseHeld(job, ".sending") || a.leaseHeld(job, ".watch") {
				continue
			}
		} else if a.leaseHeld(job, ".watch") {
			continue
		}
		// Running with no watcher, or ended with nobody sending it: start one.
		if a.Spawn != nil {
			if err := a.Spawn(a.StateDir, job); err != nil && !errors.Is(err, errWatcherInJob) {
				a.warn("box: warning: restarting the watcher for " + job + ": " + err.Error())
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "finished since you last looked: " + strings.Join(lines, ", ") + "\n"
}

func (a *App) pruneWatchRecord(job string) {
	lock, err := a.lockLeasesBriefly()
	if err != nil {
		return
	}
	defer lock.Close()
	if a.leaseHeld(job, ".watch") || a.leaseHeld(job, ".sending") {
		return
	}
	// The record goes first, and if a reader keeps it, nothing else does: a
	// record left without its .notified would look owed and be watched again.
	if err := retryInUse(func() error { return os.Remove(a.statePath(job, ".json")) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	for _, ext := range []string{".watch", ".ended", ".sending", ".notified", ".paused", ".superseded", ".pauses", ".pauseseen", ".nudged", ".wake", ".watchlog", ".result", ".log", ".attached", ".plan", ".moving"} {
		os.Remove(a.statePath(job, ext))
	}
}

// keptTail is how much of a job's output its recorded end keeps: as much as
// box_run and box_job return.
const keptTail = 32 << 10

// keepTail is the last keptTail bytes of s, from a whole character.
func keepTail(s string) string {
	if len(s) > keptTail {
		s = s[len(s)-keptTail:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s
}

// recordEnd keeps, in <job>.result, the end of a job whose exit box has
// read. It is its own file because .ended is the watcher's decision that an
// end is owed to the agent, which a cancelled job's exit is not. Writing one
// also prunes results past recordKeep, since the safety net runs only in T3.
// A failure only costs the record, so it is dropped.
func (a *App) recordEnd(job string, end jobEnd) {
	if a.StateDir == "" || os.MkdirAll(a.StateDir, 0o755) != nil {
		return
	}
	writeJSON(a.statePath(job, ".result"), end)
	if end.LogBytes == 0 {
		os.Remove(a.statePath(job, ".log")) // a log kept by an earlier read of it is not this end's
	}
	ents, _ := os.ReadDir(a.StateDir)
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".result")
		if !ok {
			continue
		}
		if info, err := e.Info(); err == nil && a.Now().Sub(info.ModTime()) > recordKeep {
			if rec, err := a.readWatchRecord(job); err == nil && rec.T3BaseDir != "" && !a.exists(job, ".notified") {
				continue
			}
			os.Remove(filepath.Join(a.StateDir, e.Name()))
			os.Remove(a.statePath(job, ".log"))
			os.Remove(a.statePath(job, ".pauses")) // a run with no watch record has nothing else to prune them (#319)
			os.Remove(a.statePath(job, ".pauseseen"))
			os.Remove(a.statePath(job, ".attached"))
		}
	}
}

// recordedEnd is a job's recorded end: the exit box read, else the end the
// watcher recorded if it ran to an exit code.
func (a *App) recordedEnd(job string) (jobEnd, bool) {
	if a.StateDir == "" {
		return jobEnd{}, false
	}
	id, err := parseJobID(job)
	if err != nil {
		return jobEnd{}, false
	}
	for _, ext := range []string{".result", ".ended"} {
		if end, ok := a.readJobEnd(id, ext, false); ok && !end.Lost && !end.Dropped {
			return end, true
		}
	}
	return jobEnd{}, false
}

func (a *App) readJobEnd(id jobID, ext string, scopedWatch bool) (end jobEnd, ok bool) {
	if readJSON(a.statePath(id.ID, ext), &end) != nil {
		return jobEnd{}, false
	}
	if end.Locator != nil || id.hostTag != "" || a.Project != mode.Project || scopedWatch {
		return end, a.jobSourceMatchesHost(id, end.Locator)
	}
	// Only a legacy bare job in agents can use a record without a locator.
	rec, err := a.readWatchRecord(id.ID)
	return end, err != nil || rec.Host == nil
}

func (a *App) jobSourceMatchesHost(id jobID, host *jobLocator) bool {
	if host == nil {
		return id.hostTag != ""
	}
	if id.hostTag != "" {
		tag, err := jobHostTag(fleetHost{Remote: host.Remote, Project: host.Project, Kind: host.Kind, Endpoint: host.Endpoint})
		return err == nil && tag == id.hostTag
	}
	return host.Kind == "" && host.Remote == a.Remote && host.Project == a.Project
}

func (a *App) savedJobSource(id jobID) *dash.SourceRevision {
	if a.StateDir == "" {
		return nil
	}
	if end, ok := a.recordedEnd(id.ID); ok && end.Source.Valid() && a.jobSourceMatchesHost(id, end.Locator) {
		return end.Source
	}
	if rec, err := a.readWatchRecord(id.ID); err == nil && rec.Source.Valid() && a.jobSourceMatchesHost(id, rec.Host) {
		return rec.Source
	}
	return nil
}

// lineTail keeps the end of what it is written, for the last lines of a log.
type lineTail struct {
	mu    sync.Mutex
	buf   []byte
	stale bool // reset was called: the next write replaces buf
}

// reset is called before a follow that prints the log again from its start:
// what was written goes at that follow's first write, so a follow that
// prints nothing (a frozen box, a box gone) keeps the last one's tail for a
// lost push.
func (l *lineTail) reset() {
	l.mu.Lock()
	l.stale = true
	l.mu.Unlock()
}

func (l *lineTail) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stale && len(p) > 0 {
		l.buf, l.stale = l.buf[:0], false
	}
	l.buf = append(l.buf, p...)
	// Trimming only past twice the tail copies each byte a bounded number of times; trimming
	// past keptLog copied 256 KiB on every write, which a log arriving in small chunks pays
	// per chunk (#610).
	if len(l.buf) > 2*keptLog {
		l.buf = append(l.buf[:0], l.buf[len(l.buf)-keptLog:]...)
	}
	return len(p), nil
}

// keptLog is how much of a job's log box keeps on the laptop with its end.
const keptLog = 256 << 10

// bytes is a copy of the last keptLog bytes written.
func (l *lineTail) bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.buf[max(0, len(l.buf)-keptLog):])
}

// lastLines is the last n lines, cut at a whole character.
func (l *lineTail) lastLines(n int) string {
	b := l.bytes()
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	s := strings.TrimRight(strings.ToValidUTF8(string(b), "�"), "\r\n")
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// elapsed is a duration as "45s", "6m12s" or "1h02m03s".
func elapsed(d time.Duration) string {
	d = d.Round(time.Second)
	if d < 0 {
		d = 0
	}
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

const fromBox = "From box, not your user."

// context is the reason and command, masked like boxd's history masks them,
// since T3 keeps what is sent.
func (r jobRecord) context() string {
	return fmt.Sprintf("%s\n%s  in  %s", mask.Mask(r.Reason), mask.Mask(r.Command), r.Worktree)
}

// endedMessage is the push for a job that ran to an exit code. It is short,
// because the agent may read the result with box_job too (#182): a clean
// pass is one line; a test failure is its digest (#57), which names what the
// agent reads next; any other failure is its last endedLines lines. box_job
// always has the details, and the message says so.
func endedMessage(r jobRecord, e jobEnd) string {
	head := fmt.Sprintf("box: job %s ended, exit %d, after %s", r.noticeJob(), e.Code, elapsed(time.Duration(e.Took)*time.Second))
	if why := shortReason(r.Reason); why != "" {
		head += " (" + why + ")" // which run this is, after compaction or among parallel runs
	}
	where := fmt.Sprintf("Details: box_job id %s. Artifacts: box_pull, for a day (over 64 MiB compressed: before this repo's next run).", r.Job)
	if r.Host != nil && r.Host.Kind != "" {
		where = fmt.Sprintf("Details: box_job id %s.", r.Job)
		if r.Host.Mode == cloudModeSandbox {
			where = fmt.Sprintf("Details: box_job id %s. Artifacts: box_pull while the sandbox is kept.", r.Job)
		}
	} else if r.Host != nil && r.Host.Role == roleOverflow {
		// Any box there, a repo box too, is deleted OverflowKeep after its last job.
		where = fmt.Sprintf("Details: box_job id %s. Artifacts: box_pull within %d minutes, when the box is deleted (a launch that needs the room can take it sooner).", r.Job, int(jobrun.OverflowKeep.Minutes()))
		if !r.New {
			where = fmt.Sprintf("Details: box_job id %s. Artifacts: box_pull within %d minutes, when the box is deleted, and before this repo's next run.", r.Job, int(jobrun.OverflowKeep.Minutes()))
		}
	} else if r.New {
		where = fmt.Sprintf("Details: box_job id %s. Artifacts: box_pull, for a day (over 64 MiB compressed: soon, while the box lasts, %d minutes at most).", r.Job, int(endedKeep.Minutes()))
	}
	digest := strings.TrimRight(mask.Mask(e.Digest), "\n")
	failed := testsFailed(digest)
	// A passing digest goes on the first line. It never stands alone: a digest
	// can miss a failure (a report cut short, a second runner with its own
	// reporters, boxd's copy of the end with none), so the log's last lines
	// always follow.
	msg := head + ". " + fromBox + "\n"
	passed := e.Code == 0 && !failed && testsPassed(digest)
	if passed {
		// Only each report's head line: the skipped tests it names (#317) are box_job's.
		var heads []string
		for _, l := range strings.Split(digest, "\n") {
			if !strings.HasPrefix(l, " ") {
				heads = append(heads, l)
			}
		}
		msg = head + ": " + strings.Join(heads, "; ") + ". " + fromBox + "\n"
	}
	if note := pausedNote(e.Paused); note != "" {
		msg += note + "\n" // right after the first line: an exit 0 may not be clean (#319)
	}
	if e.Timing != "" {
		msg += e.Timing + "\n"
	}
	if e.Used != "" {
		msg += e.Used + "\n"
	}
	if !passed && digest != "" {
		if e.Code == 0 && failed {
			msg += exitHidesFailure + "\n"
		}
		msg += digest + "\n"
	}
	// An exit 0 and a failure digest get only the log's last few lines: they
	// carry what came last, like a cancel from the dashboard, a later step's
	// error or a test summary. Any other failure gets more.
	n := endedLines
	if failed || e.Code == 0 {
		n = endedLinesAfterDigest
	}
	// Trailing blank lines (CRLF ones too) would take the place of the last real ones.
	if tail := lastLines(strings.TrimRight(mask.Mask(e.Tail), " \t\r\n"), n); tail != "" {
		msg += tail + "\n"
	}
	if e.Code == exitPaused {
		msg += "(The command itself exited 75: this is its result, not a refusal.)\n"
	}
	return msg + where
}

// shortReason is the agent's reason for a run, masked, on one line and cut to
// reasonChars, to say which run a push is about.
func shortReason(reason string) string {
	s := strings.Join(strings.Fields(mask.Mask(reason)), " ")
	if r := []rune(s); len(r) > reasonChars {
		s = strings.TrimRight(string(r[:reasonChars-1]), " ") + "…"
	}
	return s
}

// testsPassed says whether a digest reports passing tests and no failures.
func testsPassed(digest string) bool {
	if testsFailed(digest) {
		return false
	}
	for _, l := range strings.Split(digest, "\n") {
		if strings.HasPrefix(l, "PASS:") {
			return true
		}
	}
	return false
}

// exitHidesFailure is said of an exit 0 whose digest reports failures: most
// likely a command after the tests set the exit code, as in "go test ./...;
// git checkout x" (#314). A TestMain that exits 0 can do it too.
const exitHidesFailure = "box: exit 0, but the digest reports failures: a later command in the line probably set the exit code"

// testsFailed says whether a digest reports failed tests or packages, or a timeout.
func testsFailed(digest string) bool {
	for _, l := range strings.Split(digest, "\n") {
		if strings.HasPrefix(l, "FAIL:") {
			return true
		}
	}
	return false
}

func pausedMessage(r jobRecord) string {
	// T3 may deliver this long after it was sent, when the job has resumed
	// (#96); the end push follows either way.
	return fmt.Sprintf("box: job %s paused: the PC's owner took the PC back. It resumes if they switch back within %s, else it is lost; its end is pushed either way. Once it resumes, box_cancel this job if you no longer need it. %s\n%s",
		r.noticeJob(), frozenWindow, fromBox, r.context())
}

func lostMessage(r jobRecord, e jobEnd) string {
	msg := fmt.Sprintf("box: job %s lost, exit 75: it stopped before it finished. %s\n%s", r.noticeJob(), fromBox, r.context())
	if e.Tail != "" {
		msg += "\n" + mask.Mask(e.Tail)
	}
	return msg
}

// endMessage is what the agent is told of a job's end.
func endMessage(rec jobRecord, end jobEnd) string {
	// Before masking, which a colour code inside NAME=value would get past.
	end.Tail = ansiCodes.ReplaceAllString(end.Tail, "")
	end.Digest = ansiCodes.ReplaceAllString(end.Digest, "")
	var msg string
	switch {
	case end.Dropped:
		msg = droppedMessage(rec, end)
	case end.Lost:
		msg = lostMessage(rec, end)
	default:
		msg = endedMessage(rec, end)
	}
	// box_job has the whole source line and the cost.
	msg += "\n" + shortSource(end.Source)
	if line := costLine(end.Cost); strings.HasPrefix(line, "warning:") {
		msg += "\n" + line
	}
	return msg
}

// ansiCodes are a terminal's colours and cursor moves, noise to an agent.
var ansiCodes = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// send delivers a message, retrying a few times.
func (a *App) send(ctx context.Context, thread, msg string) error {
	var err error
	for try := 0; try < 4; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(a.watchWait(5 * time.Second)):
			}
		}
		if err = a.Push.Send(ctx, thread, msg); err == nil {
			return nil
		}
	}
	return err
}

// watchWait is d, or WatchPoll when tests set it.
func (a *App) watchWait(d time.Duration) time.Duration {
	if a.WatchPoll > 0 {
		return a.WatchPoll
	}
	return d
}

func (a *App) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(a.watchWait(d)):
		return true
	}
}

// Watch follows a job until it ends and pushes the result into its thread.
// It is `box watch`, started detached by box_run. It holds the job's watch
// lease, so a second watcher exits at once.
func (a *App) Watch(ctx context.Context, job string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := parseJobID(job)
	if err != nil {
		return err
	}
	if a.StateDir == "" || a.Push == nil {
		return errors.New("no state directory or T3 CLI to push with")
	}
	rec, err := a.readWatchRecord(job)
	if err != nil {
		return err
	}
	if rec.T3BaseDir != "" {
		if !filepath.IsAbs(rec.T3BaseDir) {
			return fmt.Errorf("invalid saved T3 base directory for job %s", job)
		}
		if pusher, ok := a.Push.(t3CLI); ok {
			scoped := *a
			pusher.baseDir = rec.T3BaseDir
			scoped.Push = pusher
			a = &scoped
		}
	}
	target, err := a.watchTarget(rec, id)
	if err != nil {
		return err
	}
	if a.exists(job, ".notified") {
		return nil
	}
	token, err := a.acquireLease(ctx, job, ".watch", watchLease)
	if err != nil {
		if errors.Is(err, errLeaseHeld) {
			return nil
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		a.releaseLease(job, ".watch", token)
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	renewed := make(chan struct{})
	defer func() {
		cancel()
		<-renewed // a renewal in flight would write the lease back after we drop it
		a.releaseLease(job, ".watch", token)
	}()
	go func() {
		defer close(renewed)
		for a.sleep(ctx, leaseBeat) {
			if !a.renewLease(job, ".watch", token, watchLease) {
				cancel() // another watcher took the lease over
				return
			}
		}
	}()

	end, ok := target.readJobEnd(id, ".ended", rec.Host != nil)
	if !ok {
		if !target.jobSourceMatchesHost(id, rec.Host) {
			rec.Source = nil
		}
		var ended bool
		if rec.Host != nil && rec.Host.Kind != "" {
			end, ended = target.followCloud(ctx, rec, id)
		} else {
			end, ended = target.follow(ctx, rec, id)
		}
		if !ended {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if next := a.movedTo(job); next != "" {
				return a.Watch(ctx, next)
			}
			return nil // cancelled by the agent: nothing to tell it
		}
		if end.Source == nil {
			end.Source = rec.Source
		}
		end.Host = target.jobHostName
		if rec.Host != nil && rec.Host.Kind != "" {
			end.Locator = &jobLocator{
				Name:     rec.Host.Name,
				Kind:     rec.Host.Kind,
				Endpoint: rec.Host.Endpoint,
				Mode:     rec.Host.Mode,
			}
		} else {
			end.Locator = &jobLocator{Remote: target.Remote, Project: target.Project}
		}
		if err := writeJSON(a.statePath(job, ".ended"), end); err != nil {
			return fmt.Errorf("recording the end of %s: %w", job, err)
		}
	}
	return a.keepDelivering(ctx, rec, end)
}

// keepDelivering delivers end, and when the send fails (usually T3 closed or restarting),
// tries again with a growing wait for DeliverFor, still holding the watch lease, so the
// result reaches its thread when T3 is back even if no box mcp starts to reconcile it
// (#254). A box mcp that starts meanwhile can't take the job over while the lease is
// held, so its first reconcile leaves a .wake file that cuts the wait short.
func (a *App) keepDelivering(ctx context.Context, rec jobRecord, end jobEnd) error {
	wait, until := deliverWait, a.Now().Add(a.DeliverFor)
	for {
		err := a.deliver(ctx, rec, end)
		if err == nil || ctx.Err() != nil || !a.Now().Before(until) {
			if errors.Is(err, errSentElsewhere) {
				return nil // that send has it; reconcile picks it up if it fails
			}
			return err
		}
		if !a.sleepUnlessWoken(ctx, rec.Job, wait) {
			return ctx.Err()
		}
		wait = min(2*wait, deliverWaitMax)
	}
}

// sleepUnlessWoken waits d, looking every deliverWakePoll for the .wake file a starting
// box mcp leaves, and returns early, removing it, when it finds one.
func (a *App) sleepUnlessWoken(ctx context.Context, job string, d time.Duration) bool {
	deadline := time.Now().Add(a.watchWait(d))
	for {
		if a.exists(job, ".wake") {
			_ = os.Remove(a.statePath(job, ".wake"))
			return true
		}
		if !time.Now().Before(deadline) {
			return true
		}
		if !a.sleep(ctx, deliverWakePoll) {
			return false
		}
	}
}

func (a *App) followCloud(ctx context.Context, rec jobRecord, id jobID) (end jobEnd, ended bool) {
	job := rec.Job
	if saved, ok := a.readJobEnd(id, ".result", rec.Host != nil); ok && !saved.Lost && !saved.Dropped {
		switch saved.Completion {
		case completionExited:
			return saved, true
		case completionCancelled:
			a.markNotified(job, "cancel")
			return jobEnd{}, false
		}
	}
	host, err := rec.watchHost(id)
	if err != nil {
		return jobEnd{}, false
	}
	ch, err := a.newCloudHost(host)
	if err != nil {
		return jobEnd{}, false
	}
	start := jobStart(id.Bare)
	took := func(j cloudJob) int64 {
		s := start
		if j.StartedAt != nil && !j.StartedAt.IsZero() {
			s = *j.StartedAt
		}
		e := a.Now()
		if j.EndedAt != nil && !j.EndedAt.IsZero() {
			e = *j.EndedAt
		}
		return max(int64(0), int64(e.Sub(s)/time.Second))
	}
	var lastTail string
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		startedCall := time.Now()
		j, err := ch.job(ctx, id.Bare, cloudFollowWaitSec)
		if ctx.Err() != nil {
			return jobEnd{}, false
		}
		if err != nil {
			if strings.HasPrefix(err.Error(), "no job ") {
				ch.reportJobEnd(ctx, id, cloudJob{State: "lost", Tail: lastTail})
				return jobEnd{
					Code:   exitPaused,
					Lost:   true,
					Took:   max(int64(0), int64(a.Now().Sub(start)/time.Second)),
					Tail:   lastTail,
					Source: rec.Source,
				}, true
			}
			a.sleep(ctx, backoff)
			backoff = min(backoff*2, 2*time.Minute)
			continue
		}
		backoff = 5 * time.Second
		if j.Tail != "" {
			lastTail = j.Tail
		}
		switch j.State {
		case "done", "cancelled":
			ch.reportJobEnd(ctx, id, j)
			ch.reportUsage(ctx)
			if j.State == "cancelled" {
				saved, _ := a.recordedEnd(job)
				if saved.Completion == completionCancelled || a.exists(job, ".notified") {
					a.markNotified(job, "cancel")
					return jobEnd{}, false
				}
			}
			code := 0
			if j.Exit != nil {
				code = *j.Exit
			} else if j.State == "cancelled" {
				code = exitDetached
			}
			tail := ch.readTail(ctx, id.Bare, j)
			if tail == "" {
				tail = lastTail
			}
			return jobEnd{
				Code:       code,
				Took:       took(j),
				Tail:       tail,
				Digest:     cloudDigest(j.Report),
				Completion: completionExited,
				Source:     rec.Source,
				Cost:       ch.makeCost(j),
			}, true
		case "lost":
			ch.reportJobEnd(ctx, id, j)
			tail := ch.readTail(ctx, id.Bare, j)
			if tail == "" {
				tail = lastTail
			}
			return jobEnd{
				Code:   exitPaused,
				Lost:   true,
				Took:   took(j),
				Tail:   tail,
				Source: rec.Source,
				Cost:   ch.makeCost(j),
			}, true
		}
		if time.Since(startedCall) < 50*time.Millisecond {
			a.sleep(ctx, 50*time.Millisecond)
		}
	}
	return jobEnd{}, false
}

// follow follows the job to its end. It retries transport errors, and says
// the job is lost only when that is confirmed. ended is false when ctx ended
// or the agent cancelled the job.
func (a *App) follow(ctx context.Context, rec jobRecord, id jobID) (end jobEnd, ended bool) {
	job := rec.Job
	if saved, ok := a.readJobEnd(id, ".result", rec.Host != nil); ok && !saved.Lost && !saved.Dropped {
		switch saved.Completion {
		case completionExited:
			return saved, true
		case completionCancelled:
			a.markNotified(job, "cancel")
			return jobEnd{}, false
		}
	}
	w := *a
	tail := &lineTail{}
	w.Out, w.Err = tail, io.Discard
	w.Warn = func(string) {}
	w.Notify = nil
	w.Thread = rec.Thread
	w.KeepEnded = endedKeep
	w.NoReattach = true // the loop below retries, and probes before it says lost
	start := jobStart(id.Bare)
	source := rec.Source
	took := func() int64 { return int64(a.Now().Sub(start) / time.Second) }
	lost := func() (jobEnd, bool) {
		return jobEnd{Code: exitPaused, Lost: true, Took: took(), Tail: tail.lastLines(tailLines), Source: source}, true
	}
	if rec.Queued {
		out, ok := w.waitQueuedJob(ctx, rec, id, false, true)
		source = out.source
		switch {
		case !ok:
			return jobEnd{}, false
		case out.end != nil:
			// It ran and ended between two looks. boxd's record has the code;
			// the box, or boxd once it has stopped, has the digest, timing and tail.
			e := *out.end
			if !e.Dropped {
				tail.reset()
				if res, err := w.job(ctx, id, 0, source); err == nil && res.State == stateDone {
					e.Timing = res.Timing
					if res.Used != "" {
						e.Used = res.Used
					}
					if e.Digest == "" {
						e.Digest = res.Digest
					}
					if t := tail.lastLines(tailLines); t != "" {
						e.Tail = t
					}
				}
			}
			return e, true
		case !out.started.IsZero():
			start = out.started // took counts the run, not the wait
		}
	}
	var pauseDeadline time.Time
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		// Each follow prints the whole log from its start, so a follow after
		// a pause or a broken connection mustn't add to the last one's.
		tail.reset()
		res, err := w.job(ctx, id, 0, source)
		if res.Source != nil {
			source = res.Source
		}
		if ctx.Err() != nil {
			return jobEnd{}, false
		}
		switch {
		case err == nil && res.State == stateDone:
			saved, _ := w.recordedEnd(job)
			if saved.Completion == completionCancelled || (saved.Completion != completionExited && w.wasCancelled(ctx, id.Bare)) {
				a.markNotified(job, "cancel")
				return jobEnd{}, false
			}
			// The job's own end, from its .exit: a watcher that read it late
			// (a turn later, or after a broken follow) would count the delay (#315).
			t := took()
			if !res.ended.IsZero() {
				t = max(0, int64(res.ended.Sub(start)/time.Second))
			}
			return jobEnd{Code: res.Code, Took: t, Tail: tail.lastLines(tailLines), Digest: res.Digest, Timing: res.Timing, Used: res.Used, Source: source, Paused: strings.Fields(res.paused)}, true
		case err == nil && res.State == statePaused && rec.GPU:
			// A GPU box is stopped in My PC, not frozen, so its job doesn't
			// come back. But paused is also what a PC out of reach looks
			// like, and that job may be running: look before saying lost
			// (#387). A box that is gone, or stopped with no exit file, is
			// lost. A job that ended before its box was stopped left its
			// exit file on the box's disk, and that is its end: the code
			// alone, since a stopped box can't be followed for its log. A
			// box that runs is followed again, like a broken follow below,
			// and gives the whole result.
			found := w.probe(ctx, id)
			if found == probeLost {
				return lost()
			}
			if found == probeUnknown {
				if code, ok := w.onDisk(ctx, id, ".exit"); ok {
					if _, cancelled := w.onDisk(ctx, id, ".cancelled"); cancelled {
						a.markNotified(job, "cancel") // the agent's own cancel stays quiet
						return jobEnd{}, false
					}
					n, err := strconv.Atoi(strings.TrimSpace(code))
					if err == nil {
						return jobEnd{Code: n, Took: took(), Source: source}, true
					}
				}
			}
			if found == probeRunning || found == probeDone {
				backoff = 5 * time.Second
			}
			a.sleep(ctx, backoff)
			backoff = min(backoff*2, 2*time.Minute)
			continue
		case err == nil && res.State == statePaused:
			a.tellOnce(ctx, rec, ".paused", pausedMessage(rec))
			if pauseDeadline.IsZero() {
				pauseDeadline = a.Now().Add(mode.FrozenSwappedStop + 10*time.Minute)
			}
			if a.Now().After(pauseDeadline) && w.probe(ctx, id) == probeLost {
				return lost()
			}
			a.sleep(ctx, 30*time.Second)
			continue
		}
		// An error: the follow broke. Look before calling it lost.
		switch w.probe(ctx, id) {
		case probeLost:
			return lost()
		case probeRunning, probeDone:
			backoff = 5 * time.Second
		}
		a.sleep(ctx, backoff)
		backoff = min(backoff*2, 2*time.Minute)
	}
	return jobEnd{}, false
}

// onDisk reads one of a job's files (ext is ".exit" or ".cancelled") from its
// box's disk, which works on a stopped box too. ok is false when the file
// isn't there or can't be read.
func (a *App) onDisk(ctx context.Context, id jobID, ext string) (content string, ok bool) {
	look, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := a.incusOK(look, "file", "pull", a.target(id.Box)+workRoot+"/.box/"+id.Bare+ext, "-")
	return out, err == nil
}

// What probe found out about a job whose follow broke.
type probeResult int

const (
	probeUnknown probeResult = iota // can't tell: the PC or network is out of reach
	probeRunning
	probeDone
	probeLost // confirmed: the box is gone or stopped, or the job's process is dead with no exit code
)

func (a *App) probe(ctx context.Context, id jobID) probeResult {
	look, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	insts, err := a.list(look)
	if err != nil {
		return probeUnknown
	}
	in := find(insts, id.Box)
	switch {
	case in == nil:
		return probeLost
	case in.Status == "Stopped":
		// boxd stops boxes idle for a few minutes, so a stopped box's job
		// may have ended: its exit file says so, and boxd's history gives
		// the end once it answers.
		if _, err := a.incusOK(look, "file", "pull", a.target(id.Box)+workRoot+"/.box/"+id.Bare+".exit", "-"); err == nil {
			return probeUnknown
		}
		return probeLost
	case in.Status != "Running":
		return probeUnknown // frozen: the pause path owns it
	}
	pg, err := a.LogPage(look, id.Bare, 0, 1)
	switch {
	case err != nil && strings.HasPrefix(err.Error(), "no job "):
		return probeLost
	case err != nil:
		return probeUnknown
	case pg.State == jobDone:
		return probeDone
	case pg.State == jobDied:
		return probeLost
	}
	return probeRunning
}

// deliver sends the end unless it already reached the agent. The .notified
// marker is made only after t3 accepted the push; a send under way holds the
// .sending lease so a restarted watcher doesn't send alongside it.
func (a *App) deliver(ctx context.Context, rec jobRecord, end jobEnd) error {
	if a.exists(rec.Job, ".notified") || a.heldBySupersede(rec.Job) {
		return nil
	}
	// Wait before taking the sending lease, so another watcher of this thread
	// that finishes its wait first can take this end into its turn (#517).
	// The .watch lease, still held, keeps reconcile from starting a second
	// watcher meanwhile.
	if !a.sleep(ctx, coalesceWait) || !a.waitUntilIdle(ctx, rec) {
		return ctx.Err() // nil when the agent got it meanwhile
	}
	token, err := a.acquireLease(ctx, rec.Job, ".sending", sendLease)
	if err != nil {
		if errors.Is(err, errLeaseHeld) && !a.exists(rec.Job, ".notified") {
			return errSentElsewhere // another watcher's turn is carrying it
		}
		if errors.Is(err, errLeaseHeld) {
			return nil
		}
		return err
	}
	defer a.releaseLease(rec.Job, ".sending", token)
	if a.exists(rec.Job, ".notified") || a.heldBySupersede(rec.Job) {
		return nil // box_job, the hook, another watcher's turn, or a rerun has it
	}
	msg, folded := a.pushMessage(rec, end)
	others := a.takeOwedEnds(ctx, rec)
	defer func() {
		for _, o := range others {
			a.releaseLease(o.job, ".sending", o.token)
		}
	}()
	for _, o := range others {
		msg += "\n\n" + o.msg
	}
	if err := a.send(ctx, rec.Thread, msg); err != nil {
		return err // .ended stays, so box_* results keep offering it
	}
	a.markNotified(rec.Job, "watcher")
	a.markFolded(rec.Job, folded)
	for _, o := range others {
		a.markNotified(o.job, "watcher")
		a.markFolded(o.job, o.folded)
	}
	return nil
}

// busyPoll is how long a watcher waits before it asks again whether a busy
// thread is idle. Asking starts T3's CLI, about a second of CPU.
const busyPoll = 15 * time.Second

// waitUntilIdle holds an end while its thread is in a turn. T3 would queue
// it, and hand it over once the turn ends even if the agent had read it by
// then: one long turn ended to 16 such turns, most for results already read.
// Held, the end is the hook's to tell mid-turn, a box_job read settles it,
// and what is still owed when the turn ends goes in one message
// (takeOwedEnds). It is false when nothing is left to send: the agent has the
// end, or ctx ended.
func (a *App) waitUntilIdle(ctx context.Context, rec jobRecord) bool {
	for {
		if ctx.Err() != nil || a.exists(rec.Job, ".notified") || a.heldBySupersede(rec.Job) {
			return false
		}
		// A box_run call still open has the end to give (hold.go).
		if !a.attached(rec.Job) && !a.threadBusy(ctx, rec.Thread) {
			return true
		}
		a.sleep(ctx, busyPoll)
	}
}

// threadBusy says whether T3 has the thread in a turn. When T3 can't say (it
// is closed, or too old to answer) the send goes ahead: a duplicate is fine,
// a lost end isn't.
func (a *App) threadBusy(ctx context.Context, thread string) bool {
	busy, err := a.Push.Busy(ctx, thread)
	return err == nil && busy
}

// tellOnce sends word of a job that hasn't ended (paused, still queued), once,
// with ext as its mark. Into a busy thread it sends nothing: the message would
// wait in T3's queue and could arrive when it is no longer true. The caller's
// next look at the job tries again.
func (a *App) tellOnce(ctx context.Context, rec jobRecord, ext, msg string) {
	if a.exists(rec.Job, ext) || a.threadBusy(ctx, rec.Thread) {
		return
	}
	if won, _ := a.claimBy(rec.Job, ext, "watcher"); won {
		a.send(ctx, rec.Thread, msg)
	}
}

// errSentElsewhere is deliver finding its end's sending lease held, most
// likely by another watcher's turn (#517): keepDelivering looks again later,
// so the end isn't left without a watcher if that send fails.
var errSentElsewhere = errors.New("another send holds this result")

// coalesceWait is how long a watcher waits before it sends, for other results
// of its thread to go in the same turn.
const coalesceWait = 5 * time.Second

// owedEnd is another job's end that a send carries along.
type owedEnd struct {
	job, token, msg string
	folded          []string
}

// takeOwedEnds takes the sending lease of each other ended job of rec's
// thread and profile that is still owed and that nobody is sending, so one
// turn tells them all (#517). A job whose lease it takes, and whose watcher
// then finds the lease held, leaves the end to this send; if the send fails,
// the end is still owed, and this watcher's next try, reconcile or the
// safety net send it.
func (a *App) takeOwedEnds(ctx context.Context, rec jobRecord) []owedEnd {
	ents, err := os.ReadDir(a.StateDir)
	if err != nil {
		return nil
	}
	var out []owedEnd
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".ended")
		if !ok || job == rec.Job || a.exists(job, ".notified") || a.leaseHeld(job, ".sending") || a.attached(job) {
			continue
		}
		id, err := parseJobID(job)
		if err != nil {
			continue
		}
		other, err := a.readWatchRecord(job)
		if err != nil || other.Thread != rec.Thread || other.T3BaseDir != rec.T3BaseDir || a.heldBySupersede(job) {
			continue
		}
		target, err := a.watchTarget(other, id)
		if err != nil {
			continue
		}
		end, ok := target.readJobEnd(id, ".ended", other.Host != nil)
		if !ok {
			continue
		}
		token, err := a.acquireLease(ctx, job, ".sending", sendLease)
		if err != nil {
			continue
		}
		if a.exists(job, ".notified") {
			a.releaseLease(job, ".sending", token)
			continue
		}
		msg, folded := a.pushMessage(other, end)
		out = append(out, owedEnd{job, token, msg, folded})
	}
	return out
}

// pausedGap is how long after box last saw a job paused that seeing it paused
// again counts as another pause: box_job and the watcher see one pause many
// times, the watcher every 30 seconds while it lasts.
const pausedGap = 20 * time.Minute

// notePaused records, on this laptop, that box saw job paused now (#319),
// so its final result can say so even when it is read after the job ended.
// <job>.pauses has when each pause was first seen; <job>.pauseseen when the
// latest was last seen, so one long pause stays one.
func (a *App) notePaused(job string) {
	if a.StateDir == "" || os.MkdirAll(a.StateDir, 0o755) != nil {
		return
	}
	now := a.Now().UTC()
	b, _ := os.ReadFile(a.statePath(job, ".pauseseen"))
	writeFile(a.statePath(job, ".pauseseen"), []byte(now.Format(time.RFC3339)))
	if last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err == nil && now.Sub(last) < pausedGap {
		return
	}
	f, err := os.OpenFile(a.statePath(job, ".pauses"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, now.Format(time.RFC3339))
}

// pausesOf is when box saw job paused, oldest first.
func (a *App) pausesOf(job string) []string {
	if a.StateDir == "" {
		return nil
	}
	b, err := os.ReadFile(a.statePath(job, ".pauses"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// pausedNote is the line a finished job's result gets when it was paused
// during its run (#319): a command that needed the network then may have
// failed, and a script that carried on can still exit 0.
func pausedNote(paused []string) string {
	if len(paused) == 0 {
		return ""
	}
	at := make([]string, len(paused))
	for i, p := range paused {
		at[i] = p
		if t, err := time.Parse(time.RFC3339, p); err == nil {
			at[i] = t.UTC().Format("Jan 2 15:04 UTC")
		}
	}
	return "box: this job was paused during its run (seen " + strings.Join(at, ", ") + ": the PC's owner took it back, or the PC was out of reach) and resumed. A command that needed the network then may have failed, even with exit 0: check its downloads and setup."
}

// withPauses fills in when box saw a job paused, for an end read without
// following it (a saved result, boxd's record of a queued job), so every push
// of a finished job says so (#319).
func (a *App) withPauses(job string, end jobEnd) jobEnd {
	if len(end.Paused) == 0 && !end.Lost && !end.Dropped {
		end.Paused = a.pausesOf(job)
	}
	return end
}
