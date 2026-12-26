package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/wake"
)

// fleetProbeTimeout bounds everything asked of one host. At 5 s a healthy PC whose calls took
// 2.5 s each read as "capacity unknown" and runs were refused (#535); the cost of more is a
// longer wait for a host that is off.
const fleetProbeTimeout = 10 * time.Second

// guestReadTimeout bounds a probe's idle checks and job list inside boxes, which a host's
// capacity doesn't depend on. The check on who holds the GPU has the probe's whole limit.
const guestReadTimeout = 5 * time.Second

type fleetHostStatus struct {
	Name          string       `json:"name"`
	Remote        string       `json:"remote,omitempty"`
	Project       string       `json:"project,omitempty"`
	Kind          string       `json:"kind,omitempty"`
	CloudMode     string       `json:"cloudMode,omitempty"`
	Priority      int          `json:"priority,omitempty"`
	Role          string       `json:"role,omitempty"` // "overflow", or "" for always-on (#439)
	Reachable     bool         `json:"reachable"`
	Available     bool         `json:"available"`
	Error         string       `json:"error,omitempty"`
	Mode          string       `json:"mode"`
	Room          string       `json:"room"`
	Sizes         []SizeRoom   `json:"sizes"`
	GPU           string       `json:"gpu"`
	Queued        *int         `json:"queued,omitempty"`
	Running       int          `json:"running,omitempty"`
	MaxConcurrent int          `json:"maxConcurrent,omitempty"`
	Paused        bool         `json:"paused,omitempty"`
	Budget        *cloudBudget `json:"budget,omitempty"`
	// Unavailable is why box won't start a job on a reachable cloud host, when the runner
	// itself isn't the reason: the controller's pause on cloud launches, or its being unreadable.
	Unavailable string `json:"unavailable,omitempty"`
	// Off says who turned the host off, and when: box starts no run there (#567).
	Off string `json:"off,omitempty"`
	// Asleep is an overflow host whose waker answers and whose runtime isn't up (#439). Runtime
	// is the waker's state (off, starting, stopping or failed), and Machine its reading of the
	// whole machine.
	Asleep         bool          `json:"asleep,omitempty"`
	Runtime        string        `json:"runtime,omitempty"`
	RuntimeSince   *time.Time    `json:"runtimeSince,omitempty"`
	RuntimeReason  string        `json:"runtimeReason,omitempty"`
	Machine        *wake.Machine `json:"machine,omitempty"`
	LastSeen       *time.Time    `json:"lastSeen,omitempty"`
	LastState      *dash.State   `json:"lastState,omitempty"`
	LastStateStale bool          `json:"lastStateStale,omitempty"`
	Notes          string        `json:"notes,omitempty"` // the host's notes in one line (#478)
	now            time.Time
	maxTimeout     time.Duration // a cloud runner's longest run, for the Connections page
}

// fleetStatus reports fleet capacity while retaining the default host's
// advice and exit status.
func (a *App) fleetStatus(ctx context.Context, dir string, listOnly bool) (StatusReport, error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return StatusReport{}, err
	}
	if len(hosts) == 0 && !listOnly {
		var notes []controller.HostNotes
		done := make(chan struct{})
		go func() { notes, _, _ = a.allHostNotes(ctx, notesLineAge); close(done) }()
		readOrder := a.startFleetOrder(ctx)
		s := a.Status(ctx, dir)
		a.enrichControllerStatus(ctx, nil, nil, &s, -1, false)
		<-done
		if order, ok := readOrder(); ok {
			s.turnedOff(a.Remote, order.hostOff(a.defaultFleetHost(nil)))
		}
		if n, ok := findNotes(notes, notesID(a.Remote, "")); ok {
			s.Notes = notesLine(n, a.Remote)
		}
		return s, nil
	}
	visible := max(len(hosts), 1)
	selected := -1
	for i, host := range hosts {
		if host.Kind == "" && host.Remote == a.Remote && host.Project == a.Project {
			selected = i
			break
		}
	}
	// The manager's tier list, read while the hosts are probed, as box reads it when it routes a
	// run; without hosts.json nothing is routed, so nothing is read.
	var readOrder func() (fleetOrder, bool)
	if len(hosts) > 0 {
		readOrder = a.startFleetOrder(ctx)
	}
	if selected < 0 && (!listOnly || len(hosts) == 0) {
		selected = len(hosts)
		hosts = append(hosts, fleetHost{Name: a.Remote, Remote: a.Remote, Project: a.Project})
	}
	s := a.probeFleetWithMode(ctx, dir, hosts, selected, visible, listOnly)
	if readOrder == nil {
		return s, nil
	}
	if order, ok := readOrder(); ok {
		for i := range min(len(s.Hosts), len(hosts)) {
			if p, ok := order.priority(hosts[i]); ok {
				s.Hosts[i].Priority = p
			}
			if why := order.hostOff(hosts[i]); why != "" {
				s.Hosts[i].Off, s.Hosts[i].Available = why, false
			}
		}
		if selected >= 0 { // it has no row when hosts.json doesn't list it
			s.turnedOff(hosts[selected].Name, order.hostOff(hosts[selected]))
		}
		s.Order = order.source(hosts[:min(len(hosts), visible)])
	}
	return s, nil
}

// turnedOff makes the default host's own report say that the owner turned it off; why is "" for a
// host that is on.
func (s *StatusReport) turnedOff(name, why string) {
	if why != "" {
		s.Available, s.Advice = false, fmt.Sprintf("unavailable: %s is %s: box starts no run there", name, why)
	}
}

func (a *App) probeFleet(ctx context.Context, dir string, hosts []fleetHost, selected, visible int) StatusReport {
	return a.probeFleetWithMode(ctx, dir, hosts, selected, visible, false)
}

func (a *App) probeFleetWithMode(ctx context.Context, dir string, hosts []fleetHost, selected, visible int, listOnly bool) StatusReport {
	var wg sync.WaitGroup
	var current StatusReport
	var warnings []string
	rows := make([]fleetHostStatus, visible)
	// The controller's pause on cloud launches covers every cloud host, as when box picks one.
	var cloudPaused string
	var boxdPaused atomic.Bool // a boxd's page has cloud launches paused
	if slices.ContainsFunc(hosts, func(h fleetHost) bool { return h.Kind != "" }) {
		wg.Go(func() { cloudPaused = a.cloudPauseReason(ctx) })
	}
	// Host notes, or the cached copy when the manager doesn't answer; none without a manager.
	var notes []controller.HostNotes
	wg.Go(func() { notes, _, _ = a.allHostNotes(ctx, notesLineAge) })
	for i, host := range hosts {
		wg.Go(func() {
			if host.Kind != "" && i >= visible {
				return
			}
			hostCtx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
			defer cancel()
			repoDir, warn := "", func(string) {}
			if i == selected {
				repoDir = dir
				warn = func(message string) { warnings = append(warnings, message) }
			}
			row, s, paused := a.probeHost(hostCtx, host, repoDir, i < visible, warn)
			if paused {
				boxdPaused.Store(true)
			}
			if i == selected {
				current = s
			}
			if i < visible {
				rows[i] = row
			}
		})
	}
	wg.Wait()
	for _, message := range warnings {
		a.warn(message)
	}
	// Without a controller, a boxd's own pause applies, as when box picks a host.
	if ctl, err := a.configuredControllerClient(); cloudPaused == "" && ctl == nil && err == nil && boxdPaused.Load() {
		cloudPaused = cloudPausedWhy
	}
	for i := range rows {
		if cloudPaused != "" && rows[i].Kind != "" && rows[i].Reachable && rows[i].Error == "" {
			rows[i].Available = false
			rows[i].Unavailable = cloudPaused
		}
	}
	a.enrichControllerStatus(ctx, hosts, rows, &current, selected, listOnly)
	attachNotes(notes, hosts, rows)
	current.Hosts = rows
	return current
}

// probeHost asks one host how it is: its row, a PC's own report, and whether its boxd's page has
// cloud launches paused. A host that isn't listed has no row, so its boxd isn't asked.
func (a *App) probeHost(ctx context.Context, host fleetHost, dir string, listed bool, warn func(string)) (row fleetHostStatus, s StatusReport, cloudPaused bool) {
	app := *a
	if host.Kind != "" {
		return app.probeCloudStatus(ctx, host), s, false
	}
	app.Remote, app.Project = host.Remote, host.Project
	app.Warn = func(string) {}
	// An asleep overflow host's row is what its waker said: its runtime is asked nothing.
	if st, ok := app.wakeState(ctx, host); ok && st.Asleep() {
		return asleepRow(host, st, app.clock()), app.asleepReport(host, st), false
	}
	app.Warn = warn
	s = app.Status(ctx, dir)
	if s.Reachable && ctx.Err() != nil {
		s = StatusReport{
			Remote: s.Remote, Reachable: true, Mode: s.Mode, Update: s.Update, Repo: s.Repo,
			MaxBoxes: -1, SlotsFree: -1, Error: ctx.Err().Error(),
			Advice: fmt.Sprintf("unavailable: incomplete status for %s (%s)", host.Remote, ctx.Err()),
		}
	}
	if !listed {
		return row, s, false
	}
	row = fleetHostStatus{
		Name: host.Name, Remote: host.Remote, Project: host.Project, Priority: host.Priority, Role: host.Role,
		Reachable: s.Reachable, Available: s.Available, Error: s.Error,
		Mode: s.Mode, Room: s.Room, Sizes: s.Sizes, GPU: s.GPU,
	}
	if s.Reachable && s.Error == "" {
		var prio *int
		row.Queued, _, _, prio, cloudPaused, _ = app.fleetBoxdState(ctx, host.DashboardURL)
		if prio != nil {
			row.Priority = *prio
		}
	}
	return row, s, cloudPaused
}

func (a *App) probeCloudStatus(ctx context.Context, host fleetHost) fleetHostStatus {
	row := fleetHostStatus{
		Name:      host.Name,
		Kind:      host.Kind,
		CloudMode: host.Mode,
		Priority:  host.Priority,
		Role:      host.Role,
		GPU:       gpuNone,
	}
	if row.CloudMode == "" {
		row.CloudMode = cloudModeFunction
	}
	ch, err := a.newCloudHost(host)
	if err != nil {
		row.Error = firstLine(err.Error())
		return row
	}
	cand, p := ch.probeStatus(ctx)
	if cand.Reachable && cand.Error == "" {
		a.reportCloudUsage(ctx, host, p)
	}
	row.Reachable = cand.Reachable
	row.Error = cand.Error
	row.Mode = cand.Mode
	row.Sizes = cand.Sizes
	if cand.HasGPU {
		if cand.Unavailable != "" {
			row.GPU = "unavailable: " + cand.Unavailable
		} else {
			row.GPU = "free"
		}
	}
	if !cand.Reachable || cand.Error != "" {
		return row
	}
	row.Available = cand.Unavailable == ""
	row.Running = p.Running
	row.MaxConcurrent = p.MaxConcurrent
	row.maxTimeout = time.Duration(p.MaxTimeoutSec) * time.Second
	row.Paused = p.Paused
	row.Budget = p.Budget
	row.Room = fmt.Sprintf("%d/%d running", p.Running, p.MaxConcurrent)
	return row
}

type fleetBoxdSnapshot struct {
	Queue        bool       `json:"queue"`
	QueueUser    bool       `json:"queueUser"`
	QueueHistory bool       `json:"queueHistory"`
	Priority     *int       `json:"priority,omitempty"`
	Jobs         []dash.Job `json:"jobs"`
	CloudPaused  bool       `json:"cloudPaused"`
}

func (a *App) readFleetBoxdState(ctx context.Context, dashboardURL string) (fleetBoxdSnapshot, bool) {
	if dashboardURL == "" {
		var err error
		dashboardURL, err = a.DashURL(ctx)
		if err != nil {
			return fleetBoxdSnapshot{}, false
		}
	}
	code, body, err := a.boxdRequest(ctx, http.MethodGet, strings.TrimRight(dashboardURL, "/")+"/api/state", "", nil)
	var state fleetBoxdSnapshot
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &state) != nil || state.Jobs == nil {
		return fleetBoxdSnapshot{}, false
	}
	return state, true
}

// fleetBoxdState reads a boxd host's queue depth, queue capability (and whether its queue runs a
// user run as ubuntu, #521) and priority, and whether its page has cloud launches paused
// (dash.State.CloudPaused). held is whether a waiting job there gets the next room (dash.Job.Holding).
func (a *App) fleetBoxdState(ctx context.Context, dashboardURL string) (queued *int, queueCapable, queueUser bool, priority *int, cloudPaused, held bool) {
	state, ok := a.readFleetBoxdState(ctx, dashboardURL)
	if !ok {
		return nil, false, false, nil, false, false
	}
	n := 0
	for _, job := range state.Jobs {
		if job.State == dash.JobQueued {
			n++
			held = held || job.Holding
		}
	}
	return &n, state.Queue, state.QueueUser, state.Priority, state.CloudPaused, held
}

func writeFleet(w io.Writer, hosts []fleetHostStatus) {
	ready, reachable, showPriority := 0, 0, false
	for _, host := range hosts {
		if host.Available {
			ready++
		}
		if host.Reachable {
			reachable++
		}
		if host.Priority != 0 {
			showPriority = true
		}
	}
	fmt.Fprintf(w, "hosts: %d available, %d of %d reachable\n", ready, reachable, len(hosts))
	for _, host := range hosts {
		writeFleetHost(w, host, showPriority)
		if host.Off != "" {
			fmt.Fprintf(w, "    off: %s; box starts no run there\n", host.Off)
		}
		if host.Notes != "" {
			fmt.Fprintf(w, "    notes: %s\n", host.Notes)
		}
	}
}

func writeFleetHost(w io.Writer, host fleetHostStatus, showPriority bool) {
	prio := ""
	if showPriority {
		prio = fmt.Sprintf("priority %d, ", host.Priority)
	}
	if host.Kind != "" {
		cloudMode := host.CloudMode
		if cloudMode == "" {
			cloudMode = cloudModeFunction
		}
		fmt.Fprintf(w, "  %s (%s, %s%s)", host.Name, host.Kind, cloudMode, roleTag(host.Role))
		if !host.Reachable || host.Error != "" {
			fmt.Fprintf(w, ": %sunavailable (%s)\n", prio, host.Error)
			return
		}
		parts := []string{fmt.Sprintf("%d/%d running", host.Running, host.MaxConcurrent)}
		if b := host.Budget; b != nil {
			if b.CapUSD > 0 {
				parts = append(parts, fmt.Sprintf("$%.2f of $%.2f this month", b.SpentUSD, b.CapUSD))
			} else {
				parts = append(parts, fmt.Sprintf("$%.2f this month", b.SpentUSD))
			}
		}
		if host.Paused {
			parts = append(parts, "paused")
		}
		if host.Unavailable != "" {
			parts = append(parts, host.Unavailable)
		}
		if b := host.Budget; b != nil && b.CapUSD > 0 {
			if b.SpentUSD+b.RunningUSD >= b.CapUSD {
				parts = append(parts, "cap reached")
			} else if b.WarnAt > 0 && b.SpentUSD/b.CapUSD >= b.WarnAt {
				parts = append(parts, "warning")
			}
		}
		fmt.Fprintf(w, ": %s%s\n", prio, strings.Join(parts, " · "))
		return
	}
	fmt.Fprintf(w, "  %s (%s/%s%s)", host.Name, host.Remote, host.Project, roleTag(host.Role))
	if host.Asleep {
		fmt.Fprintf(w, ": %s%s\n", prio, asleepLine(host))
		return
	}
	if !host.Reachable {
		if host.LastSeen != nil && host.LastState != nil {
			fmt.Fprintf(w, ": %s%s\n", prio, formatControllerCachedSummary(*host.LastSeen, host.LastStateStale, *host.LastState, host.now))
		} else {
			fmt.Fprintf(w, ": %sunavailable (%s)\n", prio, host.Error)
		}
		return
	}
	mode, queue := host.Mode, "unknown"
	if mode == "" {
		mode = "unknown"
	}
	if host.Error != "" {
		fmt.Fprintf(w, ": %s%s, capacity unknown (%s)\n", prio, mode, host.Error)
		return
	}
	if host.Queued != nil {
		queue = fmt.Sprint(*host.Queued)
	}
	fmt.Fprintf(w, ": %s%s, room %s, GPU %s, queue %s\n", prio, mode, host.Room, host.GPU, queue)
}

// roleTag names an overflow host's role beside its name; always-on hosts get nothing (#439).
func roleTag(role string) string {
	if role == roleOverflow {
		return ", overflow"
	}
	return ""
}
