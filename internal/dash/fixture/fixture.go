// Package fixture builds the dashboard's scenarios from the dash types: what
// boxd would answer for an empty PC, a busy one, one in My PC, and so on. The
// devserver builds them at the current time, the tests at a fixed one.
//
// Everything here is made up: the repos, agents, hosts and paths are fiction,
// since the repo is public. A scenario is the same for the same now.
package fixture

import (
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/boxd"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Scenario is everything the API answers in one situation.
type Scenario struct {
	Name  string        `json:"name"`
	About string        `json:"about"`
	State dash.State    `json:"state"`
	Jobs  dash.JobsPage `json:"jobs"` // GET /api/jobs with no filter: every finished job
	Day   dash.History  `json:"day"`
	Week  dash.History  `json:"week"`
	Month dash.History  `json:"month"`
	// Logs holds the log so far of each job whose box still exists, by key.
	Logs map[string]string `json:"logs"`
}

// The scenarios, one fixture each.
var scenarios = []struct {
	name, about string
	build       func(*world)
}{
	{"empty", "No boxes and no jobs yet: the PC in Shared, the tray alive.", buildEmpty},
	{"busy", "Full mode, three boxes, two jobs running, a day of finished jobs.", buildBusy},
	{"mypc", "My PC is chosen, so every box is frozen, a job paused and two runs queued.", buildMyPC},
	{"full", "The caps are full (a GPU box and a medium box), and runs were turned away today.", buildFull},
	{"tray-down", "The tray hasn't been seen for 14 minutes, so a mode request from a phone isn't being picked up.", buildTrayDown},
	{"no-tray", "A Linux server with no tray: nothing has ever enforced modes, so it stays in Shared and the page offers no mode switch.", buildNoTray},
	{"asking", "The Linux server of no-tray, with two computers whose box setup asks to use it.", buildAsking},
	{"headless", "Nobody is logged on to the PC: the headless enforcer holds Full, and a request for Shared from a phone waits for the tray.", buildHeadless},
	{"lost", "boxd restarted and found a job's box gone: the job is lost.", buildLost},
	{"week", "A week of history: jobs, box-hours, modes and refusals.", buildWeek},
	{"cloud", "The PC in My PC, so runs spill over to four cloud hosts: one well under its cap, one past its warning, one whose cap was just raised, and one the runner itself has paused.", buildCloud},
	{"controller", "The page on Cloudflare: the fleet controller's copy of two hosts, the PC heard from 20s ago and a second PC last heard from 4 minutes ago.", buildController},
	{"nightly", "The host follows nightlies: boxd and the tray run last night's, and Go back to stable is offered.", buildNightly},
}

// Names lists the scenarios.
func Names() []string {
	var out []string
	for _, s := range scenarios {
		out = append(out, s.name)
	}
	return out
}

// Build returns the scenario called name as it would be at now.
func Build(name string, now time.Time) (Scenario, error) {
	for _, s := range scenarios {
		if s.name == name {
			w := newWorld(name, now)
			s.build(w)
			return w.finish(s.name, s.about), nil
		}
	}
	return Scenario{}, fmt.Errorf("no scenario %q; there are %s", name, strings.Join(Names(), ", "))
}

// The fiction.

const (
	machineID   = "pc"
	machineName = "Gaming PC"
	host        = "dev-laptop"
	cacheDisk   = 30 << 30
)

type repo struct {
	url, short string
	branches   []string
	runs       []run
}

type run struct {
	command  string
	reason   string
	size     string
	gpu      bool
	min, max time.Duration
}

var (
	lantern = &repo{"https://github.com/acme/lantern", "lantern",
		[]string{"main", "feat/resumable-sync", "fix/store-lock-order", "feat/metrics-export"},
		[]run{
			{"go test -race ./...", "Full -race suite before opening the PR; it pins every core.", "medium", false, 4 * time.Minute, 9 * time.Minute},
			{"go vet ./... && go test ./...", "Checking the whole module after rebasing on main, while I keep editing.", "medium", false, 2 * time.Minute, 5 * time.Minute},
			{"go build ./cmd/... && GOOS=windows go build ./cmd/...", "Cross-compiling the release binaries for two platforms at once.", "medium", false, time.Minute, 3 * time.Minute},
			{"make release", "Release build with the full test matrix, about 20 minutes.", "large", false, 8 * time.Minute, 16 * time.Minute},
		}}
	tidepool = &repo{"https://github.com/acme/tidepool", "tidepool",
		[]string{"main", "feat/router-cache", "fix/hydration-flash"},
		[]run{
			{"npx vitest run", "Whole vitest suite after the router refactor; it spawns a worker per core.", "medium", false, 3 * time.Minute, 7 * time.Minute},
			{"npm test -- --coverage", "Coverage run for the review; it doubles the suite's memory.", "large", false, 5 * time.Minute, 9 * time.Minute},
			{"npm run build", "Production build to check the bundle size budget.", "small", false, time.Minute, 3 * time.Minute},
		}}
	orbit = &repo{"https://github.com/acme/orbit-android", "orbit-android",
		[]string{"main", "feat/offline-queue", "fix/sync-retry"},
		[]run{
			{"./gradlew :app:testDebugUnitTest", "Robolectric unit tests for the sync change; the full run needs a lot of disk.", "large", false, 6 * time.Minute, 14 * time.Minute},
			{"./gradlew lint assembleRelease", "Lint and a release build, so the PR's CI isn't the first to see them.", "medium", false, 4 * time.Minute, 8 * time.Minute},
		}}
	sparrow = &repo{"https://github.com/acme/sparrow-ml", "sparrow-ml",
		[]string{"main", "exp/lora-rank", "fix/tokenizer-pad"},
		[]run{
			{"uv run pytest -x tests/", "Property tests take 12 minutes here; running them on a box while I write the docs.", "medium", false, 3 * time.Minute, 12 * time.Minute},
			{"uv run python train.py --smoke --steps 200", "Fine-tuning smoke test; it needs CUDA.", "gpu", true, 10 * time.Minute, 35 * time.Minute},
		}}
	repos = []*repo{lantern, tidepool, orbit, sparrow}

	agents = []dash.Agent{
		{Client: "claude-code", Session: "quiet-otter", Host: host, Worktree: `C:\Users\dev\src\lantern\.claude\worktrees\agent-3f1c`},
		{Client: "codex", Session: "brisk-heron", Host: host, Worktree: `C:\Users\dev\src\tidepool`},
		{Client: "claude-code", Session: "amber-fox", Host: host, Worktree: `C:\Users\dev\src\orbit-android\.claude\worktrees\agent-9b20`},
		{Client: "cli", Session: "sparrow-wt-2", Host: host, Worktree: `C:\Users\dev\src\sparrow-wt-2`},
		{Client: "claude-code", Session: "still-pine", Host: host, Worktree: `C:\Users\dev\src\sparrow-ml`},
	}
)

// agentFor picks the agents who work in a repo.
func agentFor(r *repo, rnd *rand.Rand) dash.Agent {
	switch r {
	case lantern:
		return agents[0]
	case tidepool:
		return agents[1]
	case orbit:
		return agents[2]
	}
	return agents[3+rnd.IntN(2)]
}

// world is a scenario being built.
type world struct {
	now        time.Time
	rnd        *rand.Rand
	machine    dash.Machine
	boxes      []dash.Box
	jobs       []dash.Job // every job, newest first once finished
	logs       map[string]string
	segments   []dash.Segment
	refusals   []refusal
	cloud      []dash.CloudHost
	overflow   []dash.OverflowHost
	cloudJobs  []dash.Job // the cloud hosts' jobs, as box reported them
	control    *dash.ControllerUsage
	since      time.Time        // how far back history goes
	others     []dash.Machine   // hosts besides the PC, in the controller's scenario
	source     string           // State.Source
	asks       []dash.Ask       // State.Asks
	priorities *dash.Priorities // State.Priorities
	hostsOff   map[string]dash.HostOff
	hostLimits map[string]dash.HostLimits
	fleetQueue []dash.Ticket
	cloudSpend map[string]dash.CloudSpend
	updates    *dash.UpdateInfo
}

type refusal struct {
	at  time.Time
	why string
}

func newWorld(name string, now time.Time) *world {
	h := fnv.New64a()
	h.Write([]byte(name))
	now = now.UTC().Truncate(time.Second)
	seen := now.Add(-12 * time.Second)
	built := now.Add(-26 * time.Hour)
	v := dash.Version{Commit: "e823842a1f0c9d6b7e5a4c3b2d1e0f9a8b7c6d5e", Time: &built}
	return &world{
		now: now,
		rnd: rand.New(rand.NewPCG(h.Sum64(), 0x5eed)),
		machine: dash.Machine{
			ID: machineID, Name: machineName, Reachable: true, Mode: dash.ModeShared,
			TrayLastSeen: &seen, Enforcer: dash.EnforcerTray,
			Caps:      dash.Resources{CPU: 12, Memory: 12 << 30, Instances: 6, Disk: 150 << 30},
			WSLMemory: 3 << 30,
			Boxd:      &v, Tray: &v,
			Config:  hostConfig(true),
			Updates: &dash.UpdateSetting{Channel: "stable"}, HistoryDays: dash.DefaultHistoryDays,
			// The whole PC as the tray reads it (#294): a 32-thread desktop with 32GiB and a 10GiB GPU.
			Host: &dash.HostUsage{At: seen, CPUs: 32, CPUPct: 38, MemTotal: 32 << 30, MemUsed: 17 << 30,
				GPU: &dash.GPUUsage{Name: "NVIDIA GeForce RTX 3080", MemTotal: 10 << 30, MemUsed: 1800 << 20, Pct: 6}},
		},
		logs:  map[string]string{},
		since: now.Add(-24 * time.Hour),
	}
}

// hostConfig is boxd's HostConfig with every cap set.
func hostConfig(gpu bool) dash.Config {
	c := boxd.HostConfig(gpu)
	c.Capped = dash.Capped{CPU: true, Memory: true, Instances: true, Disk: true}
	return c
}

func sizeOf(name string) mode.Size {
	s, ok := mode.LookupSize(name)
	if !ok {
		panic("fixture: no size " + name)
	}
	return s
}

func bytesOf(v string) int64 {
	n, ok := mode.ParseBytes(v)
	if !ok {
		panic("fixture: bad size " + v)
	}
	return n
}

func ptr[T any](v T) *T { return &v }

// uidOf is a made-up volatile.uuid for the box of name made at created. It is drawn from a hash,
// not w.rnd, so each scenario's other choices stay as they were.
func uidOf(name string, created time.Time) string {
	h := fnv.New128a()
	h.Write([]byte(name + "@" + created.UTC().Format(time.RFC3339Nano)))
	x := fmt.Sprintf("%x", h.Sum(nil))
	return x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
}

// boxUIDAt is the UID of the box of name a job that started at started ran on: the live box of
// that name if it was made by then, else an earlier box of the name, gone now.
func (w *world) boxUIDAt(name string, started time.Time) string {
	for _, b := range w.boxes {
		if b.Name == name && !b.CreatedAt.After(started) {
			return b.UID
		}
	}
	return uidOf(name, started.Truncate(24*time.Hour))
}

func (w *world) hex(n int) string {
	const digits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = digits[w.rnd.IntN(16)]
	}
	return string(b)
}

// box adds a box made age ago that expires in expires (0: no expiry).
func (w *world) box(name, size string, r *repo, state string, throwaway bool, age, expires time.Duration) *dash.Box {
	sz := sizeOf(size)
	b := dash.Box{
		Name: name, Machine: machineID, Size: size, GPU: sz.GPU, State: state, Throwaway: throwaway,
		Repo: r.url, CreatedAt: w.now.Add(-age), MemLimit: bytesOf(sz.Memory),
	}
	b.UID = uidOf(b.Name, b.CreatedAt)
	if expires != 0 {
		b.ExpiresAt = ptr(w.now.Add(expires))
	}
	w.boxes = append(w.boxes, b)
	return &w.boxes[len(w.boxes)-1]
}

// load sets a box's live use: a share of its memory and CPU in use.
func (w *world) load(b *dash.Box, mem, cpu float64) {
	b.MemUsed = int64(float64(b.MemLimit) * mem)
	b.CPUPct = math.Round(cpu*1000) / 10
}

// running adds a job running on b, started ago.
func (w *world) running(b *dash.Box, r *repo, ri int, branch string, ago time.Duration, state string) *dash.Job {
	rn := r.runs[ri]
	started := w.now.Add(-ago)
	id := started.Format("20060102-150405") + "-" + w.hex(4)
	j := dash.Job{
		Key: dash.JobKey(b.Name, id, started), ID: id, Box: b.Name, BoxUID: b.UID, Machine: b.Machine, State: state,
		StartedAt: started, Reason: rn.reason, Command: rn.command, Kind: dash.Classify(rn.command, b.GPU),
		Repo: r.url, Branch: branch, Commit: w.hex(40), Agent: agentFor(r, w.rnd), Size: b.Size, GPU: b.GPU,
	}
	log := w.log(j, 60+w.rnd.IntN(40), true)
	w.logs[j.Key] = log
	j.Tail = tail(log)
	w.jobs = append(w.jobs, j)
	return &w.jobs[len(w.jobs)-1]
}

// cloudJob adds a job on a cloud host, started ago, as box reports it: still running, or ended
// after took with exit.
func (w *world) cloudJob(host string, r *repo, ri int, branch string, ago, took time.Duration, exit *int) {
	rn := r.runs[ri]
	started := w.now.Add(-ago)
	id := started.Format("20060102-150405") + "-" + w.hex(4)
	j := dash.Job{
		Key: dash.JobKey(r.short, id, started), ID: id, Box: r.short, Machine: dash.CloudMachine + host, State: dash.JobRunning,
		StartedAt: started, Reason: rn.reason, Command: rn.command, Kind: dash.Classify(rn.command, rn.gpu),
		Repo: r.url, Branch: branch, Commit: w.hex(40), Agent: agentFor(r, w.rnd), Size: rn.size, GPU: rn.gpu,
	}
	if exit != nil {
		j.State, j.Exit, j.EndedAt = dash.JobDone, exit, ptr(started.Add(took))
		j.Tail = tail(w.log(j, 40, false))
	}
	w.cloudJobs = append(w.cloudJobs, j)
}

// queued adds a job that has waited in the queue since ago, for why, at the end of the line.
func (w *world) queued(r *repo, ri int, branch, why string, ago time.Duration) *dash.Job {
	rn := r.runs[ri]
	at := w.now.Add(-ago)
	id := at.Format("20060102-150405") + "-" + w.hex(4)
	n := 1
	for _, j := range w.jobs {
		if j.State == dash.JobQueued {
			n++
		}
	}
	// Its box, as box run names it: the repo's own for a medium run, else a throwaway.
	box := r.short
	if rn.size != "medium" || rn.gpu {
		box = r.short + "-" + w.hex(4)
	}
	j := dash.Job{
		Key: dash.JobKey(box, id, at), ID: id, Box: box, Machine: machineID, State: dash.JobQueued, StartedAt: at, QueuedAt: &at, Position: n, Why: why,
		Reason: rn.reason, Command: rn.command, Kind: dash.Classify(rn.command, rn.gpu),
		Repo: r.url, Branch: branch, Commit: w.hex(40), Agent: agentFor(r, w.rnd), Size: rn.size, GPU: rn.gpu,
	}
	w.jobs = append(w.jobs, j)
	return &w.jobs[len(w.jobs)-1]
}

// history adds finished jobs from since to now, about perDay a day, most of
// them in working hours. Boxes named in keep keep their logs.
func (w *world) history(since time.Time, perDay int) {
	w.since = since
	var out []dash.Job
	days := w.now.Sub(since).Hours() / 24
	n := int(days * float64(perDay))
	for range n {
		t := since.Add(time.Duration(w.rnd.Float64() * float64(w.now.Sub(since))))
		// Fewer at night: the laptop's owner sleeps (UTC-8 in this fiction).
		if h := (t.Hour() + 16) % 24; h < 8 && w.rnd.IntN(4) != 0 {
			continue
		}
		r := repos[w.rnd.IntN(len(repos))]
		ri := w.rnd.IntN(len(r.runs))
		rn := r.runs[ri]
		d := rn.min + time.Duration(w.rnd.Float64()*float64(rn.max-rn.min))
		end := t.Add(d)
		if end.After(w.now.Add(-time.Minute)) {
			continue
		}
		boxName := r.short
		if rn.gpu || rn.size != "medium" || w.rnd.IntN(3) == 0 {
			boxName = r.short + "-" + w.hex(4)
		}
		id := t.Format("20060102-150405") + "-" + w.hex(4)
		j := dash.Job{
			Key: dash.JobKey(boxName, id, t), ID: id, Box: boxName, Machine: machineID, State: dash.JobDone,
			StartedAt: t.UTC().Truncate(time.Second), EndedAt: ptr(end.UTC().Truncate(time.Second)),
			Reason: rn.reason, Command: rn.command, Kind: dash.Classify(rn.command, rn.gpu), Repo: r.url,
			Branch: r.branches[w.rnd.IntN(len(r.branches))], Commit: w.hex(40), Agent: agentFor(r, w.rnd),
			Size: rn.size, GPU: rn.gpu,
		}
		j.Key = dash.JobKey(boxName, id, j.StartedAt)
		j.BoxUID = w.boxUIDAt(boxName, j.StartedAt)
		// About one in six waited in the queue first, for up to 25 minutes. It is drawn from
		// the ID, not w.rnd, so the rest of each scenario stays as it was.
		hv := fnv.New32a()
		hv.Write([]byte(id))
		if v := hv.Sum32(); v%6 == 0 {
			j.QueuedAt = ptr(j.StartedAt.Add(-time.Duration(30+v/6%1470) * time.Second))
		}
		switch p := w.rnd.IntN(100); {
		case p < 78:
			j.Exit = ptr(0)
		case p < 94:
			j.Exit = ptr(1 + w.rnd.IntN(2))
		case p < 98:
			j.Exit = ptr(130)
		default:
			j.State, j.Exit = dash.JobLost, nil
		}
		j.Usage, j.Phases = usageFor(j), phasesFor(j)
		// Some jobs from before box run asked why.
		if w.rnd.IntN(25) == 0 {
			j.Reason = ""
		}
		j.Tail = tail(w.log(j, 8+w.rnd.IntN(10), false))
		out = append(out, j)
	}
	w.jobs = append(w.jobs, out...)
}

// usageFor makes up what a finished job used, from its ID, as its wait is. Most leave much of
// their box unused. A few fill it, swap, run out of memory or share it, and a short one was never
// read.
func usageFor(j dash.Job) *dash.Usage {
	took := j.EndedAt.Sub(j.StartedAt).Seconds()
	if took < 10 {
		return nil
	}
	hv := fnv.New64a()
	hv.Write([]byte("usage " + j.ID))
	rnd := rand.New(rand.NewPCG(hv.Sum64(), 0x337))
	sz := sizeOf(j.Size)
	limit := bytesOf(sz.Memory)
	read := took - 3
	top := math.Round(30 + 70*rnd.Float64())
	u := &dash.Usage{CPUs: sz.CPUs, CPUSeconds: read, CPUMaxPct: top, CPUPct: math.Round(top * (0.3 + 0.5*rnd.Float64())),
		MemLimit: limit, MemSeconds: read, MemMax: int64(float64(limit) * (0.15 + 0.7*rnd.Float64())),
		CPUWaitPct: ptr(math.Round(top / 5)), Shared: rnd.IntN(20) == 0}
	if top >= 90 {
		u.CPUHighSeconds = math.Round(read * 0.4 * rnd.Float64())
	}
	var swap int64
	if rnd.IntN(12) == 0 {
		u.MemMax = limit * 97 / 100
		u.MemHighSeconds = math.Round(read / 4)
		swap = limit / 4
		if j.Result() == dash.ResultFail {
			u.OOMKills = 1
			swap = limit
		}
	}
	u.MemAvg = u.MemMax * 7 / 10
	u.SwapMax, u.MemSwapMax = ptr(swap), ptr(u.MemMax+swap)
	return u
}

// phasesFor makes up where a finished job's time went, from its ID. A lost job has none.
func phasesFor(j dash.Job) *dash.Phases {
	if j.State == dash.JobLost {
		return nil
	}
	hv := fnv.New64a()
	hv.Write([]byte("phases " + j.ID))
	rnd := rand.New(rand.NewPCG(hv.Sum64(), 0x237))
	ms := func(least, most int64) *int64 { return ptr(least + rnd.Int64N(most-least)) }
	p := &dash.Phases{Box: "ready", BoxMs: ms(100, 900), SendMs: ms(800, 9000), LockMs: ptr(int64(2)), CheckoutMs: ms(400, 5000)}
	switch rnd.IntN(10) {
	case 0, 1:
		p.Box, p.BoxMs = "new", ms(18000, 55000)
	case 2:
		p.Box, p.BoxMs = "started", ms(5000, 12000)
	case 3, 4:
		p.Box, p.BoxMs = "reused", ms(400, 2500)
	case 5:
		p.LockMs = ms(5000, 240000)
	}
	p.CommandMs = ptr(max(0, j.EndedAt.Sub(j.StartedAt).Milliseconds()-*p.BoxMs-*p.SendMs-*p.LockMs-*p.CheckoutMs))
	return p
}

// boxTime splits each size's box-hours in h: the time its jobs ran, then what is left. Some of
// each passed while jobs were queued.
func boxTime(h dash.History, done []dash.Job, upto time.Time) map[string]dash.BoxTime {
	total, ran := map[string]float64{}, map[string]float64{}
	for _, b := range h.Buckets {
		for size, hours := range b.BoxHours.BySize {
			total[size] += hours * 3600
		}
	}
	for _, j := range done {
		if j.EndedAt != nil && !j.StartedAt.Before(h.Buckets[0].Start) && !j.StartedAt.After(upto) {
			ran[j.Size] += j.EndedAt.Sub(j.StartedAt).Seconds()
		}
	}
	out := map[string]dash.BoxTime{}
	for size, t := range total {
		on := min(ran[size], t)
		rest := t - on
		out[size] = dash.BoxTime{Working: on * 0.88, Low: on * 0.12, Idle: rest * 0.7, Frozen: rest * 0.1, Stopped: rest * 0.2,
			WhileQueued: rest * 0.08}.Round()
	}
	return out
}

// segment adds a stretch of a mode.
func (w *world) segment(from, to time.Time, m string) {
	w.segments = append(w.segments, dash.Segment{Start: from, End: to, Mode: m})
}

// days fills since..now with a working week's modes, in the fiction's local
// time (UTC-8): Full overnight, Shared by day, now and then My PC at lunch,
// and most evenings My PC.
func (w *world) days(since time.Time) {
	cur := since
	add := func(to time.Time, m string) {
		to = earlier(to, w.now)
		if !to.After(cur) {
			return
		}
		w.segment(cur, to, m)
		cur = to
	}
	mins := func(n int) time.Duration { return time.Duration(n) * time.Minute }
	for d := since.Truncate(24 * time.Hour).Add(-16 * time.Hour); d.Before(w.now); d = d.Add(24 * time.Hour) {
		add(d.Add(8*time.Hour+mins(w.rnd.IntN(40))), dash.ModeFull)
		add(d.Add(12*time.Hour), dash.ModeShared)
		if w.rnd.IntN(3) == 0 {
			add(d.Add(13*time.Hour), dash.ModeMyPC)
		}
		add(d.Add(19*time.Hour+mins(w.rnd.IntN(60))), dash.ModeShared)
		if w.rnd.IntN(3) != 0 {
			add(d.Add(21*time.Hour+mins(w.rnd.IntN(90))), dash.ModeMyPC)
		}
		add(d.Add(24*time.Hour), dash.ModeFull)
	}
	w.merge()
}

// merge joins neighbouring segments of the same mode, and ends
// the last at now.
func (w *world) merge() {
	var out []dash.Segment
	for _, s := range w.segments {
		if n := len(out); n > 0 && out[n-1].Mode == s.Mode && !out[n-1].End.Before(s.Start) {
			out[n-1].End = s.End
			continue
		}
		out = append(out, s)
	}
	w.segments = out
}

// refuse adds runs turned away in each My PC stretch.
func (w *world) refuse() {
	for _, s := range w.segments {
		if s.Mode != dash.ModeMyPC {
			continue
		}
		why := dash.RefusedMyPC
		for range int(s.End.Sub(s.Start).Hours()*1.5) + w.rnd.IntN(2) {
			w.refusals = append(w.refusals, refusal{s.Start.Add(time.Duration(w.rnd.Float64() * float64(s.End.Sub(s.Start)))), why})
		}
	}
}

func (w *world) refuseRecent(why string, n int, within time.Duration) {
	for range n {
		w.refusals = append(w.refusals, refusal{w.now.Add(-time.Duration(w.rnd.Float64() * float64(within))), why})
	}
}

// Allot works out what the boxes hold of m's caps and what fits now, as
// box status does, and sets each box's CPUs from its size.
func Allot(m *dash.Machine, boxes []dash.Box) {
	m.Allocated = dash.Resources{Disk: cacheDisk}
	gpus := 0
	for i := range boxes {
		b := &boxes[i]
		sz := sizeOf(b.Size)
		m.Allocated.CPU += sz.CPUs
		m.Allocated.Memory += b.MemLimit
		m.Allocated.Instances++
		m.Allocated.Disk += bytesOf(sz.Disk)
		if b.GPU {
			gpus++
		}
		b.CPUs = sz.CPUs
		if b.State != dash.BoxRunning {
			b.CPUPct = 0
		}
	}
	fits := func(name string) int {
		sz := sizeOf(name)
		free := dash.Resources{
			CPU: m.Caps.CPU - m.Allocated.CPU, Memory: m.Caps.Memory - m.Allocated.Memory,
			Instances: m.Caps.Instances - m.Allocated.Instances, Disk: m.Caps.Disk - m.Allocated.Disk,
		}
		n := min(free.Instances, free.CPU/sz.CPUs, int(free.Memory/bytesOf(sz.Memory)), int(free.Disk/bytesOf(sz.Disk)))
		return max(n, 0)
	}
	m.Room = dash.Room{Mini: fits("mini"), Small: fits("small"), Medium: fits("medium"), Large: fits("large")}
	m.Room.GPUAny = max(min(m.Room.Mini, mode.GPUBoxes-gpus), 0)
	m.Room.GPU = min(fits("gpu"), m.Room.GPUAny)
}

// finish works out what follows from the boxes and jobs: allocations, room,
// state's job list, the jobs page and the history.
func (w *world) finish(name, about string) Scenario {
	m := &w.machine
	w.allotOn(m)
	for i := range w.others {
		w.allotOn(&w.others[i])
	}
	var used int64
	for _, b := range w.boxes {
		if b.Machine == m.ID {
			used += b.MemUsed
		}
	}
	m.WSLMemory = max(m.WSLMemory, used+900<<20)
	if m.Host != nil {
		// Windows counts the WSL VM in its own use: the owner's apps take 11GiB beside it.
		h := *m.Host
		h.MemUsed = m.WSLMemory + 11<<30
		if m.TrayLastSeen != nil {
			h.At = *m.TrayLastSeen // the enforcer reads it with its heartbeat
		}
		m.Host = &h
	}

	var live, queue, done []dash.Job
	for _, j := range w.jobs {
		switch j.State {
		case dash.JobRunning, dash.JobPaused:
			live = append(live, j)
		case dash.JobQueued:
			queue = append(queue, j)
		default:
			done = append(done, j)
		}
	}
	var cloudDone []dash.Job
	for _, j := range w.cloudJobs {
		if j.State == dash.JobRunning {
			live = append(live, j)
		} else {
			cloudDone = append(cloudDone, j)
		}
	}
	slices.SortFunc(live, func(a, b dash.Job) int { return b.StartedAt.Compare(a.StartedAt) })
	slices.SortFunc(queue, func(a, b dash.Job) int { return a.Position - b.Position })
	live = append(live, queue...)
	slices.SortFunc(done, func(a, b dash.Job) int { return b.StartedAt.Compare(a.StartedAt) })
	// The newest finished job on a box that still exists keeps its whole log.
	for _, j := range done {
		if w.hasBox(j.Box) && w.logs[j.Key] == "" && j.State == dash.JobDone {
			log := w.log(j, 30, false)
			w.logs[j.Key] = log
			for i := range done {
				if done[i].Key == j.Key {
					done[i].Tail = tail(log)
				}
			}
		}
	}
	state := append(slices.Clone(live), done[:min(len(done), dash.FinishedInState)]...)
	state = append(state, cloudDone...)
	if state == nil {
		state = []dash.Job{}
	}
	boxes := w.boxes
	if boxes == nil {
		boxes = []dash.Box{}
	}
	if done == nil {
		done = []dash.Job{}
	}
	return Scenario{
		Name:  name,
		About: about,
		State: dash.State{Machines: append([]dash.Machine{*m}, w.others...), Boxes: boxes, Jobs: state, Cloud: w.cloud, Overflow: w.overflow, Controller: w.control, Source: w.source, Priorities: w.priorities, HostsOff: w.hostsOff, HostLimits: w.hostLimits, FleetQueue: w.fleetQueue, CloudSpend: w.cloudSpend, Asks: w.asks, Now: w.now, Updates: w.updates},
		Jobs:  dash.JobsPage{Jobs: append(slices.Clone(done), cloudDone...)}, // the charts leave the cloud's out, as boxd's do
		Day:   w.historyFor(dash.RangeDay, done),
		Week:  w.historyFor(dash.RangeWeek, done),
		Month: w.historyFor(dash.RangeMonth, done),
		Logs:  w.logs,
	}
}

// allotOn runs Allot for m with the boxes on it.
func (w *world) allotOn(m *dash.Machine) {
	var on []dash.Box
	var at []int
	for i, b := range w.boxes {
		if b.Machine == m.ID {
			on, at = append(on, b), append(at, i)
		}
	}
	Allot(m, on)
	for k, i := range at {
		w.boxes[i] = on[k]
	}
}

func (w *world) hasBox(name string) bool {
	return slices.ContainsFunc(w.boxes, func(b dash.Box) bool { return b.Name == name })
}

// historyFor is a range's history, with the totals of the span before it.
func (w *world) historyFor(rng string, done []dash.Job) dash.History {
	start, step, n, _ := dash.Window(rng, w.now)
	h := w.span(start, step, n, w.now, done)
	h.Range = rng
	h.RunTimes = dash.RunTimesOf(done, start, w.now)
	h.Phases = dash.PhaseTimesOf(done, start, w.now)
	h.SizeUse = dash.SizeUseOf(done, w.machine.Config.Sizes, start, w.now)
	h.BoxTime = boxTime(h, done, w.now)
	back := time.Duration(n) * step
	h.Previous = dash.Total(w.span(start.Add(-back), step, n, w.now.Add(-back), done).Buckets)
	h.Queued = dash.QueueTotal(h.Buckets)
	return h
}

// sampleDays is how far back the fixtures have minute samples, like a host that kept only 14 days
// of them until #337: older buckets have none.
const sampleDays = 14

// span buckets the finished jobs, box lives, refusals and samples up to upto.
func (w *world) span(start time.Time, step time.Duration, n int, upto time.Time, done []dash.Job) dash.History {
	h := dash.History{Buckets: make([]dash.Bucket, n), Segments: []dash.Segment{}}
	for i := range h.Buckets {
		h.Buckets[i] = dash.Bucket{
			Start: start.Add(time.Duration(i) * step),
			Jobs: dash.JobCounts{ByResult: map[string]int{}, ByKind: map[string]int{}, ByRepo: map[string]int{},
				ByAgent: map[string]int{}},
			BoxHours: dash.BoxHours{BySize: map[string]float64{}},
			Refusals: dash.RefusalCounts{ByWhy: map[string]int{}},
			MemCap:   w.machine.Caps.Memory,
		}
		if b := &h.Buckets[i]; !b.Start.Before(w.now.Add(-sampleDays * 24 * time.Hour).Truncate(24 * time.Hour)) {
			b.MemSamples = int(step.Minutes())
		}
	}
	at := func(t time.Time) int {
		if t.Before(start) || t.After(upto) {
			return -1
		}
		i := int(t.Sub(start) / step)
		if i >= n {
			return -1
		}
		return i
	}
	// A box lives from a minute before its job to when it ends: a throwaway
	// at once, a repo's box up to 2h later, or at its next job.
	type life struct {
		from, to time.Time
		size     string
		mem      float64
	}
	var lives []life
	byBox := map[string][]dash.Job{}
	for _, j := range done {
		byBox[j.Box] = append(byBox[j.Box], j)
	}
	for _, name := range slices.Sorted(maps.Keys(byBox)) {
		js := byBox[name]
		slices.SortFunc(js, func(a, b dash.Job) int { return a.StartedAt.Compare(b.StartedAt) })
		for i, j := range js {
			to := j.EndedAt
			if to == nil {
				to = ptr(j.StartedAt.Add(10 * time.Minute))
			}
			end := *to
			if j.Box == dash.RepoShort(j.Repo) {
				end = end.Add(2 * time.Hour)
				if i+1 < len(js) && js[i+1].StartedAt.Before(end) {
					end = js[i+1].StartedAt
				}
			}
			lives = append(lives, life{j.StartedAt.Add(-time.Minute), end, j.Size, 0.35 + 0.3*w.rnd.Float64()})
		}
	}
	for _, b := range w.boxes {
		lives = append(lives, life{b.CreatedAt, w.now, b.Size, float64(b.MemUsed) / float64(max(b.MemLimit, 1))})
	}
	for _, l := range lives {
		mem := float64(bytesOf(sizeOf(l.size).Memory)) * l.mem
		for i := range h.Buckets {
			bs := h.Buckets[i].Start
			be := bs.Add(step)
			lo, hi := later(l.from, bs), earlier(earlier(l.to, be), upto)
			if !hi.After(lo) {
				continue
			}
			share := hi.Sub(lo).Hours()
			h.Buckets[i].BoxHours.BySize[l.size] = round2(h.Buckets[i].BoxHours.BySize[l.size] + share)
			if h.Buckets[i].MemSamples > 0 {
				h.Buckets[i].MemUsed += int64(mem * share / step.Hours())
			}
		}
	}
	for _, j := range done {
		i := at(j.StartedAt)
		if i < 0 {
			continue
		}
		b := &h.Buckets[i]
		b.Jobs.ByResult[j.Result()]++
		b.Jobs.ByKind[j.Kind]++
		b.Jobs.ByRepo[dash.RepoShort(j.Repo)]++
		b.Jobs.ByAgent[j.Agent.Session]++
	}
	for _, r := range w.refusals {
		if i := at(r.at); i >= 0 {
			h.Buckets[i].Refusals.ByWhy[r.why]++
		}
	}
	// Queued jobs count when they were queued; those that started, their wait when they started.
	waits := make([][]float64, n)
	for _, j := range w.jobs {
		if j.QueuedAt == nil {
			continue
		}
		if i := at(*j.QueuedAt); i >= 0 {
			h.Buckets[i].Queued.Jobs++
		}
		if i := at(j.StartedAt); i >= 0 && j.State != dash.JobQueued {
			waits[i] = append(waits[i], j.StartedAt.Sub(*j.QueuedAt).Seconds())
		}
	}
	for i, ws := range waits {
		if len(ws) > 0 {
			h.Buckets[i].Queued.Started, h.Buckets[i].Queued.MedianWaitSeconds, h.Buckets[i].Queued.P90WaitSeconds = len(ws), dash.Median(ws), dash.P90(ws)
			h.Buckets[i].Waits = ws
		}
	}
	for _, s := range w.segments {
		if !s.End.After(start) {
			continue
		}
		s.Start = later(s.Start, start)
		h.Segments = append(h.Segments, s)
	}
	if len(h.Segments) == 0 {
		h.Segments = append(h.Segments, dash.Segment{Start: start, End: w.now, Mode: w.machine.Mode})
	}
	return h
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// tail is the last dash.TailBytes of a log, from a line's start.
func tail(log string) string {
	if len(log) <= dash.TailBytes {
		return log
	}
	t := log[len(log)-dash.TailBytes:]
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[i+1:]
	}
	return t
}

// The scenarios.

func buildEmpty(w *world) {
	w.machine.WSLMemory = 1200 << 20
	w.machine.Config = hostConfig(false) // a bare host: no GPU
	w.segment(w.now.Add(-24*time.Hour), w.now, dash.ModeShared)
}

func buildBusy(w *world) {
	w.machine.Mode = dash.ModeFull
	lb := w.box("lantern", "medium", lantern, dash.BoxRunning, false, 5*time.Hour, 23*time.Hour+40*time.Minute)
	w.load(lb, 0.71, 0.93)
	lb.Port, lb.PublicPort = 5173, 7801 // a dev server published to the tailnet (#190); before the next box moves the slice
	tb := w.box("tidepool-3c1a", "medium", tidepool, dash.BoxRunning, true, 4*time.Minute, 23*time.Hour+56*time.Minute)
	w.load(tb, 0.58, 0.81)
	ob := w.box("orbit-android", "small", orbit, dash.BoxRunning, false, 3*time.Hour, 74*time.Minute)
	w.load(ob, 0.22, 0.02)
	w.running(lb, lantern, 0, "feat/resumable-sync", 6*time.Minute+12*time.Second, dash.JobRunning)
	w.running(tb, tidepool, 0, "feat/router-cache", 3*time.Minute+40*time.Second, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 34)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-15*time.Hour), dash.ModeShared)
	w.segment(w.now.Add(-15*time.Hour), w.now.Add(-12*time.Hour), dash.ModeMyPC)
	w.segment(w.now.Add(-12*time.Hour), w.now.Add(-3*time.Hour), dash.ModeFull)
	w.segment(w.now.Add(-3*time.Hour), w.now, dash.ModeFull)
	w.merge()
	w.refuse()
}

func buildMyPC(w *world) {
	w.machine.Mode = dash.ModeMyPC
	lb := w.box("lantern", "medium", lantern, dash.BoxFrozen, false, 2*time.Hour, 23*time.Hour+10*time.Minute)
	w.load(lb, 0.66, 0)
	sb := w.box("sparrow-ml", "medium", sparrow, dash.BoxFrozen, false, 50*time.Minute, 70*time.Minute)
	w.load(sb, 0.31, 0)
	w.running(lb, lantern, 0, "fix/store-lock-order", 22*time.Minute, dash.JobPaused)
	w.history(w.now.Add(-24*time.Hour), 26)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-7*time.Hour), dash.ModeShared)
	w.segment(w.now.Add(-7*time.Hour), w.now.Add(-18*time.Minute), dash.ModeFull)
	w.segment(w.now.Add(-18*time.Minute), w.now, dash.ModeMyPC)
	w.refuse()
	w.refuseRecent(dash.RefusedMyPC, 3, 15*time.Minute)
	w.queued(lantern, 1, "fix/store-lock-order", dash.RefusedMyPC, 4*time.Minute+10*time.Second)
	w.queued(tidepool, 2, "main", dash.RefusedMyPC, 55*time.Second)
}

func buildFull(w *world) {
	w.machine.Mode = dash.ModeFull
	gb := w.box("sparrow-ml-9d04", "gpu", sparrow, dash.BoxRunning, true, 26*time.Minute, 23*time.Hour+34*time.Minute)
	w.load(gb, 0.83, 0.97)
	lb := w.box("lantern", "medium", lantern, dash.BoxRunning, false, 3*time.Hour, 23*time.Hour+50*time.Minute)
	w.load(lb, 0.64, 0.88)
	w.running(gb, sparrow, 1, "exp/lora-rank", 25*time.Minute, dash.JobRunning)
	w.running(lb, lantern, 3, "main", 9*time.Minute, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 30)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-9*time.Hour), dash.ModeShared)
	w.segment(w.now.Add(-9*time.Hour), w.now, dash.ModeFull)
	w.refuseRecent(dash.RefusedFull, 9, 3*time.Hour)
	w.refuseRecent(dash.RefusedGPUBusy, 4, 25*time.Minute)
	w.queued(tidepool, 1, "feat/router-cache", dash.RefusedFull, 16*time.Minute+20*time.Second).Holding = true
	w.queued(sparrow, 1, "fix/tokenizer-pad", dash.RefusedFull, 6*time.Minute+5*time.Second)
	w.queued(orbit, 0, "fix/sync-retry", dash.RefusedFull, 2*time.Minute+40*time.Second)
}

// versions puts boxd on release newer and the enforcer on release older, a build behind. They
// have differed for behind: boxd started then, with the enforcer already on older.
func (w *world) versions(newer, older string, behind time.Duration) (*dash.Version, *dash.Version) {
	built := w.machine.Boxd.Time.Add(-3 * time.Hour)
	since := w.now.Add(-behind) // boxd's start; the tray's key held its value already, so the same
	b := &dash.Version{Commit: w.machine.Boxd.Commit, Time: w.machine.Boxd.Time, Tag: newer, Since: &since}
	t := &dash.Version{Commit: "1378501c4d2e8f7a6b5c4d3e2f1a0b9c8d7e6f5a", Time: &built, Tag: older, Since: &since}
	return b, t
}

func buildNightly(w *world) {
	const nightly = "v0.3.2-nightly.20261128.1"
	w.machine.Boxd, w.machine.Tray = w.versions(nightly, nightly, 9*time.Hour)
	w.machine.Tray.Commit = w.machine.Boxd.Commit
	w.machine.Updates = &dash.UpdateSetting{Channel: "nightly"}
	w.updates = &dash.UpdateInfo{Latest: "v0.3.1", Nightly: nightly, CheckedAt: w.now.Add(-6 * time.Minute)}
	w.history(w.now.Add(-24*time.Hour), 6)
}

func buildTrayDown(w *world) {
	seen := w.now.Add(-14 * time.Minute)
	w.machine.TrayLastSeen = &seen
	w.machine.ModeRequested = &dash.ModeRequest{Mode: dash.ModeMyPC, At: w.now.Add(-5 * time.Minute), By: "phone"}
	// boxd has run a newer release for 3h and the tray hasn't updated to it, so the page warns.
	w.machine.Boxd, w.machine.Tray = w.versions("v0.3.0", "v0.2.0", 3*time.Hour)
	tb := w.box("tidepool", "medium", tidepool, dash.BoxRunning, false, 90*time.Minute, 23*time.Hour+30*time.Minute)
	w.load(tb, 0.49, 0.45)
	w.running(tb, tidepool, 0, "fix/hydration-flash", 2*time.Minute+5*time.Second, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 22)
	w.segment(w.now.Add(-24*time.Hour), w.now, dash.ModeShared)
}

// buildNoTray is a Linux server set up with provision/setup-host.sh: boxd isn't in WSL, so there is
// no tray, and no heartbeat, enforcer, tray build or whole-machine reading, ever (#379).
func buildNoTray(w *world) {
	w.machine.NoTray, w.machine.Name = true, "build-server"
	w.machine.TrayLastSeen, w.machine.Enforcer, w.machine.Tray, w.machine.Host = nil, "", nil, nil
	w.machine.Config = hostConfig(false)
	lb := w.box("lantern", "medium", lantern, dash.BoxRunning, false, 40*time.Minute, 23*time.Hour+20*time.Minute)
	w.load(lb, 0.62, 0.70)
	w.running(lb, lantern, 1, "main", 6*time.Minute, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 9)
	w.segment(w.now.Add(-24*time.Hour), w.now, dash.ModeShared)
}

func buildAsking(w *world) {
	buildNoTray(w)
	w.asks = []dash.Ask{
		{Code: "4821", Name: "studio-laptop", At: w.now.Add(-20 * time.Second)},
		{Code: "1377", Name: "travel-laptop", At: w.now.Add(-5 * time.Second)},
	}
}

func buildHeadless(w *world) {
	w.machine.Mode = dash.ModeFull
	// boxd updated 20 minutes ago; the enforcer's hourly check hasn't come round yet.
	w.machine.Boxd, w.machine.Tray = w.versions("v0.3.1", "v0.3.0", 20*time.Minute)
	w.machine.Enforcer = dash.EnforcerHeadless
	w.machine.ModeRequested = &dash.ModeRequest{Mode: dash.ModeShared, At: w.now.Add(-7 * time.Minute), By: "phone"}
	lb := w.box("lantern", "large", lantern, dash.BoxRunning, false, 35*time.Minute, 23*time.Hour+40*time.Minute)
	w.load(lb, 0.55, 0.96)
	w.running(lb, lantern, 3, "main", 12*time.Minute, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 18)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-9*time.Hour), dash.ModeShared)
	w.segment(w.now.Add(-9*time.Hour), w.now, dash.ModeFull)
}

func buildCloud(w *world) {
	w.machine.Mode = dash.ModeMyPC
	lb := w.box("lantern", "medium", lantern, dash.BoxFrozen, false, 2*time.Hour, 23*time.Hour+10*time.Minute)
	w.load(lb, 0.4, 0)
	w.history(w.now.Add(-24*time.Hour), 20)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-2*time.Hour), dash.ModeShared)
	w.segment(w.now.Add(-2*time.Hour), w.now, dash.ModeMyPC)
	month := w.now.Format("2006-01")
	host := func(name, mode string, running, max int, spent, live, cap, credit float64, paused bool, ago time.Duration) dash.CloudHost {
		return dash.CloudHost{
			Name: name, Kind: "modal", Mode: mode, Paused: paused, Running: running, MaxConcurrent: max, MaxTimeoutSec: 3600, KeepSec: ptr(300), SpentAdjust: &dash.SpentAdjust{},
			Budget:     &dash.CloudBudget{Month: month, SpentUSD: spent, RunningUSD: live, CapUSD: cap, CreditUSD: credit, WarnAt: 0.75},
			ReportedAt: w.now.Add(-ago), ReportedBy: "laptop",
		}
	}
	w.cloud = []dash.CloudHost{
		host("modal", "function", 1, 4, 3.12, 0.04, 25, 30, false, 40*time.Second),
		host("modal-gpu", "sandbox", 2, 2, 19.4, 0.62, 25, 0, false, 3*time.Minute),
		host("modal-spare", "function", 0, 4, 10, 0, 10, 0, false, 26*time.Minute),
		host("daytona", "sandbox", 0, 4, 1.05, 0, 25, 0, true, 2*time.Hour),
	}
	w.cloud[3].Kind = "daytona"
	w.overflow = []dash.OverflowHost{{ID: "laptop", Name: "laptop", Asleep: true, NoRoom: "2.6GiB RAM free, and a mini box needs 1GiB with 3.0GiB kept back",
		CPUPct: 18, MemFree: 26 << 30 / 10, MemTotal: 154 << 30 / 10, DiskFree: 64 << 30, ReportedAt: w.now.Add(-40 * time.Second), ReportedBy: "laptop"}}
	w.cloudJob("modal", tidepool, 0, "feat/router-cache", 3*time.Minute, 0, nil)
	w.cloudJob("modal-gpu", sparrow, 1, "exp/lora-rank", 12*time.Minute, 0, nil)
	w.cloudJob("modal-gpu", sparrow, 1, "exp/lora-rank", 5*time.Minute, 0, nil)
	w.cloudJob("modal", lantern, 0, "feat/resumable-sync", 38*time.Minute, 6*time.Minute, ptr(0))
	w.cloudJob("modal", orbit, 0, "fix/sync-retry", 95*time.Minute, 9*time.Minute, ptr(1))
	w.control = &dash.ControllerUsage{Day: w.now.Format(time.DateOnly), Requests: 2412, Limit: 100000}
	saved, off := w.now.Add(-3*time.Hour), w.now.Add(-25*time.Minute)
	w.priorities = &dash.Priorities{Hosts: map[string]int{"pc": 2, "studio": 2, "modal": -1}, By: "owner@example.com", At: &saved}
	w.hostsOff = map[string]dash.HostOff{"modal-gpu": {By: "owner@example.com", At: &off}}
	w.hostLimits = map[string]dash.HostLimits{"modal-spare": {CapUSD: ptr(20.0), By: "owner@example.com", At: &off}}
	// Two laptops use daytona: the last to report counted $1.05 of its month, the other the rest,
	// and has a job there.
	w.cloudSpend = map[string]dash.CloudSpend{}
	for _, c := range w.cloud {
		w.cloudSpend[c.Name] = dash.CloudSpend{Month: month, SpentUSD: c.Budget.SpentUSD, RunningUSD: c.Budget.RunningUSD, Running: c.Running, CapUSD: c.Budget.CapUSD, MaxConcurrent: c.MaxConcurrent}
	}
	w.cloudSpend["modal-spare"] = dash.CloudSpend{Month: month, SpentUSD: 10, CapUSD: 20, MaxConcurrent: 4}
	w.cloudSpend["daytona"] = dash.CloudSpend{Month: month, SpentUSD: 7.38, RunningUSD: 0.09, Running: 1, CapUSD: 25, MaxConcurrent: 4}
	w.fleetLine()
}

// ticket adds a run that has waited in the fleet's queue since ago, for why ("" when a place is
// kept for it on the last of hosts).
func (w *world) ticket(r *repo, size, why string, ago time.Duration, hosts ...string) *dash.Ticket {
	at := w.now.Add(-ago)
	t := dash.Ticket{Job: r.short + "." + at.Format("20060102-150405") + "-" + w.hex(4), At: at, Size: size, GPU: size == "gpu",
		Agent: agentFor(r, w.rnd), Hosts: hosts, State: "waiting", Why: why}
	t.Agent.Worktree = ""
	if why == "" {
		t.State, t.Host = "reserved", hosts[len(hosts)-1]
	} else {
		t.Position = 1
		for _, o := range w.fleetQueue {
			t.Position = max(t.Position, o.Position+1)
		}
	}
	w.fleetQueue = append(w.fleetQueue, t)
	return &w.fleetQueue[len(w.fleetQueue)-1]
}

func (w *world) fleetLine() {
	w.ticket(lantern, "medium", "", 9*time.Minute, "pc", "modal")
	w.ticket(orbit, "large", dash.RefusedFull, 7*time.Minute, "pc", "modal", "daytona")
	held := w.ticket(sparrow, "gpu", dash.RefusedGPUBusy, 4*time.Minute, "pc")
	j := w.queued(sparrow, 1, "exp/lora-rank", held.Why, 4*time.Minute) // it can only use the PC, so it waits there (#850)
	j.Ticket, j.Agent, j.Position = held.Job, held.Agent, held.Position
	w.ticket(tidepool, "small", dash.RefusedFull, 40*time.Second, "pc", "modal", "daytona")
	t := w.ticket(orbit, "medium", dash.RefusedFull, 26*time.Minute, "pc", "modal")
	t.Asleep, t.Position = true, 0
}

func buildLost(w *world) {
	ob := w.box("orbit-android", "large", orbit, dash.BoxRunning, false, 40*time.Minute, 23*time.Hour+21*time.Minute)
	w.load(ob, 0.77, 0.9)
	w.running(ob, orbit, 0, "feat/offline-queue", 11*time.Minute, dash.JobRunning)
	w.history(w.now.Add(-24*time.Hour), 20)
	// The GPU box was stopped in My PC while boxd was down; when boxd came
	// back the box had been reaped, so its job is lost.
	started := w.now.Add(-52 * time.Minute)
	id := started.Format("20060102-150405") + "-" + w.hex(4)
	rn := sparrow.runs[1]
	ended := w.now.Add(-8 * time.Minute)
	j := dash.Job{
		Key: dash.JobKey("sparrow-ml-51ee", id, started), ID: id, Box: "sparrow-ml-51ee", BoxUID: uidOf("sparrow-ml-51ee", started), Machine: machineID,
		State: dash.JobLost, StartedAt: started, EndedAt: &ended, Reason: rn.reason, Command: rn.command,
		Kind: dash.KindGPU, Repo: sparrow.url, Branch: "exp/lora-rank", Commit: w.hex(40), Agent: agents[4],
		Size: "gpu", GPU: true,
	}
	j.Tail = tail(w.log(j, 14, true))
	w.jobs = append(w.jobs, j)
	w.segment(w.now.Add(-24*time.Hour), w.now.Add(-50*time.Minute), dash.ModeShared)
	w.segment(w.now.Add(-50*time.Minute), w.now.Add(-20*time.Minute), dash.ModeMyPC)
	w.segment(w.now.Add(-20*time.Minute), w.now, dash.ModeShared)
	w.refuse()
}

func buildWeek(w *world) {
	since := w.now.Add(-7 * 24 * time.Hour)
	lb := w.box("lantern", "medium", lantern, dash.BoxRunning, false, 80*time.Minute, 23*time.Hour+48*time.Minute)
	w.load(lb, 0.62, 0.9)
	w.running(lb, lantern, 1, "feat/metrics-export", 90*time.Second, dash.JobRunning)
	w.history(since, 38)
	w.days(since)
	w.machine.Mode = w.segments[len(w.segments)-1].Mode
	w.refuse()
	w.refuseRecent(dash.RefusedFull, 6, 5*24*time.Hour)
	w.refuseRecent(dash.RefusedGPUBusy, 3, 6*24*time.Hour)
}

// buildController is the state the fleet controller serves the page on Cloudflare
// (docs/dashboard-cloud.md): the busy PC, which reported 20s ago, beside a second PC whose last
// report is 4 minutes old, so it is stale. The second PC's box and job are shown as it reported
// them.
func buildController(w *world) {
	buildBusy(w)
	w.source = dash.SourceController
	seen := w.now.Add(-20 * time.Second)
	w.machine.SeenAt = &seen

	heard := w.now.Add(-4 * time.Minute)
	tray := heard.Add(-14 * time.Second)
	built := w.now.Add(-50 * time.Hour)
	v := dash.Version{Commit: "1378501c4d2e8f7a6b5c4d3e2f1a0b9c8d7e6f5a", Time: &built}
	studio := dash.Machine{
		ID: "studio", Name: "Studio PC", Reachable: true, Mode: dash.ModeShared,
		TrayLastSeen: &tray, Enforcer: dash.EnforcerTray,
		Caps:      dash.Resources{CPU: 8, Memory: 8 << 30, Instances: 4, Disk: 100 << 30},
		WSLMemory: 4 << 30,
		Boxd:      &v, Tray: &v,
		Config: hostConfig(false),
		Host:   &dash.HostUsage{At: tray, CPUs: 16, CPUPct: 22, MemTotal: 16 << 30, MemUsed: 11 << 30},
		SeenAt: &heard, Stale: true,
	}
	b := w.box("sparrow-ml", "medium", sparrow, dash.BoxRunning, false, 70*time.Minute, 22*time.Hour+50*time.Minute)
	b.Machine = studio.ID
	w.load(b, 0.52, 0.86)
	w.running(b, sparrow, 0, "fix/tokenizer-pad", 9*time.Minute, dash.JobRunning)
	w.others = append(w.others, studio)
	w.cloud = []dash.CloudHost{{Name: "modal", Kind: "modal", Mode: "function", Running: 1, MaxConcurrent: 4,
		Budget:     &dash.CloudBudget{Month: w.now.Format("2006-01"), SpentUSD: 3.12, RunningUSD: 0.04, CapUSD: 25, CreditUSD: 30, WarnAt: 0.75},
		ReportedAt: w.now.Add(-40 * time.Second), ReportedBy: "laptop"}}
	w.cloudJob("modal", tidepool, 1, "feat/router-cache", 2*time.Minute, 0, nil)
	w.cloudJob("modal", lantern, 0, "feat/resumable-sync", 16*time.Minute, 6*time.Minute, ptr(0))
	saved := w.now.Add(-3 * time.Hour)
	w.priorities = &dash.Priorities{Hosts: map[string]int{"pc": 2, "lab-server": 1, "modal": 1}, By: "owner@example.com", At: &saved}
	w.fleetLine()
}

// Logs.

// log writes a plausible log for j of about n lines. live leaves it
// unfinished, as a running job's is.
func (w *world) log(j dash.Job, n int, live bool) string {
	var b strings.Builder
	r := dash.RepoShort(j.Repo)
	fmt.Fprintf(&b, "$ %s\n", j.Command)
	fail := j.Exit != nil && *j.Exit != 0 && *j.Exit != 130
	pkgs := []string{"internal/store", "internal/sync", "internal/api", "internal/config", "internal/metrics", "cmd/" + r, "internal/wire", "internal/cache"}
	files := []string{"src/router/cache.test.ts", "src/store/session.test.ts", "src/ui/Button.test.tsx", "src/api/client.test.ts", "src/hydrate.test.ts"}
	for i := range n {
		switch j.Kind {
		case dash.KindGoTest, dash.KindGoBuild:
			p := pkgs[i%len(pkgs)]
			if j.Kind == dash.KindGoBuild {
				fmt.Fprintf(&b, "github.com/acme/%s/%s\n", r, p)
				continue
			}
			if i%7 == 3 {
				fmt.Fprintf(&b, "?   \tgithub.com/acme/%s/%s\t[no test files]\n", r, p)
			} else {
				fmt.Fprintf(&b, "ok  \tgithub.com/acme/%s/%s\t%.3fs\n", r, p, 0.4+w.rnd.Float64()*9)
			}
		case dash.KindJSTest:
			fmt.Fprintf(&b, " ✓ %s (%d tests) %dms\n", files[i%len(files)], 3+w.rnd.IntN(30), 40+w.rnd.IntN(900))
		case dash.KindGradle:
			tasks := []string{":app:compileDebugKotlin", ":app:processDebugResources", ":core:testDebugUnitTest", ":app:testDebugUnitTest", ":sync:testDebugUnitTest"}
			fmt.Fprintf(&b, "> Task %s\n", tasks[i%len(tasks)])
		case dash.KindPyTest:
			fmt.Fprintf(&b, "tests/test_%s.py %s [%3d%%]\n", []string{"tokenizer", "data", "model", "schedule"}[i%4], strings.Repeat(".", 8+w.rnd.IntN(30)), (i+1)*100/max(n, 1))
		case dash.KindGPU:
			fmt.Fprintf(&b, "step %4d/200  loss %.4f  lr 2.0e-4  %.1f it/s  gpu mem 6.%d GiB\n", (i+1)*200/max(n*3, 1), 2.8-float64(i)*0.04+w.rnd.Float64()*0.05, 3+w.rnd.Float64(), w.rnd.IntN(9))
		default:
			fmt.Fprintf(&b, "  CC   build/%s/obj%02d.o\n", r, i)
		}
	}
	if live {
		return b.String()
	}
	switch {
	case j.State == dash.JobLost:
	case j.Exit != nil && *j.Exit == 130:
		b.WriteString("^C\nbox: cancelled\n")
	case fail && j.Kind == dash.KindGoTest:
		fmt.Fprintf(&b, "--- FAIL: TestResumeAfterPartialChunk (0.42s)\n    sync_test.go:88: got 3 chunks, want 4\nFAIL\nFAIL\tgithub.com/acme/%s/internal/sync\t2.104s\nFAIL\n", r)
	case fail && j.Kind == dash.KindJSTest:
		b.WriteString(" ✗ src/router/cache.test.ts > evicts the oldest entry\n   AssertionError: expected 3 to be 2\n Test Files  1 failed | 41 passed (42)\n")
	case fail:
		b.WriteString("error: process exited with status 1\n")
	case j.Kind == dash.KindJSTest:
		b.WriteString(" Test Files  42 passed (42)\n      Tests  611 passed (611)\n")
	case j.Kind == dash.KindGradle:
		b.WriteString("BUILD SUCCESSFUL in 7m 12s\n")
	case j.Kind == dash.KindPyTest:
		b.WriteString("======== 318 passed in 412.80s ========\n")
	}
	return b.String()
}

// For the devserver, which plays a scenario forward.

// Player makes new boxes, jobs and log lines for a scenario being played.
type Player struct{ w *world }

// NewPlayer returns a Player whose choices follow seed.
func NewPlayer(seed uint64) *Player {
	w := newWorld("player", time.Now())
	w.rnd = rand.New(rand.NewPCG(seed, 0x9a7))
	return &Player{w}
}

// Rand is the player's source of chance.
func (p *Player) Rand() *rand.Rand { return p.w.rnd }

// Start makes a job that starts now and the box it runs on: the repo's own
// box when taken says that name is free, else a throwaway.
func (p *Player) Start(now time.Time, taken func(name string) bool) (dash.Box, dash.Job) {
	w := p.w
	w.now = now.UTC().Truncate(time.Second)
	r := repos[w.rnd.IntN(len(repos))]
	ri := w.rnd.IntN(len(r.runs))
	rn := r.runs[ri]
	name := r.short
	if taken(name) || rn.size != "medium" || rn.gpu {
		name = r.short + "-" + w.hex(4)
	}
	w.boxes, w.jobs = nil, nil
	b := w.box(name, rn.size, r, dash.BoxRunning, name != r.short, 0, 24*time.Hour)
	w.load(b, 0.2+0.3*w.rnd.Float64(), 0.6+0.35*w.rnd.Float64())
	j := *w.running(b, r, ri, r.branches[w.rnd.IntN(len(r.branches))], 0, dash.JobRunning)
	return *b, j
}

// StartQueued makes the running job a queued q becomes, as boxd's starter does: a new key and
// start, the same ID, box and QueuedAt. The box is q's, made now; the devserver reuses one that
// exists instead.
func (p *Player) StartQueued(now time.Time, q dash.Job) (dash.Box, dash.Job) {
	w := p.w
	w.now = now.UTC().Truncate(time.Second)
	r := slices.IndexFunc(repos, func(r *repo) bool { return r.url == q.Repo })
	rp := repos[max(r, 0)]
	w.boxes = nil
	b := w.box(q.Box, q.Size, rp, dash.BoxRunning, q.Box != rp.short, 0, 24*time.Hour)
	w.load(b, 0.2+0.3*w.rnd.Float64(), 0.6+0.35*w.rnd.Float64())
	j := q
	j.Key, j.State, j.StartedAt, j.Position, j.Why = dash.JobKey(q.Box, q.ID, w.now), dash.JobRunning, w.now, 0, ""
	j.BoxUID = b.UID
	return *b, j
}

// Lines returns n more lines of j's log.
func (p *Player) Lines(j dash.Job, n int) string {
	full := p.w.log(j, n, true)
	return full[strings.IndexByte(full, '\n')+1:]
}

// End returns the lines a finished j's log ends with.
func (p *Player) End(j dash.Job) string {
	full := p.w.log(j, 0, false)
	return full[strings.IndexByte(full, '\n')+1:]
}

// Tail is the last dash.TailBytes of a log, from a line's start.
func Tail(log string) string { return tail(log) }
