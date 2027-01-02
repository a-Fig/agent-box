package dash

import (
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// What History says about a whole range (#337). boxd and the fixtures both build it here, from the
// jobs themselves: a percentile can't be rebuilt from each bucket's.

// RunTimes is how long some jobs took, in seconds, by nearest rank: P90 is the smallest time at
// least 90% of them took or beat. Time frozen in My PC counts; time in the queue doesn't.
type RunTimes struct {
	Jobs int     `json:"jobs"`
	Mean float64 `json:"mean"`
	Min  float64 `json:"min"`
	P1   float64 `json:"p1"` // the same as Min under P99Jobs jobs
	P10  float64 `json:"p10"`
	P25  float64 `json:"p25"`
	P50  float64 `json:"p50"`
	P75  float64 `json:"p75"`
	P90  float64 `json:"p90"`
	P99  float64 `json:"p99"` // the same as Max under P99Jobs jobs
	Max  float64 `json:"max"`
}

// P99Jobs is how many jobs a p99 (or p1) needs: with fewer it is the longest (or shortest) one,
// which the page shows as Max (or Min).
const P99Jobs = 100

// RunTimeSet splits the range's passed and failed jobs. Cancelled and lost ones didn't run to
// their own end, so they aren't in it.
type RunTimeSet struct {
	All      RunTimes            `json:"all"`
	ByResult map[string]RunTimes `json:"byResult"`
	BySize   map[string]RunTimes `json:"bySize"`
	ByRepo   map[string]RunTimes `json:"byRepo"`
	ByKind   map[string]RunTimes `json:"byKind"`
}

// PhaseTime is how long one phase of a run took over the range's passed and failed jobs that have
// Phases, in seconds to a tenth. Jobs is how many had the phase: most never queue or wait for the
// checkout. Total adds them up, so the phases' totals compare as shares of all the time.
type PhaseTime struct {
	Phase string  `json:"phase"` // one of phaseOrder
	Jobs  int     `json:"jobs"`
	P50   float64 `json:"p50"`
	P90   float64 `json:"p90"`
	Total float64 `json:"total"`
}

// phaseOrder is a run's phases as they happen. Getting a box is split by how (RunSetup.Box), as a
// new one takes far longer than one that is up.
var phaseOrder = []string{"queue", "box-new", "box-started", "box-reused", "box-ready", "send", "lock", "checkout", "command"}

// LockWaitMs is the shortest wait for the checkout that counts as one: taking a free lock takes a
// few milliseconds.
const LockWaitMs = 500

// PhaseTimesOf is the phases of the jobs that started from start to upto, in phaseOrder, without
// the phases no job had.
func PhaseTimesOf(jobs []Job, start, upto time.Time) []PhaseTime {
	secs := map[string][]float64{}
	for _, j := range finished(jobs, start, upto) {
		p := j.Phases
		if p == nil {
			continue
		}
		add := func(phase string, ms *int64) {
			if ms != nil {
				secs[phase] = append(secs[phase], float64(*ms)/1000)
			}
		}
		if j.QueuedAt != nil && !j.QueuedAt.After(j.StartedAt) {
			ms := j.StartedAt.Sub(*j.QueuedAt).Milliseconds()
			add("queue", &ms)
		}
		add("box-"+p.Box, p.BoxMs)
		add("send", p.SendMs)
		if p.LockMs != nil && *p.LockMs >= LockWaitMs {
			add("lock", p.LockMs)
		}
		add("checkout", p.CheckoutMs)
		add("command", p.CommandMs)
	}
	tenth := func(f float64) float64 { return math.Round(f*10) / 10 }
	out := []PhaseTime{}
	for _, phase := range phaseOrder {
		ds := secs[phase]
		if len(ds) == 0 {
			continue
		}
		slices.Sort(ds)
		total := 0.0
		for _, d := range ds {
			total += d
		}
		out = append(out, PhaseTime{Phase: phase, Jobs: len(ds), P50: tenth(percentile(ds, 50)), P90: tenth(percentile(ds, 90)), Total: tenth(total)})
	}
	return out
}

// CPUFullSeconds is how long in total a job is at 90% CPU or more before it counts as having
// filled its CPUs, since short bursts are normal.
const CPUFullSeconds = 30

// SizeUse is how much of a size its passed and failed jobs used. A job counts only if it had the
// box to itself and boxd read most of its run; Shared and Unread count the others. CPU and memory
// are apart, as a job can need the size for one and not the other.
type SizeUse struct {
	Size    string  `json:"size"`
	Jobs    int     `json:"jobs"`
	Shared  int     `json:"shared"`
	Unread  int     `json:"unread"`
	CPUP50  float64 `json:"cpuP50"` // of the jobs' mean CPU, in percent
	CPUP90  float64 `json:"cpuP90"`
	CPUFull int     `json:"cpuFull"` // jobs at 90% or more for CPUFullSeconds in all
	MemP50  float64 `json:"memP50"`  // of the jobs' highest RAM, in percent of the limit
	MemP90  float64 `json:"memP90"`
	MemFull int     `json:"memFull"` // jobs with any reading at 90% or more
	OOM     int     `json:"oom"`     // jobs with an out-of-memory kill
	// Smaller is the next size down, or "" for none. CPUFits is the jobs whose highest CPU would be
	// under 90% of its CPUs, and MemFits those whose RAM and swap would be under 90% of its memory,
	// of the MemKnown jobs whose swap was read.
	Smaller  string `json:"smaller"`
	CPUFits  int    `json:"cpuFits"`
	MemFits  int    `json:"memFits"`
	MemKnown int    `json:"memKnown"`
}

// BoxTime is how the boxes of a size spent their time, in seconds, from the minute samples.
type BoxTime struct {
	Working float64 `json:"working"` // a job ran, at 5% CPU or more
	Low     float64 `json:"low"`     // a job ran, under 5%
	Idle    float64 `json:"idle"`    // on, with no job
	Frozen  float64 `json:"frozen"`
	Stopped float64 `json:"stopped"` // still holds its room
	// WhileQueued is how much of Idle and Stopped passed while jobs waited in the queue.
	WhileQueued float64 `json:"whileQueued"`
}

// Add adds o to t.
func (t *BoxTime) Add(o BoxTime) {
	t.Working += o.Working
	t.Low += o.Low
	t.Idle += o.Idle
	t.Frozen += o.Frozen
	t.Stopped += o.Stopped
	t.WhileQueued += o.WhileQueued
}

// Round rounds t to whole seconds, for the API.
func (t BoxTime) Round() BoxTime {
	r := math.Round
	return BoxTime{r(t.Working), r(t.Low), r(t.Idle), r(t.Frozen), r(t.Stopped), r(t.WhileQueued)}
}

// percentile is the p-th percentile of sorted by nearest rank.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[max(int(math.Ceil(p/100*float64(len(sorted))))-1, 0)]
}

func runTimes(ds []float64) RunTimes {
	if len(ds) == 0 {
		return RunTimes{}
	}
	ds = slices.Sorted(slices.Values(ds))
	total := 0.0
	for _, d := range ds {
		total += d
	}
	r := math.Round
	return RunTimes{Jobs: len(ds), Mean: r(total / float64(len(ds))), Min: r(ds[0]), P1: r(percentile(ds, 1)), P10: r(percentile(ds, 10)),
		P25: r(percentile(ds, 25)), P50: r(percentile(ds, 50)), P75: r(percentile(ds, 75)),
		P90: r(percentile(ds, 90)), P99: r(percentile(ds, 99)), Max: r(ds[len(ds)-1])}
}

// finished is the jobs that passed or failed and started from start to upto.
func finished(jobs []Job, start, upto time.Time) []*Job {
	var out []*Job
	for i := range jobs {
		j := &jobs[i]
		r := j.Result()
		if (r == ResultPass || r == ResultFail) && j.EndedAt != nil && !j.EndedAt.Before(j.StartedAt) &&
			!j.StartedAt.Before(start) && !j.StartedAt.After(upto) {
			out = append(out, j)
		}
	}
	return out
}

// RunTimesOf is the run times of the jobs that started from start to upto.
func RunTimesOf(jobs []Job, start, upto time.Time) RunTimeSet {
	var all []float64
	by := [4]map[string][]float64{{}, {}, {}, {}}
	for _, j := range finished(jobs, start, upto) {
		d := j.EndedAt.Sub(j.StartedAt).Seconds()
		all = append(all, d)
		for i, k := range []string{j.Result(), j.Size, RepoShort(j.Repo), j.Kind} {
			by[i][k] = append(by[i][k], d)
		}
	}
	split := func(m map[string][]float64) map[string]RunTimes {
		out := map[string]RunTimes{}
		for k, ds := range m {
			out[k] = runTimes(ds)
		}
		return out
	}
	return RunTimeSet{All: runTimes(all), ByResult: split(by[0]), BySize: split(by[1]), ByRepo: split(by[2]), ByKind: split(by[3])}
}

// RepoShort is a repo's last path element without .git, as the page names it.
func RepoShort(url string) string {
	url = strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git")
	return url[strings.LastIndex(url, "/")+1:]
}

// RepoNames is the short names of jobs' repos, each once, sorted.
func RepoNames(jobs iter.Seq[*Job]) []string {
	seen := map[string]bool{}
	for j := range jobs {
		if name := RepoShort(j.Repo); name != "" {
			seen[name] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// readThrough says whether secs of readings cover a job that took took: at least 80% of it, or all
// but the first and last polls. It leaves out a job that was frozen or ran across a boxd restart,
// whose peaks may be missing.
func readThrough(secs, took float64) bool {
	return secs > 0 && (secs >= 0.8*took || took-secs <= 6)
}

// SizeUseOf is each size's use by the jobs that started from start to upto, in sizes' order, for
// the sizes that had such jobs with a Usage.
func SizeUseOf(jobs []Job, sizes []SizeSpec, start, upto time.Time) []SizeUse {
	out := []SizeUse{}
	fin := finished(jobs, start, upto)
	for i, sz := range sizes {
		u := SizeUse{Size: sz.Name}
		var smaller *SizeSpec
		if i > 0 && !sz.GPU && !sizes[i-1].GPU {
			smaller = &sizes[i-1]
			u.Smaller = smaller.Name
		}
		var cpu, mem []float64
		for _, j := range fin {
			g := j.Usage
			if j.Size != sz.Name || g == nil {
				continue
			}
			took := j.EndedAt.Sub(j.StartedAt).Seconds()
			switch {
			case g.Shared:
				u.Shared++
				continue
			case !readThrough(g.CPUSeconds, took) || !readThrough(g.MemSeconds, took) || g.MemLimit <= 0:
				u.Unread++
				continue
			}
			u.Jobs++
			cpu = append(cpu, g.CPUPct)
			mem = append(mem, float64(g.MemMax)/float64(g.MemLimit)*100)
			if g.CPUHighSeconds >= CPUFullSeconds {
				u.CPUFull++
			}
			if g.MemHighSeconds > 0 {
				u.MemFull++
			}
			if g.OOMKills > 0 {
				u.OOM++
			}
			if smaller == nil {
				continue
			}
			if sz.CPUs > 0 && g.CPUMaxPct < 90*float64(smaller.CPUs)/float64(sz.CPUs) {
				u.CPUFits++
			}
			if g.MemSwapMax != nil {
				u.MemKnown++
				if g.OOMKills == 0 && float64(*g.MemSwapMax) < 0.9*float64(smaller.Memory) {
					u.MemFits++
				}
			}
		}
		if u.Jobs+u.Shared+u.Unread == 0 {
			continue
		}
		slices.Sort(cpu)
		slices.Sort(mem)
		r := math.Round
		u.CPUP50, u.CPUP90 = r(percentile(cpu, 50)), r(percentile(cpu, 90))
		u.MemP50, u.MemP90 = r(percentile(mem, 50)), r(percentile(mem, 90))
		out = append(out, u)
	}
	return out
}
