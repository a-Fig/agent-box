package dash

import (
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
	slices.Sort(ds)
	total := 0.0
	for _, d := range ds {
		total += d
	}
	r := math.Round
	return RunTimes{Jobs: len(ds), Mean: r(total / float64(len(ds))), Min: r(ds[0]), P1: r(percentile(ds, 1)), P10: r(percentile(ds, 10)),
		P25: r(percentile(ds, 25)), P50: r(percentile(ds, 50)), P75: r(percentile(ds, 75)),
		P90: r(percentile(ds, 90)), P99: r(percentile(ds, 99)), Max: r(ds[len(ds)-1])}
}

// isFinishedInRange reports whether j passed or failed and started from start to upto.
func isFinishedInRange(j *Job, start, upto time.Time) (string, bool) {
	r := j.Result()
	if (r == ResultPass || r == ResultFail) && j.EndedAt != nil && !j.EndedAt.Before(j.StartedAt) &&
		!j.StartedAt.Before(start) && !j.StartedAt.After(upto) {
		return r, true
	}
	return "", false
}

// RunTimesOf is the run times of the jobs that started from start to upto.
func RunTimesOf(jobs []Job, start, upto time.Time) RunTimeSet {
	all := make([]float64, 0, len(jobs))
	byResult := make(map[string][]float64, 2)
	bySize := make(map[string][]float64, 4)
	byRepo := make(map[string][]float64)
	byKind := make(map[string][]float64)
	for i := range jobs {
		j := &jobs[i]
		r, ok := isFinishedInRange(j, start, upto)
		if !ok {
			continue
		}
		d := j.EndedAt.Sub(j.StartedAt).Seconds()
		all = append(all, d)
		byResult[r] = append(byResult[r], d)
		bySize[j.Size] = append(bySize[j.Size], d)
		repo := RepoShort(j.Repo)
		byRepo[repo] = append(byRepo[repo], d)
		byKind[j.Kind] = append(byKind[j.Kind], d)
	}
	split := func(m map[string][]float64) map[string]RunTimes {
		out := make(map[string]RunTimes, len(m))
		for k, ds := range m {
			out[k] = runTimes(ds)
		}
		return out
	}
	return RunTimeSet{All: runTimes(all), ByResult: split(byResult), BySize: split(bySize), ByRepo: split(byRepo), ByKind: split(byKind)}
}

// RepoShort is a repo's last path element without .git, as the page names it.
func RepoShort(url string) string {
	url = strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git")
	return url[strings.LastIndex(url, "/")+1:]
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
	if len(sizes) == 0 {
		return out
	}
	type sizeAcc struct {
		u       SizeUse
		sz      SizeSpec
		smaller *SizeSpec
		cpu     []float64
		mem     []float64
	}
	accs := make([]sizeAcc, len(sizes))
	byName := make(map[string]int, len(sizes))
	for i, sz := range sizes {
		accs[i].u.Size = sz.Name
		accs[i].sz = sz
		if i > 0 && !sz.GPU && !sizes[i-1].GPU {
			accs[i].smaller = &sizes[i-1]
			accs[i].u.Smaller = sizes[i-1].Name
		}
		byName[sz.Name] = i
	}
	for i := range jobs {
		j := &jobs[i]
		g := j.Usage
		if g == nil {
			continue
		}
		idx, ok := byName[j.Size]
		if !ok {
			continue
		}
		if _, ok := isFinishedInRange(j, start, upto); !ok {
			continue
		}
		acc := &accs[idx]
		took := j.EndedAt.Sub(j.StartedAt).Seconds()
		switch {
		case g.Shared:
			acc.u.Shared++
			continue
		case !readThrough(g.CPUSeconds, took) || !readThrough(g.MemSeconds, took) || g.MemLimit <= 0:
			acc.u.Unread++
			continue
		}
		acc.u.Jobs++
		acc.cpu = append(acc.cpu, g.CPUPct)
		acc.mem = append(acc.mem, float64(g.MemMax)/float64(g.MemLimit)*100)
		if g.CPUHighSeconds >= CPUFullSeconds {
			acc.u.CPUFull++
		}
		if g.MemHighSeconds > 0 {
			acc.u.MemFull++
		}
		if g.OOMKills > 0 {
			acc.u.OOM++
		}
		if acc.smaller == nil {
			continue
		}
		// The smaller size's share of this one's CPUs is the same in Shared and Full.
		if acc.sz.FullCPUs > 0 && g.CPUMaxPct < 90*float64(acc.smaller.FullCPUs)/float64(acc.sz.FullCPUs) {
			acc.u.CPUFits++
		}
		if g.MemSwapMax != nil {
			acc.u.MemKnown++
			if g.OOMKills == 0 && float64(*g.MemSwapMax) < 0.9*float64(acc.smaller.Memory) {
				acc.u.MemFits++
			}
		}
	}
	r := math.Round
	for i := range accs {
		acc := &accs[i]
		if acc.u.Jobs+acc.u.Shared+acc.u.Unread == 0 {
			continue
		}
		slices.Sort(acc.cpu)
		slices.Sort(acc.mem)
		acc.u.CPUP50, acc.u.CPUP90 = r(percentile(acc.cpu, 50)), r(percentile(acc.cpu, 90))
		acc.u.MemP50, acc.u.MemP90 = r(percentile(acc.mem, 50)), r(percentile(acc.mem, 90))
		out = append(out, acc.u)
	}
	return out
}
