package boxd

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Incus gives a box with limits.cpu=N any N of the host's CPUs. Chromium's software renderer
// (SwiftShader) takes a box's CPUs to be numbered 0 to N-1 and pins its threads to those: in a box
// on CPUs 3, 4, 10 and 11 they all share CPU 3. In a box on exactly 0 to 3 they get all four, and
// in one with none of those the pin fails and they may use the whole box. So boxd moves each box
// smaller than half the host to one of those two kinds of set after Incus has picked
// (docs/DESIGN.md, "Box sizes").

// cpuBox is a running box to place.
type cpuBox struct {
	name string
	n    int  // how many CPUs it gets
	busy bool // it runs a job
}

// placeCPUs picks each box's CPUs on a host whose CPU c shares its core with cores[c], c included.
// Busy boxes choose first, so idle ones don't crowd them, then bigger ones, which have less choice.
func placeCPUs(boxes []cpuBox, cores [][]int) map[string][]int {
	host := len(cores)
	boxes = slices.Clone(boxes)
	slices.SortFunc(boxes, func(a, b cpuBox) int {
		if a.busy != b.busy {
			if a.busy {
				return -1
			}
			return 1
		}
		return cmp.Or(b.n-a.n, strings.Compare(a.name, b.name))
	})
	load := make([]int, host) // how many boxes each CPU has
	// pick takes the n least used CPUs of lo to hi-1 and says how used they were. A box on the
	// CPU itself counts twice, one on the core's other CPU once.
	pick := func(lo, hi, n int) (cpus []int, cost int) {
		l := slices.Clone(load)
		for range n {
			best, least := -1, 0
			for c := lo; c < hi; c++ {
				if slices.Contains(cpus, c) {
					continue
				}
				used := l[c]
				for _, s := range cores[c] {
					used += l[s]
				}
				if best < 0 || used < least {
					best, least = c, used
				}
			}
			cpus, cost = append(cpus, best), cost+least
			l[best]++
		}
		slices.Sort(cpus)
		return cpus, cost
	}
	out := map[string][]int{}
	for _, b := range boxes {
		if b.n <= 0 || b.n >= host {
			continue // no number to go by, or the whole host
		}
		cpus, cost := pick(0, b.n, b.n)
		// Half the host or more would be only half its cores as one of those sets, so such a box takes
		// the least used of all. The first n in it are still about as many cores for a browser.
		lo := b.n
		if 2*b.n >= host {
			lo = 0
		}
		if other, c := pick(lo, host, b.n); c < cost {
			cpus = other
		}
		for _, c := range cpus {
			load[c]++
		}
		out[b.name] = cpus
	}
	return out
}

// placeBoxes puts the running boxes on the CPUs placeCPUs picks. Incus picks again for every box
// whenever one starts or stops, so this runs on every poll and writes only what differs. w.mu is held.
func (w *Watcher) placeBoxes(ins []Instance) {
	busy := map[string]bool{}
	for _, j := range w.live {
		busy[j.Box] = busy[j.Box] || j.State == dash.JobRunning
	}
	var boxes []cpuBox
	for _, in := range ins {
		if in.Status == "Running" {
			n, _ := strconv.Atoi(in.ExpandedConfig["limits.cpu"])
			boxes = append(boxes, cpuBox{in.Name, n, busy[in.Name]})
		}
	}
	var errs []error
	for name, cpus := range placeCPUs(boxes, w.Cores) {
		file := filepath.Join(w.Cgroups, "lxc.payload."+mode.Project+"_"+name, "cpuset.cpus")
		b, err := os.ReadFile(file)
		if err == nil && !slices.Equal(parseCPUs(string(b)), cpus) {
			err = os.WriteFile(file, []byte(strings.Trim(strings.ReplaceAll(fmt.Sprint(cpus), " ", ","), "[]")), 0o644)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // it can stop meanwhile
			errs = append(errs, err)
		}
	}
	err := ""
	if len(errs) > 0 {
		err = errs[0].Error()
	}
	if err != "" && w.cpusErr == "" { // once, not on every poll
		w.logf("boxd: choosing boxes' CPUs: %s", err)
	}
	w.cpusErr = err
}

// ReadCores reads which CPUs share a core with each of the host's, from /sys/devices/system/cpu.
func ReadCores(dir string) (cores [][]int) {
	for {
		b, err := os.ReadFile(filepath.Join(dir, "cpu"+strconv.Itoa(len(cores)), "topology", "core_cpus_list"))
		if err != nil {
			return cores
		}
		cores = append(cores, parseCPUs(string(b)))
	}
}

// parseCPUs reads a kernel CPU list, like 0-3,8.
func parseCPUs(s string) (cpus []int) {
	for _, r := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, ranged := strings.Cut(r, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}
		b := a
		if ranged {
			b, _ = strconv.Atoi(hi)
		}
		for ; a <= b; a++ {
			cpus = append(cpus, a)
		}
	}
	return cpus
}
