package boxd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// pcCores is the PC's layout: 12 CPUs, two to a core.
func pcCores() (cores [][]int) {
	for c := range 12 {
		cores = append(cores, []int{c &^ 1, c | 1})
	}
	return cores
}

func TestPlaceCPUs(t *testing.T) {
	for _, c := range []struct {
		name  string
		boxes []cpuBox
		want  map[string][]int
	}{
		{"one medium box gets four cores", []cpuBox{{"a", 4, true}}, map[string][]int{"a": {4, 6, 8, 10}}},
		{"three medium boxes share nothing", []cpuBox{{"a", 4, true}, {"b", 4, true}, {"c", 4, true}},
			map[string][]int{"a": {4, 6, 8, 10}, "b": {0, 1, 2, 3}, "c": {5, 7, 9, 11}}},
		{"a large box gets all six cores", []cpuBox{{"l", 8, true}}, map[string][]int{"l": {0, 1, 2, 3, 4, 6, 8, 10}}},
		{"so does a GPU box", []cpuBox{{"g", 6, true}}, map[string][]int{"g": {0, 2, 4, 6, 8, 10}}},
		{"no number, or the whole host", []cpuBox{{"a", 0, true}, {"b", 12, true}}, map[string][]int{}},
	} {
		if got := placeCPUs(c.boxes, pcCores()); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// Three large boxes put two on every CPU.
	load := make([]int, 12)
	for _, cpus := range placeCPUs([]cpuBox{{"a", 8, true}, {"b", 8, true}, {"c", 8, true}}, pcCores()) {
		for _, c := range cpus {
			load[c]++
		}
	}
	if slices.Min(load) != 2 || slices.Max(load) != 2 {
		t.Errorf("three large boxes load the CPUs %v", load)
	}
	// Idle boxes come last, so busy ones don't share while there is room.
	got := placeCPUs([]cpuBox{{"a", 4, false}, {"b", 4, false}, {"x", 4, true}, {"y", 4, true}, {"z", 4, true}}, pcCores())
	used := map[int]string{}
	for _, b := range []string{"x", "y", "z"} {
		for _, c := range got[b] {
			if used[c] != "" {
				t.Errorf("busy boxes %s and %s share CPU %d: %v", used[c], b, c, got)
			}
			used[c] = b
		}
	}
}

// A box smaller than half the host gets all of 0 to n-1 or none of it.
func TestPlaceCPUsNeverMixes(t *testing.T) {
	var boxes []cpuBox
	for i, n := range []int{4, 2, 8, 1, 4, 2, 4, 1} {
		boxes = append(boxes, cpuBox{string(rune('a' + i)), n, i%2 == 0})
		for name, cpus := range placeCPUs(boxes, pcCores()) {
			if len(cpus) == 8 {
				continue
			}
			low := 0
			for _, c := range cpus {
				if c < len(cpus) {
					low++
				}
			}
			if low != 0 && low != len(cpus) {
				t.Errorf("%d boxes: %s is on %v", len(boxes), name, cpus)
			}
		}
	}
}

func TestPollPlacesBoxes(t *testing.T) {
	f, dir := &fakeIncus{}, t.TempDir()
	w := newWatcher(t, t.TempDir(), f, &clock{t: time.Now()})
	w.Cores, w.Cgroups = pcCores(), dir
	file := filepath.Join(dir, "lxc.payload.agents_a", "cpuset.cpus")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("3-4,10-11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := Instance{Name: "a", Status: "Running", ExpandedConfig: map[string]string{"limits.cpu": "4"}}
	gone := in
	gone.Name = "gone" // no cgroup: it stopped after the list
	f.ins = []Instance{in, gone}
	w.Poll(context.Background())
	if b, _ := os.ReadFile(file); string(b) != "4,6,8,10" {
		t.Errorf("cpuset.cpus is %q", b)
	}
	if got, want := parseCPUs("0-2,8\n"), []int{0, 1, 2, 8}; !reflect.DeepEqual(got, want) {
		t.Errorf("parseCPUs: %v, want %v", got, want)
	}
}
