package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// box later (#873): an agent told to start once the PC has room leaves its task here and ends its
// turn, and box sends the task to its T3 thread when its turn comes. The line is on this computer,
// one file per thread in StateDir/later, since the T3 that is messaged is here too.
//
// One agent wakes at a time: each wake starts every other agent's quiet time again, so the woken
// one's first jobs count before the next goes. docs/box.md ("Starting when the PC has room") says
// what the agent sees.

const (
	laterUnder = 50 // percent of the PC's CPUs
	laterFor   = 10 * time.Minute
	laterMax   = 12 * time.Hour
	laterPoll  = 30 * time.Second
	// laterDrop is how long an agent whose turn it is stays in line while its thread can't take a
	// message. T3 may only be closed for a long weekend, or the thread may be gone for good.
	laterDrop = 7 * 24 * time.Hour
)

// laterEntry is one waiting agent.
type laterEntry struct {
	Thread    string        `json:"thread"`
	T3BaseDir string        `json:"t3BaseDir,omitempty"`
	Dir       string        `json:"dir,omitempty"` // working folder basename, for box later's list
	Task      string        `json:"task"`
	Under     int           `json:"under"` // percent
	For       time.Duration `json:"for"`
	At        time.Time     `json:"at"`
	By        time.Time     `json:"by"` // it starts anyway from here on
}

// id names the entry's file. A thread has one entry, and its own ID can hold characters a file
// name can't.
func (e laterEntry) id() string {
	sum := sha256.Sum256([]byte(e.Thread))
	return hex.EncodeToString(sum[:4])
}

func (a *App) laterPath(name string) string { return filepath.Join(a.StateDir, "later", name) }

// laterEntries is the line, the longest waiting first.
func (a *App) laterEntries() []laterEntry {
	paths, _ := filepath.Glob(a.laterPath("*.json"))
	var out []laterEntry
	for _, p := range paths {
		var e laterEntry
		if readJSON(p, &e) == nil && e.Thread != "" {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(x, y laterEntry) int { return x.At.Compare(y.At) })
	return out
}

// pcLoad is how much of the PC's CPUs the boxes with a running job hold. A box with none doesn't
// count: a new run may take its place.
type pcLoad struct {
	pct      int
	held     int
	cap      int
	modeName string // "Full", "Shared", etc.
	mypc     bool   // the owner has the PC, so nothing starts whatever the load
}

func (l pcLoad) detail() string {
	if l.cap <= 0 {
		return ""
	}
	if l.modeName != "" {
		return fmt.Sprintf("%d/%d CPUs, %s", l.held, l.cap, l.modeName)
	}
	return fmt.Sprintf("%d/%d CPUs", l.held, l.cap)
}

func (l pcLoad) summary() string {
	if l.mypc {
		return "My PC mode (paused)"
	}
	if d := l.detail(); d != "" {
		return fmt.Sprintf("%d%% (%s)", l.pct, d)
	}
	return fmt.Sprintf("%d%%", l.pct)
}

// inline formats l without parentheses, for messages that wrap it in their own.
func (l pcLoad) inline() string {
	if l.mypc {
		return "My PC mode"
	}
	if d := l.detail(); d != "" {
		return fmt.Sprintf("%d%%, %s", l.pct, d)
	}
	return fmt.Sprintf("%d%%", l.pct)
}

func (a *App) pcLoad(ctx context.Context) (pcLoad, error) {
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	code, body, err := a.boxdDo(ctx, http.MethodGet, "/api/state", "", nil)
	if err != nil {
		return pcLoad{}, err
	}
	if code != http.StatusOK {
		return pcLoad{}, errors.New(boxdError(code, body))
	}
	var s dash.State
	if err := json.Unmarshal(body, &s); err != nil {
		return pcLoad{}, err
	}
	if len(s.Machines) == 0 || s.Machines[0].Caps.CPU <= 0 {
		return pcLoad{}, errors.New("the PC doesn't report its CPUs")
	}
	busy := map[string]bool{}
	for _, j := range s.Jobs {
		if j.State == stateRunning {
			busy[j.Machine+"/"+j.Box] = true // a cloud host may have a box of the same name
		}
	}
	held := 0
	for _, b := range s.Boxes {
		if busy[b.Machine+"/"+b.Name] {
			held += b.CPUs
		}
	}
	m := s.Machines[0]
	var modeName string
	if parsed, ok := mode.Parse(m.Mode); ok {
		modeName = parsed.Label()
	}
	return pcLoad{
		pct:      held * 100 / m.Caps.CPU,
		held:     held,
		cap:      m.Caps.CPU,
		modeName: modeName,
		mypc:     m.Mode == string(mode.MyPC),
	}, nil
}

// laterLine is what the process that keeps the line remembers between looks.
type laterLine struct {
	quiet    map[string]time.Time // since when the PC has been quiet enough, by entry
	failing  map[string]time.Time // since when its thread hasn't taken its message, by entry
	lastWake time.Time
}

// due is the entries whose turn it is, in line order. ok is false when the PC's load isn't known.
func (l *laterLine) due(entries []laterEntry, load pcLoad, ok bool, now time.Time) []laterEntry {
	quiet := map[string]time.Time{}
	var out []laterEntry
	for _, e := range entries {
		id := e.id()
		if ok && !load.mypc && load.pct < e.Under {
			since, had := l.quiet[id]
			if !had {
				since = now
			}
			quiet[id] = since
			if now.Sub(since) >= e.For {
				out = append(out, e)
				continue
			}
		}
		// Agents that reach their longest wait together still go one at a time.
		if !now.Before(e.By) && now.Sub(l.lastWake) >= e.For {
			out = append(out, e)
		}
	}
	l.quiet = quiet
	return out
}

func (l *laterLine) woke(now time.Time) { l.quiet, l.lastWake = nil, now }

// failed notes whether an entry's thread could be reached, and returns how long it hasn't been.
func (l *laterLine) failed(id string, err error, now time.Time) time.Duration {
	if err == nil {
		delete(l.failing, id)
		return 0
	}
	if l.failing == nil {
		l.failing = map[string]time.Time{}
	}
	if _, had := l.failing[id]; !had {
		l.failing[id] = now
	}
	return now.Sub(l.failing[id])
}

// laterMessage is the turn that starts a waiting agent.
func laterMessage(e laterEntry, load pcLoad, loadErr error, now time.Time) string {
	var why string
	switch {
	case loadErr != nil:
		why = fmt.Sprintf("box: you waited %s and reached your --max limit, though the PC can't be reached. Start anyway:", roughly(now.Sub(e.At)))
	case load.mypc:
		why = fmt.Sprintf("box: you waited %s and reached your --max limit, though the PC is in My PC mode (paused). Start anyway:", roughly(now.Sub(e.At)))
	case load.pct >= e.Under:
		why = fmt.Sprintf("box: you waited %s and reached your --max limit, though the PC is still busy (%s). Start anyway:", roughly(now.Sub(e.At)), load.inline())
	default:
		why = fmt.Sprintf("box: the PC has room now (%s), so it's your turn. Start this:", load.inline())
	}
	return why + "\n\n" + e.Task
}

// laterTick looks at the PC once and wakes at most one agent.
func (a *App) laterTick(ctx context.Context, l *laterLine) {
	entries := a.laterEntries()
	load, loadErr := a.pcLoad(ctx)
	now := a.Now()
	for _, e := range l.due(entries, load, loadErr == nil, now) {
		push := a.Push
		if cli, ok := push.(t3CLI); ok {
			cli.baseDir = e.T3BaseDir
			push = cli
		}
		// A thread in a turn, or one that can't take a message (T3 is closed, the thread archived or
		// deleted), keeps its place, and the next agent may go.
		busy, err := push.Busy(ctx, e.Thread)
		if err == nil && !busy {
			err = push.Send(ctx, e.Thread, laterMessage(e, load, loadErr, now))
			if err == nil {
				a.leaveLater(e.id())
				l.woke(now)
				return
			}
		}
		if l.failed(e.id(), err, now) > laterDrop {
			a.leaveLater(e.id())
		}
	}
}

// leaveLater takes an entry out of line. Another box may be reading its file just then.
func (a *App) leaveLater(id string) error {
	return retryInUse(func() error { return os.Remove(a.laterPath(id + ".json")) })
}

// keepLater keeps the line, in whichever process has its lock. box later starts one that ends with
// the line (forever false). Each box mcp tries too, for when that one was killed, as by a reboot.
func (a *App) keepLater(ctx context.Context, forever bool) {
	if a.StateDir == "" || a.Push == nil {
		return
	}
	if !forever {
		// Another one either saw the entry this one was started for, or is ending and lets go.
		wait, cancel := context.WithTimeout(ctx, 2*time.Second)
		f, err := openLocked(wait, a.laterPath(".waiter-lock"))
		cancel()
		if err != nil {
			return
		}
		defer f.Close()
	}
	var line laterLine
	var lock *os.File
	defer func() { lock.Close() }() // a nil file's Close only returns an error
	for {
		if len(a.laterEntries()) == 0 {
			if !forever {
				return
			}
			lock.Close()
			lock = nil
		} else {
			if lock == nil {
				line = laterLine{}
				once, cancel := context.WithCancel(ctx)
				cancel()
				lock, _ = openLocked(once, a.laterPath(".lock"))
			}
			if lock != nil {
				a.laterTick(ctx, &line)
			}
		}
		if !a.sleep(ctx, laterPoll) {
			return
		}
	}
}

// spawnLater starts the detached process that keeps the line.
func spawnLater(stateDir string) error {
	args := []string{"later-watch", "--state", stateDir}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if outside := startOutsideJob(stateDir, exe, args...); outside != nil {
		err = spawnDetached(stateDir, "later.watchlog", args...)
		if errors.Is(err, errWatcherInJob) {
			return outside
		}
	}
	return err
}

// laterDir returns the repo name for the current directory (resolving git worktrees through their
// origin URL via openRepo), falling back to the folder basename outside a git repo.
func (a *App) laterDir(ctx context.Context) string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if a.R != nil {
		if r, err := openRepo(ctx, a.R, wd); err == nil && r.Name != "" {
			return r.Name
		}
	}
	if base := filepath.Base(wd); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return ""
}

// parseUnder parses --under (1 to 100, with an optional trailing %).
func parseUnder(s string) (int, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "%")
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 100 {
		return 0, errors.New("--under must be a percentage from 1 to 100 (e.g. 50 or 50%)")
	}
	return n, nil
}

// later puts this agent's thread in line, and returns what to tell the agent.
func (a *App) later(ctx context.Context, task string, under int, quiet, longest time.Duration) (string, error) {
	task = strings.TrimSpace(task)
	switch {
	case task == "":
		return "", errors.New("say what to start: box later \"<the task>\"")
	case under < 1 || under > 100:
		return "", errors.New("--under must be a percentage from 1 to 100 (e.g. 50 or 50%)")
	case quiet < 0:
		return "", errors.New("--for can't be negative (e.g. 10m)")
	case longest <= 0:
		return "", errors.New("--max must be greater than 0 (e.g. 12h)")
	case a.thread() == "":
		return "", errors.New("box later only works from a T3 Code thread (it wakes the agent by messaging the thread)")
	case a.Push == nil:
		return "", errors.New("can't find the T3 Code CLI (t3) to message this thread")
	case a.StateDir == "":
		return "", errors.New("box later has no state directory to store waiting agents")
	}
	load, err := a.pcLoad(ctx)
	if err != nil {
		return "", fmt.Errorf("can't see how busy the PC is: %w", err)
	}
	now := a.Now()
	e := laterEntry{Thread: a.thread(), T3BaseDir: a.t3BaseDir(), Dir: a.laterDir(ctx), Task: task, Under: under, For: quiet, At: now, By: now.Add(longest)}
	// Changing the task or options keeps the place in line.
	var old laterEntry
	updated := false
	if readJSON(a.laterPath(e.id()+".json"), &old) == nil {
		e.At = old.At
		updated = true
	}
	if err := os.MkdirAll(a.laterPath(""), 0o755); err != nil {
		return "", err
	}
	if err := writeJSON(a.laterPath(e.id()+".json"), e); err != nil {
		return "", err
	}
	if a.SpawnLater != nil {
		if err := a.SpawnLater(a.StateDir); err != nil {
			a.warn("box: warning: box may not wake you after this session closes, unless another session with box MCP is open (" + err.Error() + ").")
		}
	}
	at := 1 + slices.IndexFunc(a.laterEntries(), func(o laterEntry) bool { return o.Thread == e.Thread })
	lead := fmt.Sprintf("You're %s in line to start.", ordinal(at))
	if updated {
		lead = fmt.Sprintf("Updated your entry (still %s in line).", ordinal(at))
	}
	var state, when string
	if load.mypc {
		state = "The PC is in My PC mode now (paused)."
		when = fmt.Sprintf("once it leaves My PC and stays under %d%% for %s", under, shortDuration(quiet))
	} else {
		state = fmt.Sprintf("The PC is at %s now.", load.summary())
		when = fmt.Sprintf("once it stays under %d%% for %s", under, shortDuration(quiet))
	}
	return fmt.Sprintf("%s %s A message starts you %s, or in %s at the latest; agents start one at a time.\n"+
		"End your turn now: don't poll, and set no timer. If the user tells you to start sooner, run `box later --cancel` first.",
		lead, state, when, shortDuration(longest)), nil
}

// cancelLater takes an agent out of line: this thread's, or the one with id.
func (a *App) cancelLater(id string) (string, error) {
	byID := id != ""
	if !byID {
		if a.thread() == "" {
			return "", errors.New("which one? Run 'box later' to list waiting agents, then 'box later --cancel <id>'.")
		}
		id = laterEntry{Thread: a.thread()}.id()
	}
	for _, e := range a.laterEntries() {
		if e.id() == id {
			if err := a.leaveLater(id); err != nil {
				return "", err
			}
			if byID {
				return fmt.Sprintf("removed %s from the line", id), nil
			}
			return "no longer waiting to start", nil
		}
	}
	return "", errors.New(id + " isn't in line; it may have started already")
}

func (a *App) listLater(ctx context.Context) {
	entries := a.laterEntries()
	if len(entries) == 0 {
		fmt.Fprintln(a.Out, "no agent is waiting to start")
		return
	}
	var pc string
	if load, err := a.pcLoad(ctx); err != nil {
		pc = "unreachable (" + err.Error() + ")"
	} else {
		pc = load.summary()
	}
	fmt.Fprintf(a.Out, "PC: %s · %d waiting (default: <%d%% for %s, one at a time)\n",
		pc, len(entries), laterUnder, shortDuration(laterFor))
	now := a.Now()
	here := a.thread()
	for i, e := range entries {
		var meta []string
		if e.Dir != "" {
			meta = append(meta, e.Dir)
		}
		meta = append(meta, "waited "+roughly(now.Sub(e.At)))
		if e.Under != laterUnder || e.For != laterFor {
			meta = append(meta, fmt.Sprintf("<%d%% for %s", e.Under, shortDuration(e.For)))
		}
		meta = append(meta, "starts by "+e.By.Local().Format("Jan 2 15:04"))
		line := fmt.Sprintf("%d. %s  %s", i+1, e.id(), strings.Join(meta, " · "))
		if here != "" && e.Thread == here {
			line += "  (this thread)"
		}
		fmt.Fprintln(a.Out, line)
		task, _, _ := strings.Cut(e.Task, "\n")
		fmt.Fprintf(a.Out, "   %s\n", shortReason(task))
	}
}

// roughly is d to the minute.
func roughly(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	return shortDuration(d.Truncate(time.Minute))
}
