package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/version"
)

// StatusReport says whether offloading to the PC is worth it now.
type StatusReport struct {
	Advice    string `json:"advice"`
	Available bool   `json:"available"` // box_run can start a job now
	Remote    string `json:"remote"`
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"` // why the PC can't be reached
	Mode      string `json:"mode"`            // mypc, shared, full, or "" if unknown
	Boxes     int    `json:"boxes"`
	MaxBoxes  int    `json:"maxBoxes"`  // -1: no limit
	SlotsFree int    `json:"slotsFree"` // -1: no limit
	// Replaceable is how many boxes SlotsFree counts as free: expired, throwaways whose job
	// ended, or idle repo boxes, which a launch short of room deletes first.
	Replaceable int        `json:"replaceable,omitempty"`
	Sizes       []SizeRoom `json:"sizes"`
	Room        string     `json:"room"` // like "1 large, or 2 medium, or 4 small, or 8 mini"; "none (disk: 205GiB of 210GiB allocated)"; "no limit"
	// GPU is "free", "free, at size small or smaller", "free, but no room ...", "in use: job X; 1 more fits",
	// "unavailable: ..." (My PC) or gpuNone.
	GPU     string            `json:"gpu"`
	Repo    string            `json:"repo,omitempty"`    // when run in a git repo
	RepoBox *RepoBox          `json:"repoBox,omitempty"` // the repo's own box, when it exists
	Update  string            `json:"update,omitempty"`  // a newer stable release is out than this box
	Hosts   []fleetHostStatus `json:"hosts,omitempty"`
	// Order is where the hosts' order came from, when the fleet manager's tier list set it.
	Order           *orderSource              `json:"order,omitempty"`
	LastSeen        *time.Time                `json:"lastSeen,omitempty"`
	LastState       *dash.State               `json:"lastState,omitempty"`
	LastStateStale  bool                      `json:"lastStateStale,omitempty"`
	ControllerUsage *controller.UsageResponse `json:"controllerUsage,omitempty"`
	// Notes is the default host's notes in one line, without hosts.json (#478).
	Notes string `json:"notes,omitempty"`
	now   time.Time
}

// SizeRoom is one box size and how many more fit in the project's caps.
type SizeRoom struct {
	mode.Size
	Fits   int      `json:"fits"` // more boxes of this size that fit now; -1: no limit
	limits []string // resources that prevent one more box of this size
}

// RepoBox is a repo's own box and the jobs running in it.
type RepoBox struct {
	Name    string    `json:"name"`
	Size    string    `json:"size"`
	Status  string    `json:"status"`
	Expires string    `json:"expires,omitempty"` // left out while a job protects the box
	Running []JobInfo `json:"running"`

	protected bool // a job holds it (mode.ProtectedDeadline)
}

// hostProbeOpts tunes how probeHostStatus reads one Incus host. Legacy Status
// leaves strictCaps and gpuRequest false; typed fleet probing enables
// strictCaps so failed Incus cap reads never masquerade as unlimited caps, and
// sets gpuRequest when inspecting GPU reclaimability via inspectGPUBox.
type hostProbeOpts struct {
	repoName      string
	checkOrigin   bool
	repoOriginKey string
	gpuRequest    bool
	exceptGPU     string
	strictCaps    bool
}

// hostStatusProbe holds the typed facts gathered from one Incus host so Status
// and fleet target probing share a single inspection path without parsing
// display strings.
type hostStatusProbe struct {
	report             StatusReport
	insts              []instance
	resources          map[string]projectResource // Incus allocation counters; nil when a non-strict probe cannot read them
	keptThrowaways     []instance                 // already verified idle via keptThrowawayConfig + hasEndedJob
	hasGPU             bool
	gpuHolders         []string // names of GPU boxes currently holding the GPU
	repoBox            *instance
	repoBoxThrowaway   bool
	repoBoxOtherOrigin bool
}

// Status reports the PC's state and, when dir is in a git repo, the repo's
// box and its running jobs. An unreachable PC is included in the report.
func (a *App) Status(ctx context.Context, dir string) (s StatusReport) {
	var repoName, originKey string
	if dir != "" {
		if rp, err := openRepo(ctx, a.R, dir); err == nil {
			repoName = rp.Name
			originKey = rp.OriginKey
		}
	}
	p := a.probeHostStatus(ctx, hostProbeOpts{repoName: repoName, checkOrigin: repoName != "", repoOriginKey: originKey})
	s = p.report
	s.Update = behind(a.StateDir, version.Tag)
	if !s.Reachable {
		return s
	}
	if p.hasGPU {
		s.GPU = a.gpuStatus(ctx, s, p.insts)
	} else {
		s.GPU = gpuNone
	}
	s.Advice, s.Available = advice(s, p.repoBox)
	return s
}

func (a *App) probeHostStatus(ctx context.Context, opts hostProbeOpts) hostStatusProbe {
	s := StatusReport{Remote: a.Remote, MaxBoxes: -1, SlotsFree: -1, Repo: opts.repoName}
	insts, err := a.list(ctx)
	if err != nil {
		s.Error = firstLine(err.Error())
		s.Advice = fmt.Sprintf("unavailable: can't reach %s (%s)", a.Remote, s.Error)
		return hostStatusProbe{report: s}
	}
	s.Reachable = true
	s.Boxes = len(insts)
	failCap := func(err error) hostStatusProbe {
		return hostStatusProbe{report: StatusReport{
			Remote: a.Remote, Reachable: true, Mode: s.Mode, Repo: opts.repoName,
			MaxBoxes: -1, SlotsFree: -1, Error: firstLine(err.Error()),
		}}
	}
	var repoBox *instance
	repoBoxThrowaway := false
	repoBoxOtherOrigin := false
	if opts.repoName != "" {
		repoBox = find(insts, opts.repoName)
	}
	if repoBox != nil {
		repoBoxThrowaway = repoBox.Config[throwawayKey] == "true"
		if !repoBoxThrowaway && opts.checkOrigin {
			if have := repoBox.Config[jobrun.RepoOriginKey]; have != "" && have != opts.repoOriginKey {
				repoBoxOtherOrigin = true
				repoBox = nil
			}
		}
	}
	// Each incus call is a round trip to the host, 0.4-3 s from the laptop and now and then 6 s
	// or more (2026-12-10), and a fleet probe has fleetProbeTimeout for all of them (#535). So
	// the project's config is one read, and everything that needs only the instance list runs
	// together. The idle checks and the job list, inside boxes, get less time, and a late
	// one costs only what it would have said: that box isn't counted as room, or its jobs aren't listed.
	guestCtx, cancel := context.WithTimeout(ctx, guestReadTimeout)
	defer cancel()
	var (
		cfg            map[string]string
		cfgErr, resErr error
		resources      map[string]projectResource
		ended          map[string]bool
		repoJobs       []JobInfo
		repoJobsErr    error
		wg             sync.WaitGroup
	)
	wg.Go(func() { cfg, cfgErr = a.projectConfigStrict(ctx) })
	wg.Go(func() { resources, resErr = a.projectResourcesStrict(ctx) })
	wg.Go(func() {
		now := a.Now()
		ended = a.endedJobs(guestCtx, insts, func(in instance) bool { return keptThrowawayConfig(in, now) || idleRepoConfig(in, now) })
	})
	if repoBox != nil && repoBox.Status == "Running" {
		wg.Go(func() { repoJobs, repoJobsErr = a.boxJobs(guestCtx, repoBox.Name) })
	}
	wg.Wait()
	if cfgErr != nil && opts.strictCaps {
		return failCap(cfgErr)
	}
	s.Mode = cfg[mode.ProjectModeKey]
	hasGPU := gpuAllowed(cfg)

	var gpuHolders []string
	var gpuReclaimable map[string]bool
	if hasGPU {
		if opts.gpuRequest {
			gpuReclaimable = make(map[string]bool)
			for _, in := range insts {
				if !mode.IsGPU(in.Config) {
					continue
				}
				if opts.exceptGPU != "" && in.Name == opts.exceptGPU {
					if in.Status != "Stopped" || a.beingCreated(in) {
						gpuHolders = append(gpuHolders, in.Name)
					}
					continue
				}
				switch state, _ := a.inspectGPUBox(ctx, in); state {
				case gpuBoxReclaimable:
					gpuReclaimable[in.Name] = true
				case gpuBoxBusy:
					gpuHolders = append(gpuHolders, in.Name)
				}
			}
		} else {
			gpuHolders = a.gpuHolders(insts)
		}
	}

	keptThrowaways := a.keptThrowawaysOf(insts, ended)
	idleRepos := a.idleRepoBoxesOf(insts, ended)
	kept := make(map[string]bool, len(keptThrowaways)+len(idleRepos))
	for _, in := range keptThrowaways {
		kept[in.Name] = true
	}
	for _, in := range idleRepos {
		kept[in.Name] = true
	}
	evictable := func(in instance) bool {
		return reclaimable(in, a.Now()) || kept[in.Name] || gpuReclaimable[in.Name]
	}

	if opts.strictCaps {
		if instRaw := cfg["limits.instances"]; instRaw != "" {
			n, perr := strconv.Atoi(instRaw)
			if perr != nil || n < 0 {
				return failCap(fmt.Errorf("invalid limits.instances %q", instRaw))
			}
			s.MaxBoxes = n
		}
	} else if n, err := strconv.Atoi(cfg["limits.instances"]); err == nil && n >= 0 {
		s.MaxBoxes = n
	}
	if s.MaxBoxes >= 0 {
		free := s.MaxBoxes - len(insts)
		for _, in := range insts {
			if evictable(in) {
				free++
				s.Replaceable++
			}
		}
		s.SlotsFree = max(free, 0)
	}

	now := mode.Mode(s.Mode)
	if s.Mode == "" { // no tray: the mode stays Shared
		now = mode.Shared
	}
	if opts.strictCaps {
		var cpuCap int64
		var cpuKnown bool
		if raw := cfg["limits.cpu"]; raw != "" {
			n, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil || n < 0 {
				return failCap(fmt.Errorf("invalid limits.cpu %q", raw))
			}
			cpuCap, cpuKnown = n, true
		}
		var memCap int64
		var memKnown bool
		if raw := cfg["limits.memory"]; raw != "" {
			m, ok := mode.ParseBytes(raw)
			if !ok {
				return failCap(fmt.Errorf("invalid limits.memory %q", raw))
			}
			memCap, memKnown = m, true
		}
		if resErr != nil {
			return failCap(resErr)
		}
		s.Sizes, s.Room = computeRoom(insts, enforced(cfg, now), s.MaxBoxes, cpuCap, cpuKnown, memCap, memKnown, resources, evictable)
	} else {
		s.Sizes, s.Room = roomFrom(cfg, resources, insts, now, s.MaxBoxes, evictable)
	}
	if !hasGPU {
		s.Sizes = slices.DeleteFunc(s.Sizes, func(sz SizeRoom) bool { return sz.GPU })
	}

	if repoBox != nil {
		s.RepoBox = &RepoBox{Name: repoBox.Name, Size: mode.SizeOf(repoBox.Config).Label(), Status: repoBox.Status, Expires: repoBox.Config[expiresKey], Running: []JobInfo{}}
		if mode.ProtectedDeadline(s.RepoBox.Expires) {
			s.RepoBox.Expires, s.RepoBox.protected = "", true // the year 9999: a job holds the box, and boxd sets its expiry after
		}
		if repoJobsErr != nil {
			a.warn(fmt.Sprintf("box: listing jobs in %s: %v", repoBox.Name, repoJobsErr))
		}
		for _, j := range repoJobs {
			if j.State == jobRunning || j.State == jobStarting {
				s.RepoBox.Running = append(s.RepoBox.Running, j)
			}
		}
	}
	return hostStatusProbe{
		report:             s,
		insts:              insts,
		resources:          resources,
		keptThrowaways:     keptThrowaways,
		hasGPU:             hasGPU,
		gpuHolders:         gpuHolders,
		repoBox:            repoBox,
		repoBoxThrowaway:   repoBoxThrowaway,
		repoBoxOtherOrigin: repoBoxOtherOrigin,
	}
}

// gpuHolders returns the names of GPU instances currently holding the host's
// GPU (non-stopped GPU boxes or stopped ones still within startup grace).
func (a *App) gpuHolders(insts []instance) []string {
	var holders []string
	for _, in := range insts {
		if mode.IsGPU(in.Config) && (in.Status != "Stopped" || a.beingCreated(in)) {
			holders = append(holders, in.Name)
		}
	}
	return holders
}

// gpuAllowed reads hasGPU's answer from the project's config.
func gpuAllowed(cfg map[string]string) bool {
	switch cfg[gpuKey] {
	case "block":
		return false
	case "":
		return !incusTrue(cfg["restricted"])
	}
	return true
}

// gpuNone is the GPU status of a host that can't run a GPU box (hasGPU).
const gpuNone = "none on this host"

// gpuStatus says whether a GPU box could run now.
func (a *App) gpuStatus(ctx context.Context, s StatusReport, insts []instance) string {
	if s.Mode == string(mode.MyPC) {
		return "unavailable: the PC is in My PC mode"
	}
	var holders []string
	for _, in := range insts {
		if mode.IsGPU(in.Config) && a.beingCreated(in) {
			holders = append(holders, "box "+in.Name+", starting")
		} else if mode.IsGPU(in.Config) && in.Status != "Stopped" {
			holder, _ := a.gpuHolder(ctx, in)
			holders = append(holders, holder)
		}
	}
	// The biggest size with room; the gpu size comes last.
	room, upTo := false, ""
	for _, sz := range slices.Backward(s.Sizes) {
		if sz.Fits != 0 {
			room = true
			if !sz.GPU {
				upTo = " at size " + sz.Name
				if sz.Name != mode.Sizes[0].Name {
					upTo += " or smaller"
				}
			}
			break
		}
	}
	used := "in use: " + strings.Join(holders, "; ")
	switch left := mode.GPUBoxes - len(holders); {
	case left <= 0:
		return used
	case len(holders) > 0 && room:
		return fmt.Sprintf("%s; %d more fits%s", used, left, upTo)
	case len(holders) > 0:
		return used + "; no room for another GPU box now"
	case !room:
		return "free, but no room for a GPU box now"
	}
	if upTo != "" {
		return "free," + upTo
	}
	return "free"
}

// room works out how many more boxes of each size fit, from the project's
// caps minus what existing boxes (stopped ones too) are allocated: CPUs at
// least their size's count, which the tray puts back, memory, instances, and disk as Incus counts it (root disks, volumes,
// images). A cap that can't be read doesn't limit.
//
// A launch the caps refuse deletes reclaimable boxes and tries again, so a
// size fits if it fits as things are, or once those boxes are gone. In the
// second case the memory and CPU caps are the ones the tray applies to the
// boxes left, max(the mode's budget, what they hold), since a tick can lower
// them to that between the delete and the retry.
func (a *App) room(ctx context.Context, insts []instance, now mode.Mode, maxBoxes int, evictable func(instance) bool) ([]SizeRoom, string) {
	cfg, _ := a.projectConfigStrict(ctx)
	return roomFrom(cfg, a.projectResources(ctx), insts, now, maxBoxes, evictable)
}

func roomFrom(cfg map[string]string, resources map[string]projectResource, insts []instance, now mode.Mode, maxBoxes int, evictable func(instance) bool) ([]SizeRoom, string) {
	cpuCap, cpuErr := strconv.ParseInt(cfg["limits.cpu"], 10, 64)
	memCap, memKnown := mode.ParseBytes(cfg["limits.memory"])
	return computeRoom(insts, enforced(cfg, now), maxBoxes, cpuCap, cpuErr == nil && cpuCap >= 0, memCap, memKnown, resources, evictable)
}

// enforced is the mode whose budgets a tray or headless enforcer applies to the project's caps,
// or "" on a host with none (a server, guest or overflow host), whose caps stay as set.
func enforced(cfg map[string]string, now mode.Mode) mode.Mode {
	if cfg[mode.ProjectEnforcerKey] == "" {
		return ""
	}
	return now
}

// now is the enforced mode (enforced), "" when nothing lowers the caps as boxes go.
func computeRoom(insts []instance, now mode.Mode, maxBoxes int, cpuCap int64, cpuKnown bool, memCap int64, memKnown bool, resources map[string]projectResource, evictable func(instance) bool) ([]SizeRoom, string) {
	instCap := int64(maxBoxes)
	// held is what existing boxes allocate; evict is the reclaimable part.
	type alloc struct{ n, cpus, mem, disk, gpus int64 }
	var held, evict alloc
	for _, in := range insts {
		sz := mode.SizeOf(in.Config)
		var gpu int64
		if sz.GPU && in.Status != "Stopped" {
			gpu = 1
		}
		cfg := in.ExpandedConfig
		if cfg == nil {
			cfg = in.Config
		}
		cpu, _ := strconv.ParseInt(cfg["limits.cpu"], 10, 64)
		m, ok := mode.ParseBytes(cfg["limits.memory"])
		if !ok {
			m, _ = mode.ParseBytes(sz.Memory)
		}
		d, _ := mode.ParseBytes(sz.Disk)
		one := alloc{1, max(int64(sz.CPUs), cpu), m, d, gpu}
		held = alloc{held.n + one.n, held.cpus + one.cpus, held.mem + one.mem, held.disk + one.disk, held.gpus + one.gpus}
		if evictable(in) {
			evict = alloc{evict.n + one.n, evict.cpus + one.cpus, evict.mem + one.mem, evict.disk + one.disk, evict.gpus + one.gpus}
		}
	}
	diskFree, diskKnown := resources["disk"].remaining()
	containersFree, containersKnown := resources["containers"].remaining()
	evictMemCap, evictCPUCap := memCap, cpuCap
	if b, ok := mode.ParseBytes(mode.MemoryBudgets[now]); ok && evict.n > 0 {
		evictMemCap = min(memCap, max(b, held.mem-evict.mem))
	}
	if b, ok := mode.CPUBudgets[now]; ok && evict.n > 0 {
		evictCPUCap = min(cpuCap, max(int64(b), held.cpus-evict.cpus))
	}

	sizes := make([]SizeRoom, len(mode.Sizes))
	limited := false
	var fullCaps []string
	for i, sz := range mode.Sizes {
		szMem, _ := mode.ParseBytes(sz.Memory)
		szDisk, _ := mode.ParseBytes(sz.Disk)
		// fitsWith is how many fit once the boxes in gone are deleted, under
		// memory cap mc and CPU cap cc; -1 when no cap limits. full collects the caps that
		// still leave no room for one, each with what is held now.
		var full, limits []string
		fitsWith := func(gone alloc, mc, cc int64) int64 {
			fits := int64(-1)
			full = nil
			limits = nil
			limit := func(free, each int64, resource, name string) {
				n := max(free, 0) / each
				if fits < 0 || n < fits {
					fits = n
				}
				if n == 0 {
					full = append(full, name)
					limits = append(limits, resource)
				}
			}
			if instCap >= 0 {
				limit(instCap-held.n+gone.n, 1, "instances", fmt.Sprintf("box slots: %d of %d", held.n, instCap))
			}
			if containersKnown {
				limit(containersFree+gone.n, 1, "containers", "containers")
			}
			if cpuKnown {
				limit(cc-held.cpus+gone.cpus, int64(sz.CPUs), "cpu", fmt.Sprintf("CPUs: %d of %d reserved", held.cpus, cpuCap))
			}
			if memKnown {
				limit(mc-held.mem+gone.mem, szMem, "memory", fmt.Sprintf("memory: %s of %s allocated", gib(held.mem), gib(memCap)))
			}
			if diskKnown {
				d := resources["disk"]
				limit(diskFree+gone.disk, szDisk, "disk", fmt.Sprintf("disk: %s of %s allocated", gib(*d.Usage), gib(*d.Limit)))
			}
			if sz.GPU {
				limit(mode.GPUBoxes-held.gpus+gone.gpus, 1, "gpu", "the GPU")
			}
			return fits
		}
		fits := fitsWith(alloc{}, memCap, cpuCap)
		if evict.n > 0 { // a launch deletes these first: name only the caps it would still hit
			if f := fitsWith(evict, evictMemCap, evictCPUCap); f > fits || f < 0 {
				fits = f
			}
		}
		sizes[i] = SizeRoom{Size: sz, Fits: int(fits)}
		if fits == 0 {
			sizes[i].limits = limits
		}
		limited = limited || (fits >= 0 && !sz.GPU)
		if i == 0 { // the smallest size: what leaves no room at all (#92)
			fullCaps = full
		}
	}
	var parts []string
	for i := len(sizes) - 1; i >= 0; i-- { // largest first
		if sizes[i].Fits > 0 && !sizes[i].GPU { // the gpu line covers the GPU
			parts = append(parts, fmt.Sprintf("%d %s", sizes[i].Fits, sizes[i].Name))
		}
	}
	switch {
	case !limited:
		return sizes, "no limit"
	case len(parts) == 0: // some cap gave the smallest size 0, so fullCaps names it
		return sizes, "none (" + strings.Join(fullCaps, "; ") + ")"
	}
	return sizes, strings.Join(parts, ", or ")
}

type projectResource struct{ Limit, Usage *int64 }

func (r projectResource) remaining() (int64, bool) {
	if r.Limit == nil || r.Usage == nil || *r.Limit < 0 || *r.Usage < 0 {
		return 0, false
	}
	return *r.Limit - *r.Usage, true
}

// projectResourcesStrict reads Incus's allocation counters and distinguishes a
// command or decode failure from a project with no resource limits.
func (a *App) projectResourcesStrict(ctx context.Context) (map[string]projectResource, error) {
	out, err := a.incusOK(ctx, "project", "info", a.target(a.Project), "--format", "json")
	if err != nil {
		return nil, err
	}
	var st struct {
		Resources map[string]projectResource `json:"resources"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return nil, fmt.Errorf("incus project info: %w", err)
	}
	return st.Resources, nil
}

// projectResources reads Incus's allocation counters, when available.
func (a *App) projectResources(ctx context.Context) map[string]projectResource {
	r, _ := a.projectResourcesStrict(ctx)
	return r
}

// sizeText is "medium: 4 CPUs/4GiB" for a size.
func sizeText(s StatusReport, name string) string {
	for _, sz := range s.Sizes {
		if sz.Name == name {
			return fmt.Sprintf("%s: %s/%s", sz.Name, plural(sz.CPUs, "CPU"), sz.Memory)
		}
	}
	return mode.SizeText(name)
}

// waitsAdvice ends a status that says a run can't start now but would queue:
// box run and a pushed box_run wait in the PC's queue (#93); box_run without
// push still gets 75.
const waitsAdvice = ": box run, or box_run with push, would wait in the PC's queue"

func advice(s StatusReport, repoBox *instance) (string, bool) {
	switch {
	case s.Mode == string(mode.MyPC):
		if s.GPU == gpuNone {
			return "unavailable: PC is in My PC mode" + waitsAdvice, false
		}
		return "unavailable: PC is in My PC mode" + waitsAdvice + " (a GPU run doesn't wait)", false
	case repoBox != nil && repoBox.Status == "Frozen":
		return fmt.Sprintf("unavailable: this repo's box %s is frozen", repoBox.Name), false
	case repoBox != nil && repoBox.Config[throwawayKey] != "true":
		busy := ""
		if n := len(s.RepoBox.Running); n > 0 {
			busy = fmt.Sprintf(", %d job(s) running there (runs take turns)", n)
		}
		more := "; room for " + s.Room + " more"
		switch {
		case noRoom(s.Room):
			more = "; no room for more boxes" + strings.TrimPrefix(s.Room, "none")
		case s.Room == "no limit":
			more = ""
		}
		return fmt.Sprintf("available: this repo's box %s (%s) is %s%s%s", repoBox.Name, sizeText(s, s.RepoBox.Size), strings.ToLower(repoBox.Status), busy, more) + modeNote(s), true
	case s.SlotsFree == 0:
		return fmt.Sprintf("busy: all %d box slots are taken", s.MaxBoxes) + waitsAdvice, false
	case noRoom(s.Room):
		return "busy: no room for another box " + strings.TrimPrefix(s.Room, "none ") + waitsAdvice, false
	case s.Room == "no limit":
		return "available: " + sizeText(s, mode.DefaultSize) + modeNote(s), true
	}
	return "available: room for " + s.Room + modeNote(s), true
}

// gib writes n in GiB to a tenth: Incus's disk usage is rarely whole GiB.
func gib(n int64) string {
	return strings.TrimSuffix(strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64), ".0") + "GiB"
}

// noRoom is a Room that fits no box: "none (<the full caps>)".
func noRoom(room string) bool { return strings.HasPrefix(room, "none (") }

func modeNote(s StatusReport) string {
	if s.Mode == "" {
		return " (mode unknown: the tray hasn't set it)"
	}
	return ""
}

// projectKeyStrict reads one key of the box project's config, returning "" with
// a nil error when unset and a non-nil error when the Incus call fails.
func (a *App) projectKeyStrict(ctx context.Context, key string) (string, error) {
	out, err := a.incusOK(ctx, "project", "get", a.target(a.Project), key)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// projectConfigStrict reads the box project's whole config in one incus call, an empty map
// for no keys, and an error when the call fails or the project isn't listed.
func (a *App) projectConfigStrict(ctx context.Context) (map[string]string, error) {
	out, err := a.incusOK(ctx, "project", "list", a.Remote+":", "--format", "json")
	if err != nil {
		return nil, err
	}
	var ps []struct {
		Name   string            `json:"name"`
		Config map[string]string `json:"config"`
	}
	if err := json.Unmarshal([]byte(out), &ps); err != nil {
		return nil, fmt.Errorf("incus project list: %w", err)
	}
	for _, p := range ps {
		if p.Name == a.Project {
			if p.Config == nil {
				p.Config = map[string]string{}
			}
			return p.Config, nil
		}
	}
	return nil, fmt.Errorf("incus project list: no project %s on %s", a.Project, a.Remote)
}

// projectKey reads one key of the box project's config; "" if unset or unreadable.
func (a *App) projectKey(ctx context.Context, key string) string {
	v, _ := a.projectKeyStrict(ctx, key)
	return v
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

// writeStatus prints a report: the advice first, then the details.
func writeStatus(w io.Writer, s StatusReport) {
	if len(s.Hosts) > 0 {
		writeFleet(w, s.Hosts)
		writeOrder(w, s.Order)
		fmt.Fprintf(w, "selected host %s: ", s.Remote)
	}
	fmt.Fprintln(w, s.Advice)
	if !s.Reachable && s.LastSeen != nil && s.LastState != nil && len(s.Hosts) == 0 {
		fmt.Fprintf(w, "%s: %s\n", s.Remote, formatControllerCachedSummary(*s.LastSeen, s.LastStateStale, *s.LastState, s.now))
	}
	if s.Notes != "" && len(s.Hosts) == 0 {
		fmt.Fprintln(w, "notes: "+s.Notes)
	}
	if s.Update != "" {
		fmt.Fprintln(w, s.Update)
	}
	if !s.Reachable || s.Error != "" {
		if s.ControllerUsage != nil {
			fmt.Fprintln(w, formatControllerUsage(*s.ControllerUsage))
		}
		return
	}
	m := s.Mode
	if m == "" {
		m = "unknown"
	}
	fmt.Fprintf(w, "mode: %s\n", m)
	if s.MaxBoxes >= 0 {
		free := fmt.Sprintf("%d free", s.SlotsFree)
		if s.Replaceable > 0 { // "4 of 10 (8 free)" read as a bug (#82)
			free += fmt.Sprintf(", %d of them taken by finished throwaways, idle repo boxes or expired boxes a launch replaces", s.Replaceable)
		}
		fmt.Fprintf(w, "boxes: %d of %d (%s)\n", s.Boxes, s.MaxBoxes, free)
	} else {
		fmt.Fprintf(w, "boxes: %d\n", s.Boxes)
	}
	fmt.Fprintf(w, "room for: %s\n", s.Room)
	var sizes []string
	for _, sz := range s.Sizes {
		if !sz.GPU { // the gpu line covers it
			sizes = append(sizes, fmt.Sprintf("%s %s/%s/%s disk", sz.Name, plural(sz.CPUs, "CPU"), sz.Memory, sz.Disk))
		}
	}
	fmt.Fprintf(w, "sizes: %s (default %s)\n", strings.Join(sizes, ", "), mode.DefaultSize)
	fmt.Fprintf(w, "gpu: %s\n", s.GPU)
	switch {
	case s.RepoBox != nil:
		expires := "expires " + s.RepoBox.Expires
		if s.RepoBox.protected {
			expires = "job protected" // as box ls says it
		} else if s.RepoBox.Expires == "" {
			expires = "no expiry"
		}
		fmt.Fprintf(w, "repo box: %s, %s, %s, %s\n", s.RepoBox.Name, mode.SizeText(s.RepoBox.Size), s.RepoBox.Status, expires)
		for _, j := range s.RepoBox.Running {
			fmt.Fprintf(w, "  %s %s since %s\n", j.Job, j.State, j.Started.Format("2006-01-02 15:04:05Z"))
		}
	case s.Repo != "":
		fmt.Fprintf(w, "repo box: %s (not created yet)\n", s.Repo)
	}
	if s.ControllerUsage != nil {
		fmt.Fprintln(w, formatControllerUsage(*s.ControllerUsage))
	}
}
