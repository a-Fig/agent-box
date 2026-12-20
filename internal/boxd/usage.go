package boxd

import (
	"bytes"
	"context"
	"math"
	"strconv"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// What boxes and jobs use (#337, #177), added up from the polls. CPU time is Incus's. The rest is
// the box's own cgroup files, which the scan reads: Incus's memory figure includes the file cache,
// and cpu.stat never shows throttling, since limits.cpu pins a box to cores and sets no quota
// (both tried 2026-11-29).

const (
	highPct = 90 // at or above this much of its limit, a box counts as full
	lowPct  = 5  // under this much CPU, a running job counts as barely using its box
	// maxUseGap is the longest time between two readings that counts: over a longer one (boxd
	// restarted, the PC slept) nothing says what the box did.
	maxUseGap = time.Minute
	// lastReadTimeout bounds the reading EndJob takes; box waits 2s for its answer.
	lastReadTimeout = time.Second
)

// counters is one reading of a box's cgroup. The waits are the total microseconds some task
// stalled for a core or for memory, or -1 on a kernel without pressure figures.
type counters struct {
	mem              int64 // RAM without the file cache (but with tmpfs) or reclaimable kernel memory
	swap             int64 // without pages that are in RAM too, so mem+swap counts each once; -1 when unknown
	cpuWait, memWait int64
	oom              int64 // out-of-memory kills since the box started
}

// usageScript prints the line parseCounters reads, "U <current> <file> <shmem>
// <slab_reclaimable> <swap> <swapcached> <cpu wait> <memory wait> <oom kills>", with bash's
// own reads, so a poll starts no extra processes in the box.
const usageScript = `( cd /sys/fs/cgroup 2>/dev/null || exit 0
cur= file= shmem= slab= swap=-1 sc=-1 cw=-1 mw=-1 oom=
read -r cur < memory.current
read -r swap < memory.swap.current
while read -r k v; do case $k in file) file=$v;; shmem) shmem=$v;; slab_reclaimable) slab=$v;; swapcached) sc=$v;; esac; done < memory.stat
while read -r k v; do [ "$k" = oom_kill ] && oom=$v; done < memory.events
while read -r k a b c t; do [ "$k" = some ] && cw=${t#total=}; done < cpu.pressure
while read -r k a b c t; do [ "$k" = some ] && mw=${t#total=}; done < memory.pressure
echo "U $cur $file $shmem $slab $swap $sc $cw $mw $oom" ) 2>/dev/null
`

// parseCounters finds usageScript's line in a scan's output. ok is false when it is missing or
// incomplete.
func parseCounters(out []byte) (c counters, ok bool) {
	for line := range bytes.SplitSeq(out, []byte{'\n'}) {
		if len(line) < 3 || line[0] != 'U' || line[1] != ' ' {
			continue
		}
		f := bytes.Fields(line)
		if len(f) != 10 {
			continue
		}
		var n [9]int64
		for i := range n {
			v, err := strconv.ParseInt(string(f[i+1]), 10, 64)
			if err != nil {
				return counters{}, false
			}
			n[i] = v
		}
		swap := int64(-1)
		if n[4] >= 0 && n[5] >= 0 {
			swap = max(n[4]-n[5], 0)
		}
		return counters{mem: max(n[0]-n[1]+n[2]-n[3], 0), swap: swap, cpuWait: n[6], memWait: n[7], oom: n[8]}, true
	}
	return counters{}, false
}

// oomCount follows the kernel's running count of out-of-memory kills. It keeps the last good
// reading, so a failed scan, a freeze or a long gap doesn't lose a kill.
type oomCount struct {
	n  int64
	ok bool
}

// since is the kills since the last good reading. The first reading, or one after a restart set
// the count back, only says where to count from.
func (o *oomCount) since(c *counters) int64 {
	if c == nil {
		return 0
	}
	d := c.oom - o.n
	if !o.ok || d < 0 {
		d = 0
	}
	o.n, o.ok = c.oom, true
	return d
}

// useMark is a box's last reading.
type useMark struct {
	at     time.Time
	uid    string
	status string
	cpu    int64 // nanoseconds
	c      *counters
	oom    oomCount
}

// useAgg adds up readings, each weighted by the time since the one before it.
type useAgg struct {
	cpuSecs, cpuSum, cpuMax, cpuHigh float64
	memSecs, memSum, memHigh         float64
	memMax, memLimit                 int64
	cpus                             int
	cpuWaitSecs, cpuWait             float64
	memWaitSecs, memWait             float64
	swapSecs, swapSum                float64
	swapMax, memSwapMax              int64
	oom                              int64
	oomSeen                          oomCount // a job's: where its kills are counted from
	shared                           bool
}

func (a *useAgg) result() *dash.Usage {
	if a == nil || (a.cpuSecs == 0 && a.memSecs == 0 && a.oom == 0) {
		return nil
	}
	u := &dash.Usage{CPUs: a.cpus, CPUSeconds: round2(a.cpuSecs), CPUMaxPct: round2(a.cpuMax),
		CPUHighSeconds: round2(a.cpuHigh), MemLimit: a.memLimit, MemSeconds: round2(a.memSecs), MemMax: a.memMax,
		MemHighSeconds: round2(a.memHigh), OOMKills: a.oom, Shared: a.shared}
	if a.cpuSecs > 0 {
		u.CPUPct = round2(a.cpuSum / a.cpuSecs)
	}
	if a.memSecs > 0 {
		u.MemAvg = int64(a.memSum / a.memSecs)
	}
	if a.swapSecs > 0 {
		avg, most, both := int64(a.swapSum/a.swapSecs), a.swapMax, a.memSwapMax
		u.SwapAvg, u.SwapMax, u.MemSwapMax = &avg, &most, &both
	}
	wait := func(stalled, secs float64) *float64 {
		if secs == 0 {
			return nil
		}
		p := round2(min(stalled/secs*100, 100))
		return &p
	}
	u.CPUWaitPct, u.MemWaitPct = wait(a.cpuWait, a.cpuWaitSecs), wait(a.memWait, a.memWaitSecs)
	return u
}

// boxUse is a box's line in the samples files (kind "use"): what it used since its last line, and
// how many of those seconds it spent in each state. They add up to less than a minute when the box
// is new or a gap was too long to count.
type boxUse struct {
	Box     string      `json:"box"`
	UID     string      `json:"uid"`
	Size    string      `json:"size"`
	Working float64     `json:"working,omitempty"` // a job ran, using lowPct CPU or more
	Low     float64     `json:"low,omitempty"`     // a job ran, using less
	Idle    float64     `json:"idle,omitempty"`    // on, with no job
	Frozen  float64     `json:"frozen,omitempty"`
	Stopped float64     `json:"stopped,omitempty"` // still holds its room
	Usage   *dash.Usage `json:"usage,omitempty"`   // null while it isn't running
}

// boxAgg is a box's line as it adds up.
type boxAgg struct {
	boxUse
	agg useAgg
}

// track adds what in did since its last reading to its box's line and to the jobs that were live
// on it. It runs before the scan's results are applied, so a job that has just ended gets its last
// readings. A job that starts and ends between two polls gets none. With w.mu held.
func (w *Watcher) track(now time.Time, in Instance, c *counters) {
	uid := boxUID(in)
	prev, ok := w.useMarks[in.Name]
	same := ok && prev.uid == uid
	if same && !now.After(prev.at) {
		return // an older poll finishing after EndJob's reading
	}
	mark := useMark{at: now, uid: uid, status: in.Status, c: c}
	if in.State != nil {
		mark.cpu = in.State.CPU.Usage
	}
	if same {
		mark.oom = prev.oom
	}
	kills := mark.oom.since(c)
	w.useMarks[in.Name] = mark
	if !same {
		return
	}
	line := func() *boxAgg {
		b := w.boxAggs[uid]
		if b == nil {
			b = &boxAgg{boxUse: boxUse{Box: in.Name, UID: uid}}
			w.boxAggs[uid] = b
		}
		b.Size = mode.SizeOf(in.Config).Name
		return b
	}
	if kills > 0 {
		line().agg.oom += kills
	}
	var jobs []*useAgg
	for key, j := range w.live {
		if j.Box != in.Name || !ranOnInstance(*j, in) {
			continue
		}
		a := w.jobAggs[key]
		if a == nil {
			a = &useAgg{}
			// The last poll's scan found the job, so its count is where the job's starts. Without
			// one, the job's first good reading is, so it isn't given earlier kills.
			a.oomSeen.since(prev.c)
			w.jobAggs[key] = a
		}
		a.oom += a.oomSeen.since(c)
		jobs = append(jobs, a)
	}
	for _, a := range jobs {
		a.shared = a.shared || len(jobs) > 1
	}
	// Kills are a running count, so they are taken above. What follows needs a known stretch of time.
	if prev.status != in.Status || now.Sub(prev.at) > maxUseGap {
		return
	}
	secs := now.Sub(prev.at).Seconds()
	b := line()
	switch in.Status {
	case "Frozen":
		b.Frozen += secs
		return
	case "Stopped":
		b.Stopped += secs
		return
	case "Running":
	default:
		return
	}

	cfg := in.ExpandedConfig
	if cfg == nil {
		cfg = in.Config
	}
	cpus, _ := strconv.Atoi(cfg["limits.cpu"])
	limit, _ := mode.ParseBytes(cfg["limits.memory"])
	pct := -1.0 // unknown
	if d := mark.cpu - prev.cpu; in.State != nil && cpus > 0 && prev.cpu > 0 && d >= 0 {
		pct = min(float64(d)/1e9/secs/float64(cpus)*100, 100)
	}
	add := func(a *useAgg) {
		if pct >= 0 {
			a.cpus = max(a.cpus, cpus)
			a.cpuSecs += secs
			a.cpuSum += pct * secs
			if secs >= 1 { // just after a poll, EndJob's reading is mostly timing noise
				a.cpuMax = math.Max(a.cpuMax, pct)
			}
			if pct >= highPct {
				a.cpuHigh += secs
			}
		}
		if c == nil {
			return
		}
		a.memLimit = max(a.memLimit, limit)
		a.memSecs += secs
		a.memSum += float64(c.mem) * secs
		a.memMax = max(a.memMax, c.mem)
		if limit > 0 && float64(c.mem) >= highPct/100.0*float64(limit) {
			a.memHigh += secs
		}
		if c.swap >= 0 {
			a.swapSecs += secs
			a.swapSum += float64(c.swap) * secs
			a.swapMax = max(a.swapMax, c.swap)
			a.memSwapMax = max(a.memSwapMax, c.mem+c.swap)
		}
		if prev.c == nil {
			return
		}
		if d := c.cpuWait - prev.c.cpuWait; prev.c.cpuWait >= 0 && d >= 0 {
			a.cpuWaitSecs += secs
			a.cpuWait += float64(d) / 1e6
		}
		if d := c.memWait - prev.c.memWait; prev.c.memWait >= 0 && d >= 0 {
			a.memWaitSecs += secs
			a.memWait += float64(d) / 1e6
		}
	}
	add(&b.agg)

	for _, a := range jobs {
		add(a)
	}
	switch {
	case len(jobs) == 0:
		b.Idle += secs
	case pct >= 0 && pct < lowPct:
		b.Low += secs
	default:
		b.Working += secs
	}
}

// useSamples is each box's line since the last call, a box deleted since then included, and starts
// the next ones. With w.mu held.
func (w *Watcher) useSamples(now time.Time) []sample {
	var out []sample
	for _, b := range w.boxAggs {
		u := b.boxUse
		u.Working, u.Low, u.Idle = round2(u.Working), round2(u.Low), round2(u.Idle)
		u.Frozen, u.Stopped = round2(u.Frozen), round2(u.Stopped)
		u.Usage = b.agg.result()
		out = append(out, sample{At: now, Kind: "use", Use: &u})
	}
	clear(w.boxAggs)
	return out
}

const usageOnlyScript = "# boxd scan usage\n" + usageScript

// lastReading reads box once more as box reports that its job ended. Otherwise whatever happened
// since the last poll, such as the out-of-memory kill that ended the job, would be missed. It is a
// best effort: the job's end is recorded either way.
func (w *Watcher) lastReading(ctx context.Context, b dash.JobEndedBody) {
	w.mu.Lock()
	w.init()
	live := false
	for _, j := range w.live {
		live = live || (j.Box == b.Box && j.ID == b.ID)
	}
	w.mu.Unlock()
	if !live {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lastReadTimeout)
	defer cancel()
	now := w.Now().UTC()
	in, found, err := getInstance(ctx, w.Incus, b.Box)
	if err != nil || !found || in.Status != "Running" {
		return
	}
	var cp *counters
	if out, err := w.Incus.Exec(ctx, in.Name, usageOnlyScript); err == nil {
		if c, ok := parseCounters(out); ok {
			cp = &c
		}
	}
	// Verify the box wasn't replaced while usageOnlyScript ran.
	if after, found, err := getInstance(ctx, w.Incus, b.Box); err != nil || (found && boxUID(after) != boxUID(in)) {
		return
	}
	w.mu.Lock()
	w.track(now, in, cp)
	w.mu.Unlock()
}
