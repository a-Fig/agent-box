package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// PollEvery is how often the watcher lists Incus (docs/ui.md, "Watching
// Incus"); SampleEvery how often it writes samples.
const (
	PollEvery   = 3 * time.Second
	SampleEvery = time.Minute
	execTimeout = 3 * time.Second
)

// Watcher polls Incus, keeps the dashboard's state, turns changes into SSE
// events and records them in the history.
type Watcher struct {
	Incus       Incus
	Hist        *History
	Now         func() time.Time
	MachineID   string
	MachineName string
	// ControllerID is this host's ID on the fleet manager, which files its notes under it (#499).
	ControllerID string
	WSLMemory    func() int64  // bytes the distro's VM holds
	HasGPU       func() bool   // whether this host can give a box a GPU; nil reads false
	NoTray       bool          // no tray can run here (not WSL), so the mode stays as set: Machine.NoTray
	Version      *dash.Version // this boxd's build, shown as Machine.Boxd; nil if unknown
	Logf         func(format string, args ...any)
	// Queue is the waiting jobs (docs/queue.md).
	Queue *Queue
	// Logs keeps ended jobs' logs off their boxes (#258); nil keeps none.
	Logs *LogKeeper
	// Priority is this host's scheduling priority reported in /api/state
	// (higher wins; nil when unset).
	Priority *int
	// Overflow is set on an overflow host (boxd.json's role): a finished box
	// is kept overflowKeep, not the always-on times (#439).
	Overflow bool
	// Whois names the device at a tailnet address, for the history; "" uses
	// the login.
	Whois func(ctx context.Context, ip string) string
	// Ports publishes boxes' ports to the tailnet (ports.go) in a loop of its
	// own; the watcher only reads where each answers. nil publishes none.
	Ports *Ports
	// Cores is which CPUs share a core with each of the host's (ReadCores), and Cgroups where the
	// boxes' cgroups are, for placeBoxes. Without Cores, boxes stay on the CPUs Incus gave them.
	Cores   [][]int
	Cgroups string
	cpusErr string // why placeBoxes last failed

	// Tickets is the fleet's queue, or nil without a fleet controller (tickets.go).
	Tickets ticketLine

	mu           sync.Mutex
	turns        map[string]turn // ticket -> what the controller last said
	turnsAt      time.Time       // when it last answered, or when boxd started
	over         map[string]bool // tickets whose runs are over, until the controller knows
	asks         []ask           // computers asking to connect (connect.go)
	drainMu      sync.Mutex      // one drain at a time; taken before mu
	drainUntil   time.Time       // new runs are refused until then, for an idle shutdown (drain.go)
	polled       bool
	machine      dash.Machine
	trayVer      string    // user.agent-box.tray-version as last read
	traySince    time.Time // when it took that value
	boxes        map[string]dash.Box
	known        map[string]boxRec // box id -> what was recorded as created
	live         map[string]*dash.Job
	repoOf       map[string]string    // box -> the repo of its latest job
	died         map[string]time.Time // job key -> when a scan first saw it died
	qview        map[string]dash.Job  // queued job -> as last announced
	starting     string               // the queued job being started, one at a time
	startDone    time.Time            // when the last start finished
	noRoom       map[string]time.Time // queued job -> not before (noRoomBackoff)
	started      map[string]dash.Job  // queued jobs started, until a scan sees them
	recentOrigin map[string]string    // repo box -> originKey launched since last fresh poll (#380)
	lastIns      []Instance
	lastProj     Project
	cpu          map[string]cpuMark
	useMarks     map[string]useMark // box -> its last reading (usage.go)
	boxAggs      map[string]*boxAgg // box UID -> its use since its last line
	jobAggs      map[string]*useAgg // live job key -> its use
	lastMode     *modeRec
	sampled      time.Time
	subs         map[chan dash.Event]struct{}
	serviceTried map[string]time.Time         // service box -> when boxd last tried to start it
	idleStopping string                       // box selected by the idle stop worker
	evicting     []Instance                   // boxes the queued start under way deletes for room
	queueBoxes   map[string]bool              // boxes launched by boxd's queue, not yet seen in applyBoxes
	idleSkips    map[string]string            // box -> why its last idle stop didn't go ahead; only that worker uses it
	reapRetry    time.Duration                // reapNow's wait between tries; 0 is 2s
	deleting     map[string]bool              // dashboard deletes in flight
	cloud        map[string]dash.CloudHost    // cloud host name -> its last report (cloud.go)
	overflow     map[string]dash.OverflowHost // the same by an overflow host's ID (#910)
	cloudJobs    map[string]dash.Job          // job key -> a cloud host's running job (cloud.go)
	cloudPaused  bool                         // the page's cloud pause switch
	fleet        dash.FleetState              // the controller's tier list and hosts off, for the page
	pauseMu      sync.Mutex                   // orders the controller's copy with cloudPaused and fleet (cloud.go)
	controller   *dash.ControllerUsage        // the fleet controller's last reported usage
}

type cpuMark struct {
	at    time.Time
	usage int64
}

func (w *Watcher) init() {
	if w.boxes != nil {
		return
	}
	w.boxes, w.known, w.live = map[string]dash.Box{}, map[string]boxRec{}, map[string]*dash.Job{}
	w.repoOf, w.cpu, w.subs = map[string]string{}, map[string]cpuMark{}, map[chan dash.Event]struct{}{}
	w.useMarks, w.boxAggs, w.jobAggs = map[string]useMark{}, map[string]*boxAgg{}, map[string]*useAgg{}
	w.died, w.qview = map[string]time.Time{}, map[string]dash.Job{}
	w.queueBoxes = map[string]bool{}
	w.noRoom, w.started = map[string]time.Time{}, map[string]dash.Job{}
	w.recentOrigin = map[string]string{}
	w.turns, w.over, w.turnsAt = map[string]turn{}, map[string]bool{}, w.Now()
	w.machine = dash.Machine{ID: w.MachineID, Name: w.MachineName, ControllerID: w.ControllerID, Boxd: w.Version, Config: w.hostConfig(false), NoTray: w.NoTray}
	jobs, boxes := w.Hist.Open()
	w.cloudJobs = map[string]dash.Job{}
	for _, j := range jobs {
		if !j.OnCloud() {
			w.live[j.Key] = &j
		} else if now := w.Now().UTC(); now.Sub(j.StartedAt) < cloudJobMax {
			w.cloudJobs[j.Key] = j
		} else { // its host never reported again, say because it was removed
			j.State, j.EndedAt = dash.JobLost, &now
			w.putCloudJob(j)
		}
	}
	for _, b := range boxes {
		w.known[b.id()] = b
	}
	w.lastMode = w.Hist.LastMode()
	w.Queue.setMachine(w.MachineID)
}

func (w *Watcher) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
	}
}

// Run polls until ctx ends.
func (w *Watcher) Run(ctx context.Context, coolIdle bool) {
	t := time.NewTicker(PollEvery)
	defer t.Stop()
	prune := time.NewTicker(time.Hour)
	defer prune.Stop()
	for {
		w.Poll(ctx)
		// Once the first poll has read how long to keep the history, and when that changes.
		if w.Hist.takePruneDue() {
			if err := w.Hist.Prune(); err != nil {
				w.logf("boxd: %v", err)
			}
		}
		w.mu.Lock()
		w.dropAsks()
		w.mu.Unlock()
		w.keepServices(ctx)
		if coolIdle {
			w.coolIdleBoxes(ctx)
		} else {
			w.reconcileIdleStops(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-prune.C:
			if err := w.Hist.Prune(); err != nil {
				w.logf("boxd: %v", err)
			}
		}
	}
}

// Instances is the boxes as last read, and whether that read worked.
func (w *Watcher) Instances() ([]Instance, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastIns, w.polled && w.machine.Reachable
}

// Poll reads Incus once and applies what changed.
func (w *Watcher) Poll(ctx context.Context) {
	w.mu.Lock()
	w.init()
	w.mu.Unlock()
	now := w.Now().UTC()
	ins, err := w.Incus.Instances(ctx)
	var proj Project
	if err == nil {
		proj, err = w.Incus.Project(ctx)
	}
	if err != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.logf("boxd: incus: %v", err)
		if w.machine.Reachable || !w.polled {
			w.polled = true
			w.machine.Reachable = false
			w.emit(dash.Event{Name: dash.EventMachine, Data: w.machine})
		}
		return
	}
	if proj.Config[mode.DrainingKey] != "" {
		if err := w.ClearStaleDrain(ctx); err != nil {
			w.logf("boxd: can't clear a stale %s: %v", mode.DrainingKey, err)
		}
	}
	scans, use := w.scanAll(ctx, ins)

	w.mu.Lock()
	defer w.mu.Unlock()
	wasPolled := w.polled
	w.polled = true
	w.Hist.SetDays(historyDays(proj.Config)) // before the jobs: applyJobs asks which are too old
	boxes := map[string]dash.Box{}
	present := map[string]Instance{}
	for _, in := range ins {
		present[in.Name] = in
	}
	for _, in := range ins {
		w.track(now, in, use[in.Name])
	}
	// Jobs first, so a box's repo is known before the box is built.
	w.applyJobs(now, ins, scans, "")
	for _, in := range ins {
		boxes[in.Name] = w.box(now, in)
	}
	directBoxes := w.applyBoxes(now, ins, boxes, wasPolled)
	w.applyMachine(now, ins, proj)
	w.placeBoxes(ins)
	if now.Sub(w.sampled) >= SampleEvery {
		w.sampled = now
		w.sample(now, ins, boxes)
	}
	w.lastIns, w.lastProj = ins, proj
	for _, in := range directBoxes {
		w.creditDirectBox(now, in)
	}
	if !w.startDone.After(now) {
		clear(w.recentOrigin)
	}
	w.schedule(now, ins)
}

// scanAll scans the running boxes' job files, in parallel. A box missing from
// the result couldn't be scanned. It also returns each scanned box's counters,
// where it could read them.
func (w *Watcher) scanAll(ctx context.Context, ins []Instance) (map[string][]scanned, map[string]*counters) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	out, use := map[string][]scanned{}, map[string]*counters{}
	for _, in := range ins {
		if in.Status != "Running" {
			continue
		}
		skip := w.Hist.EndedOn(in)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, execTimeout)
			defer cancel()
			b, err := w.Incus.Exec(c, name, scanScript, slices.Collect(maps.Keys(skip))...)
			if err != nil {
				w.logf("boxd: scan %s: %v", name, err)
				return
			}
			mu.Lock()
			out[name] = parseScan(b, skip)
			if c, ok := parseCounters(b); ok {
				use[name] = &c
			}
			mu.Unlock()
		}(in.Name)
	}
	wg.Wait()
	return out, use
}

// holds says whether a box created at created can be the box a job started at
// started ran on: names are reused, and box run --new makes the job's ID
// before it launches the box (dash.JobBoxGrace). Whether the job's files are
// on the box decides the rest.
func holds(created, started time.Time) bool {
	return !created.After(started.Add(dash.JobBoxGrace))
}

// ranOnInstance says whether j ran on the box in is (ranOn). The reaper reads Incus instances,
// not dash.Boxes, so the box is made the way the dashboard's is (boxUID).
func ranOnInstance(j dash.Job, in Instance) bool {
	return ranOn(j, dash.Box{Name: in.Name, Machine: j.Machine, UID: boxUID(in), CreatedAt: in.CreatedAt.UTC()})
}

// ranOn is dash.Job.RanOn for boxd's own paths: the watcher, the log endpoint and the reaper. A job
// recorded without a BoxUID falls back to holds, the rule boxd used before jobs had one, where the
// dashboard shows it on no box: these paths act on running jobs, and would mark a live one lost.
func ranOn(j dash.Job, b dash.Box) bool {
	if j.BoxUID == "" {
		return j.Box == b.Name && j.Machine == b.Machine && holds(b.CreatedAt, j.StartedAt)
	}
	return j.RanOn(b)
}

// EndJob applies box's report of how a job ended (POST /api/jobs/ended). It
// takes it only for a job boxd knows is running or paused, and says whether
// it did.
//
// box posts the report before it deletes a throwaway, so when the job isn't
// live yet (it ran between two polls, or a poll's scan is still in flight)
// boxd scans that box now and then applies the report.
func (w *Watcher) EndJob(ctx context.Context, b dash.JobEndedBody) bool {
	w.lastReading(ctx, b)
	if w.endJob(b) {
		return true
	}
	ins, err := w.Incus.Instances(ctx)
	if err != nil {
		return false
	}
	for _, in := range ins {
		if in.Name != b.Box || in.Status != "Running" {
			continue
		}
		scans, _ := w.scanAll(ctx, []Instance{in})
		w.mu.Lock()
		w.applyJobs(w.Now().UTC(), []Instance{in}, scans, in.Name)
		w.mu.Unlock()
	}
	return w.endJob(b)
}

func (w *Watcher) endJob(b dash.JobEndedBody) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	for key, j := range w.live {
		if j.Box != b.Box || j.ID != b.ID {
			continue
		}
		before := *j
		at, now := b.EndedAt.UTC(), w.Now().UTC()
		if at.IsZero() || at.Before(j.StartedAt) || at.After(now) {
			at = now // the laptop's clock may be off
		}
		exit := b.Exit
		j.State, j.Exit, j.EndedAt = dash.JobDone, &exit, &at
		if t := tailOf([]byte(b.Tail)); t != "" {
			j.Tail = t
		}
		delete(w.died, key)
		w.settle(key, j, before)
		return true
	}
	return false
}

// diedAfter is how long a job may look died (its wrapper gone, no .exit)
// before it counts as lost: box cancel kills the wrapper first and writes
// .exit up to 5s later.
const diedAfter = 10 * time.Second

// applyJobs updates the jobs from the scans and the boxes' states. With only
// set, ins and scans hold that box alone, and other boxes' jobs are left be.
func (w *Watcher) applyJobs(now time.Time, ins []Instance, scans map[string][]scanned, only string) {
	byName := map[string]Instance{}
	for _, in := range ins {
		byName[in.Name] = in
	}
	seen := map[string]bool{}
	for box, jobs := range scans {
		in := byName[box]
		for _, s := range jobs {
			name, id, started := jobStart(s.Job)
			if s.Meta != nil && s.Meta.QueuedAt != "" {
				// A job from the queue is named when it is queued and starts
				// later: its start is the .meta's.
				if t, err := time.Parse(time.RFC3339, s.Meta.StartedAt); err == nil {
					started = t.UTC()
				}
			}
			if name != box || started.IsZero() || !holds(in.CreatedAt, started) {
				continue
			}
			key := dash.JobKey(box, id, started)
			seen[key] = true
			if s.Skipped {
				continue
			}
			j, ok := w.live[key]
			if !ok {
				if old, done := w.Hist.Job(key); done && old.State != dash.JobRunning && old.State != dash.JobPaused {
					continue // recorded as ended already
				}
				if s.State != "running" && w.Hist.Expired(started) {
					continue // pruned, though its box still has its files
				}
				j = w.newJob(key, id, box, started, in, s.Meta)
				w.live[key] = j
				delete(w.started, s.Job)
				w.record(record{Type: recJobStart, At: started, Job: j})
			} else if s.Meta != nil && j.Command == "" && j.Reason == "" {
				fillMeta(j, s.Meta)
			}
			if j.Repo != "" {
				w.repoOf[box] = j.Repo
			}
			before := *j
			if s.Tail != "" {
				j.Tail = s.Tail
			}
			switch s.State {
			case "unknown":
				// Keep the last known state until the PID can be checked.
			case "done":
				j.State, j.Exit, j.EndedAt = dash.JobDone, s.Exit, s.EndedAt
				if j.EndedAt == nil {
					j.EndedAt = &now
				}
				j.Phases = s.phases()
			case "died":
				if first, ok := w.died[key]; !ok {
					w.died[key] = now
				} else if now.Sub(first) >= diedAfter {
					j.State, j.EndedAt = dash.JobLost, &now
				}
			default:
				j.State = dash.JobRunning
			}
			if s.State != "died" || j.State == dash.JobLost {
				delete(w.died, key)
			}
			w.settle(key, j, before)
		}
	}
	for key, j := range w.live {
		if only != "" && j.Box != only {
			continue
		}
		in, ok := byName[j.Box]
		before := *j
		switch {
		case !ok || !ranOnInstance(*j, in):
			j.State, j.EndedAt = dash.JobLost, &now // the box went (or is a new one by the same name)
		case in.Status == "Frozen":
			j.State = dash.JobPaused
		case in.Status == "Stopped" || in.Status == "Error":
			j.State, j.EndedAt = dash.JobLost, &now // stopping a box kills its jobs
		case in.Status == "Running":
			if _, scanned := scans[j.Box]; scanned && !seen[key] {
				j.State, j.EndedAt = dash.JobLost, &now // its files are gone
			} else if j.State == dash.JobPaused && scanned {
				j.State = dash.JobRunning
			}
		}
		w.settle(key, j, before)
	}
}

// keepLog copies an ended job's log and kept files off its box, before a reap or a reuse can
// take them.
func (w *Watcher) keepLog(j dash.Job) {
	ctx, cancel := context.WithTimeout(context.Background(), keepLogTime)
	defer cancel()
	if err := w.Logs.Keep(ctx, w.Incus, j); err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logf("boxd: keeping %s.%s's log: %v", j.Box, j.ID, err)
	}
	if err := w.Logs.KeepFiles(ctx, w.Incus, j, keptArchive); err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logf("boxd: keeping %s.%s's files: %v", j.Box, j.ID, err)
	}
	err := w.Logs.KeepFiles(ctx, w.Incus, j, savedArchive)
	if j.Result() == dash.ResultCancelled && errors.Is(err, fs.ErrNotExist) {
		// A cancel stops the wrapper before it saves. Of 281 cancelled jobs to 2026-12-22, agents
		// pulled files from two afterwards, so the box doesn't wait for a pull.
		err = nil
	}
	if err == nil {
		// The mark lets the box stop or go, so it comes last.
		err = w.Logs.KeepReport(ctx, w.Incus, j)
	}
	if err == nil {
		err = w.markSaved(ctx, j)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logf("boxd: saving what %s.%s wrote: %v", j.Box, j.ID, err)
	}
}

// settle records and announces a job that changed, and drops it from the
// live set once it ended.
func (w *Watcher) settle(key string, j *dash.Job, before dash.Job) {
	ended := j.State == dash.JobDone || j.State == dash.JobLost
	if ended {
		j.Usage = w.jobAggs[key].result()
		delete(w.jobAggs, key)
		r := record{Type: recJobEnd, Job: j}
		if j.EndedAt != nil {
			r.At = *j.EndedAt
			r.Seconds = j.EndedAt.Sub(j.StartedAt).Seconds()
		}
		w.record(r)
		delete(w.live, key)
		w.endTicket(j.Ticket)
		if w.Logs != nil {
			done := w.Logs.begin(j.Box) // now, so an eviction that comes first waits for it
			go func(j dash.Job) {
				defer done()
				w.keepLog(j)
			}(*j)
		}
		w.reapEnded(j)
	}
	if ended || !reflect.DeepEqual(before, *j) {
		w.emit(dash.Event{Name: dash.EventJob, Data: *j})
	}
}

func (w *Watcher) newJob(key, id, box string, started time.Time, in Instance, m *meta) *dash.Job {
	sz := mode.SizeOf(in.Config)
	j := &dash.Job{Key: key, ID: id, Box: box, BoxUID: boxUID(in), Machine: w.MachineID, State: dash.JobRunning,
		StartedAt: started, Size: sz.Name, GPU: sz.GPU}
	if m != nil {
		fillMeta(j, m)
		if t, err := time.Parse(time.RFC3339, m.QueuedAt); err == nil {
			t = t.UTC()
			j.QueuedAt = &t
		}
	}
	j.Kind = dash.Classify(j.Command, j.GPU)
	return j
}

// boxUID is in's dash.Box UID: Incus's volatile.uuid, made when the instance is, or its creation
// time where the instance has none. A job's files are on the box it ran on, so the box a scan
// finds a job on is its box, whatever the clocks say.
func boxUID(in Instance) string {
	if u := in.Config["volatile.uuid"]; u != "" {
		return u
	}
	return in.CreatedAt.UTC().Format(time.RFC3339Nano)
}

func fillMeta(j *dash.Job, m *meta) {
	j.Reason, j.Command, j.Repo, j.Branch, j.Commit = m.Reason, m.Command, m.Repo, m.Branch, m.Commit
	if m.Source.Valid() {
		j.Source = m.Source
	}
	session := m.Agent.Display
	if session == "" {
		session = lastElem(m.Agent.Worktree)
	}
	j.Agent = dash.Agent{Client: m.Agent.Client, Session: session, Host: m.Agent.Host, Worktree: m.Agent.Worktree}
	j.Ticket = m.Ticket
	if j.Size == "" {
		if m.Size != "" {
			j.Size = m.Size
		}
		j.GPU = j.GPU || m.GPU
	}
	j.Kind = dash.Classify(j.Command, j.GPU)
}

func lastElem(p string) string {
	p = strings.TrimRight(p, `/\`)
	return p[strings.LastIndexAny(p, `/\`)+1:]
}

func (w *Watcher) box(now time.Time, in Instance) dash.Box {
	sz := mode.SizeOf(in.Config)
	repo := w.repoOf[in.Name]
	if repo == "" && !unsetTime(in.CreatedAt) {
		if r := w.Hist.BoxRepo(in.Name, in.CreatedAt.UTC()); r != "" {
			w.repoOf[in.Name] = r
			repo = r
		}
	}
	b := dash.Box{Name: in.Name, Machine: w.MachineID, Size: sz.Name, GPU: sz.GPU, State: strings.ToLower(in.Status),
		Throwaway: in.Config[jobrun.ThrowawayKey] == "true", Repo: repo, CreatedAt: in.CreatedAt.UTC(), UID: boxUID(in)}
	b.Port, b.Service = BoxPort(in.Config), jobrun.IsService(in.Config)
	if !b.Service {
		if raw := in.Config[jobrun.ExpiresKey]; mode.ProtectedDeadline(raw) {
			if hold := mode.Held(in.Config, now); hold.After(now) {
				b.ExpiresAt = &hold
			}
		} else if t, err := time.Parse(time.RFC3339, raw); err == nil {
			t = mode.Held(in.Config, t).UTC() // when the reaper deletes it
			b.ExpiresAt = &t
		}
	}
	b.PublicPort = w.Ports.PublicPort(in, b.Port)
	b.MemLimit, _ = mode.ParseBytes(in.ExpandedConfig["limits.memory"])
	b.CPUs, _ = strconv.Atoi(in.ExpandedConfig["limits.cpu"])
	if in.State != nil {
		b.MemUsed = in.State.Memory.Usage
		if prev, ok := w.cpu[in.Name]; ok && b.CPUs > 0 && in.Status == "Running" {
			if dt := now.Sub(prev.at); dt > 0 {
				pct := float64(in.State.CPU.Usage-prev.usage) / float64(dt) / float64(b.CPUs) * 100
				b.CPUPct = min(max(round2(pct), 0), 100)
			}
		}
		w.cpu[in.Name] = cpuMark{now, in.State.CPU.Usage}
	} else {
		delete(w.cpu, in.Name) // stopped or gone: a restarted box's CPU counter starts again from 0
	}
	return b
}

// applyBoxes records boxes created and deleted, and announces changes. It returns newly seen
// boxes that weren't launched by boxd's own queue, once the initial poll has passed.
func (w *Watcher) applyBoxes(now time.Time, ins []Instance, boxes map[string]dash.Box, wasPolled bool) []Instance {
	ids := map[string]bool{}
	var direct []Instance
	for _, in := range ins {
		if unsetTime(in.CreatedAt) {
			continue
		}
		sz := mode.SizeOf(in.Config)
		rec := boxRec{Name: in.Name, Size: sz.Name, GPU: sz.GPU, CreatedAt: in.CreatedAt.UTC()}
		ids[rec.id()] = true
		if _, ok := w.known[rec.id()]; !ok {
			w.known[rec.id()] = rec
			w.record(record{Type: recBoxCreate, At: rec.CreatedAt, Box: &rec})
			if w.queueBoxes[in.Name] {
				delete(w.queueBoxes, in.Name)
			} else if wasPolled {
				direct = append(direct, in)
			}
		}
	}
	for id, rec := range w.known {
		if !ids[id] {
			delete(w.known, id)
			w.record(record{Type: recBoxDelete, At: now, Box: &rec})
		}
	}
	for name, b := range boxes {
		if old, ok := w.boxes[name]; !ok || !reflect.DeepEqual(old, b) {
			w.emit(dash.Event{Name: dash.EventBox, Data: b})
		}
	}
	for name := range w.boxes {
		if _, ok := boxes[name]; !ok {
			w.emit(dash.Event{Name: dash.EventBoxGone, Data: dash.BoxGone{Name: name, Machine: w.MachineID}})
			delete(w.cpu, name)
			delete(w.useMarks, name)
			delete(w.repoOf, name)
		}
	}
	w.boxes = boxes
	return direct
}

// gpuProjectKey is the project key that tells a GPU host from one without (cmd/box's gpuKey):
// setup-host.sh sets it to allow on WSL and to block elsewhere.
const gpuProjectKey = "restricted.devices.unix-char"

func (w *Watcher) applyMachine(now time.Time, ins []Instance, proj Project) {
	cfg := proj.Config
	m := dash.Machine{ID: w.MachineID, Name: w.MachineName, ControllerID: w.ControllerID, Reachable: true, Mode: cfg[mode.ProjectModeKey],
		Boxd: w.Version, Config: w.hostConfig(w.HasGPU != nil && w.HasGPU()), NoTray: w.NoTray}
	// A GPU box needs the device and the project's say-so, as box's own check reads it: "block"
	// refuses, and so does an unset key on a restricted project, where Incus defaults it to block.
	blocked := cfg[gpuProjectKey] == "block" || (cfg[gpuProjectKey] == "" && cfg["restricted"] == "true")
	m.Config.GPU = m.Config.GPU && !blocked
	for key, set := range map[string]*bool{"limits.cpu": &m.Config.Capped.CPU, "limits.memory": &m.Config.Capped.Memory,
		"limits.instances": &m.Config.Capped.Instances, "limits.disk": &m.Config.Capped.Disk} {
		*set = cfg[key] != ""
	}
	if v := cfg[mode.ProjectTrayVersionKey]; v != "" {
		var tv dash.Version
		if json.Unmarshal([]byte(v), &tv) == nil && tv.Commit != "" {
			if tv.Time != nil {
				t := tv.Time.UTC()
				tv.Time = &t
			}
			// When the key took this value, so the page can tell a tray that updates within the
			// hour from one that is stuck.
			if v != w.trayVer {
				w.trayVer, w.traySince = v, now.UTC().Truncate(time.Second)
			}
			since := w.traySince
			tv.Since = &since
			m.Tray = &tv
		}
	}
	if v := cfg[ProjectNameKey]; v != "" {
		m.Name = v
	}
	m.Updates = updateSetting(cfg)
	if v := cfg[mode.ProjectModeRequestKey]; v != "" {
		var r dash.ModeRequest
		if json.Unmarshal([]byte(v), &r) == nil && r.Mode != "" {
			m.ModeRequested = &r
		}
	}
	if t, err := time.Parse(time.RFC3339, cfg[mode.ProjectTraySeenKey]); err == nil {
		t = t.UTC()
		m.TrayLastSeen = &t
	}
	if v := cfg[mode.ProjectHostUsageKey]; v != "" {
		var u dash.HostUsage
		if json.Unmarshal([]byte(v), &u) == nil && u.MemTotal > 0 && u.CPUs > 0 {
			m.Host = &u
		}
	}
	// Which enforcer wrote the heartbeat. Values other than boxtray's are unknown.
	switch e := cfg[mode.ProjectEnforcerKey]; e {
	case dash.EnforcerTray, dash.EnforcerHeadless:
		m.Enforcer = e
	}
	m.HistoryDays = historyDays(cfg)
	m.Caps, m.Allocated, m.Room = allot(cfg, proj, ins)
	m.WSLMemory = w.WSLMemory()

	if cur := (modeRec{m.Mode}); m.Mode != "" && (w.lastMode == nil || *w.lastMode != cur) {
		w.lastMode = &cur
		w.record(record{Type: recMode, At: now, Mode: &cur})
	}
	was := w.machine
	w.machine = m // spaces reads the mode and enforcer from it
	m.Free, m.MostFree = w.spaces(now, ins, proj)
	w.machine = m
	if !reflect.DeepEqual(was, m) {
		w.emit(dash.Event{Name: dash.EventMachine, Data: m})
	}
}

// allot works out the project's caps, what boxes hold of them and how many
// boxes of each size fit, as box status does: a box holds at least its size's
// CPUs (the tray puts them back), and disk is Incus's own count,
// which includes the image cache. A cap that is unset doesn't limit.
func allot(cfg map[string]string, proj Project, ins []Instance) (caps, held dash.Resources, room dash.Room) {
	caps.CPU, _ = strconv.Atoi(cfg["limits.cpu"])
	caps.Memory, _ = mode.ParseBytes(cfg["limits.memory"])
	caps.Instances, _ = strconv.Atoi(cfg["limits.instances"])
	caps.Disk, _ = mode.ParseBytes(cfg["limits.disk"])
	for _, in := range ins {
		sz := mode.SizeOf(in.Config)
		cpu, _ := strconv.Atoi(in.ExpandedConfig["limits.cpu"])
		mem, ok := mode.ParseBytes(in.ExpandedConfig["limits.memory"])
		if !ok {
			mem, _ = mode.ParseBytes(sz.Memory)
		}
		held.CPU += max(sz.CPUs, cpu)
		held.Memory += mem
		held.Instances++
	}
	if d, ok := proj.Resources["disk"]; ok && d.Usage >= 0 {
		held.Disk = d.Usage
	}
	fits := func(name string) int {
		sz, _ := mode.LookupSize(name)
		mem, _ := mode.ParseBytes(sz.Memory)
		disk, _ := mode.ParseBytes(sz.Disk)
		n := 1 << 30
		limit := func(capv, used, each int64) {
			if capv > 0 && each > 0 {
				n = min(n, int(max(capv-used, 0)/each))
			}
		}
		limit(int64(caps.Instances), int64(held.Instances), 1)
		limit(int64(caps.CPU), int64(held.CPU), int64(sz.CPUs))
		limit(caps.Memory, held.Memory, mem)
		limit(caps.Disk, held.Disk, disk)
		return n
	}
	room = dash.Room{Mini: fits("mini"), Small: fits("small"), Medium: fits("medium"), Large: fits("large")}
	room.GPUAny = max(min(room.Mini, mode.GPUBoxes-gpuBoxes(ins)), 0)
	room.GPU = min(fits(mode.GPUSize), room.GPUAny)
	return caps, held, room
}

// spaces is what the controller's queue plans with (#844): what a new box can take now, with the
// boxes a queued job may delete gone (spareBoxes), and once every box that ends by itself is gone
// too, as canHoldRoom counts it. With w.mu held.
func (w *Watcher) spaces(now time.Time, ins []Instance, proj Project) (free, most *dash.Space) {
	without := func(gone []Instance) *dash.Space {
		left := map[string]bool{}
		for _, in := range gone {
			left[in.Name] = true
		}
		rest := slices.DeleteFunc(slices.Clone(ins), func(in Instance) bool { return left[in.Name] })
		proj := withoutDisk(proj, gone)
		caps, held, _ := allot(w.capsAfter(proj.Config, proj, rest), proj, rest)
		of := func(capv, used int64) int64 {
			if capv <= 0 {
				return -1
			}
			return max(capv-used, 0)
		}
		return &dash.Space{CPU: int(of(int64(caps.CPU), int64(held.CPU))), Memory: of(caps.Memory, held.Memory),
			Instances: int(of(int64(caps.Instances), int64(held.Instances))), Disk: of(caps.Disk, held.Disk),
			GPU: max(mode.GPUBoxes-gpuBoxes(rest), 0)}
	}
	var ends []Instance
	for _, in := range ins {
		if !jobrun.IsService(in.Config) && !mode.Held(in.Config, now).After(now) {
			ends = append(ends, in)
		}
	}
	return without(w.spareBoxes(ins, now)), without(ends)
}

// gpuBoxes counts the boxes that have the GPU, which each does until it stops.
func gpuBoxes(ins []Instance) int {
	n := 0
	for _, in := range ins {
		if mode.IsGPU(in.Config) && in.Status != "Stopped" {
			n++
		}
	}
	return n
}

func (w *Watcher) sample(now time.Time, ins []Instance, boxes map[string]dash.Box) {
	s := sample{At: now, Kind: "machine", MemCap: w.machine.Caps.Memory, MemAlloc: w.machine.Allocated.Memory,
		WSL: w.machine.WSLMemory}
	for _, in := range ins {
		s.MemUsed += boxes[in.Name].MemUsed
	}
	s.Queued = len(w.queuedJobs())
	if err := w.Hist.Samples(append([]sample{s}, w.useSamples(now)...)); err != nil {
		w.logf("boxd: history: %v", err)
	}
}

func (w *Watcher) record(r record) {
	if err := w.Hist.Record(r); err != nil {
		w.logf("boxd: history: %v", err)
	}
}

// State is GET /api/state.
func (w *Watcher) State() dash.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state()
}

func (w *Watcher) state() dash.State {
	w.init()
	s := dash.State{Machines: []dash.Machine{w.machine}, Boxes: []dash.Box{}, Jobs: []dash.Job{}, Queue: true, QueueUser: true, QueueHistory: true, QueueTicket: w.Tickets != nil, Priority: w.Priority, Now: w.Now().UTC()}
	for _, b := range w.boxes {
		s.Boxes = append(s.Boxes, b)
	}
	slices.SortFunc(s.Boxes, func(a, b dash.Box) int { return strings.Compare(a.Name, b.Name) })
	for _, j := range w.live {
		s.Jobs = append(s.Jobs, *j)
	}
	for _, j := range w.cloudJobs {
		s.Jobs = append(s.Jobs, j)
	}
	slices.SortFunc(s.Jobs, func(a, b dash.Job) int { return b.StartedAt.Compare(a.StartedAt) })
	s.Jobs = append(s.Jobs, w.queuedJobs()...)
	// Each kind has its own room, so a busy day on a cloud host doesn't push the PC's jobs out.
	for _, cloud := range []bool{false, true} {
		s.Jobs = append(s.Jobs, w.Hist.Finished(Filter{Cloud: &cloud, Limit: dash.FinishedInState}).Jobs...)
	}
	c := w.cloudState()
	s.Cloud, s.Overflow, s.CloudPaused, s.Controller = c.Cloud, c.Overflow, c.CloudPaused, c.Controller
	s.Priorities, s.HostsOff, s.HostLimits, s.FleetQueue, s.CloudSpend = w.fleet.Priorities, w.fleet.HostsOff, w.fleet.HostLimits, w.fleet.FleetQueue, w.fleet.CloudSpend
	s.Asks = w.waiting()
	return s
}

// Box returns a box as last polled.
func (w *Watcher) Box(name string) (dash.Box, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	b, ok := w.boxes[name]
	return b, ok
}

// Job returns a live job, or a recorded one.
func (w *Watcher) Job(key string) (dash.Job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if j, ok := w.live[key]; ok {
		return *j, true // copied under the lock: a poll changes the job in place
	}
	return w.Hist.Job(key)
}

// Live is what History.Range needs from now.
func (w *Watcher) Live() Live {
	w.mu.Lock()
	defer w.mu.Unlock()
	return Live{Mode: modeRec{w.machine.Mode}, MemCap: w.machine.Caps.Memory}
}

// Subscribe returns the state now and a channel of the events after it. The
// channel closes when the subscriber falls too far behind; cancel ends it.
func (w *Watcher) Subscribe() (dash.State, <-chan dash.Event, func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.state()
	ch := make(chan dash.Event, 256)
	w.subs[ch] = struct{}{}
	return st, ch, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if _, ok := w.subs[ch]; ok {
			delete(w.subs, ch)
			close(ch)
		}
	}
}

// emit sends e to every subscriber; one whose buffer is full is dropped, and
// its page starts over from state when it reconnects.
func (w *Watcher) emit(e dash.Event) {
	for ch := range w.subs {
		select {
		case ch <- e:
		default:
			delete(w.subs, ch)
			close(ch)
		}
	}
}

// Machine is the PC as last polled.
func (w *Watcher) Machine() dash.Machine {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.machine
}

// JobByID finds the newest job of a box name and ID, live or recorded.
func (w *Watcher) JobByID(box, id string) (dash.Job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.jobByID(box, id)
}

// jobByID is JobByID with w.mu held.
func (w *Watcher) jobByID(box, id string) (dash.Job, bool) {
	for _, j := range w.live {
		if j.Box == box && j.ID == id {
			return *j, true
		}
	}
	return w.Hist.JobByID(box, id)
}
