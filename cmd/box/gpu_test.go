package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

func gpuConfig(extra ...string) map[string]string {
	c := map[string]string{mode.SizeKey: mode.GPUSize}
	for i := 0; i < len(extra); i += 2 {
		c[extra[i]] = extra[i+1]
	}
	return c
}

func TestGPURunLaunchesThrowawayWithDevices(t *testing.T) {
	for name, args := range map[string][]string{
		"--gpu":      {"--gpu"},
		"--size gpu": {"--size", "gpu"},
	} {
		t.Run(name, func(t *testing.T) {
			// The repo's own box exists, but a GPU run never uses it.
			f := &fakePC{t: t, mode: "shared", insts: []instance{{Name: "my-repo", Status: "Running"}}, exit: "0"}
			a, out := testApp(f)
			r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"nvidia-smi"}, Size: sizeFlag(t, args)})
			if err != nil || r.Code != 0 || r.Box == "my-repo" {
				t.Fatalf("Run = %+v, %v\n%s", r, err, out)
			}
			if len(f.launches) != 1 {
				t.Fatalf("launches = %q", f.launches)
			}
			got := strings.Join(f.launches[0], " ")
			for _, want := range []string{"-c user.box.size=gpu", "-c limits.cpu=6", "-c limits.memory=8GiB", "-d root,size=40GiB",
				"-c " + throwawayKey + "=true", "-c environment.LD_LIBRARY_PATH=/usr/lib/wsl/lib", "-c environment.GALLIUM_DRIVER=d3d12",
				"-c environment.PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/wsl/lib"} {
				if !strings.Contains(got, want) {
					t.Errorf("launch %s\nlacks %s", got, want)
				}
			}
			var in struct {
				Devices map[string]map[string]string `json:"devices"`
			}
			if err := json.Unmarshal([]byte(f.stdins[0]), &in); err != nil || !reflect.DeepEqual(in.Devices, mode.GPUDevices) {
				t.Errorf("launch stdin = %q (%v)", f.stdins[0], err)
			}
			if f.names() != "my-repo" { // the throwaway is gone once its job is done
				t.Errorf("boxes = %s", f.names())
			}
		})
	}
}

// sizeFlag runs the --gpu/--size flags through the CLI's folding.
func sizeFlag(t *testing.T, args []string) string {
	size, gpu := "", false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--gpu":
			gpu = true
		case "--size":
			i++
			size = args[i]
		}
	}
	if gpu {
		return mode.WithGPU(size)
	}
	return size
}

func TestGPUOnAnySize(t *testing.T) {
	runFlags := func(size string) []string {
		return []string{"run", "--gpu", "--size", size, "--reason", "Check WebGL on the GPU box.", "--", "true"}
	}
	for _, tc := range []struct {
		args []string
		want []string // in the launch's flags
	}{
		{[]string{"new", "--gpu", "--size", "large"}, []string{"-c user.box.size=large", "-c user.box.gpu=true", "-c limits.cpu=8", "-c environment.GALLIUM_DRIVER=d3d12"}},
		{[]string{"new", "--size", "gpu"}, []string{"-c user.box.size=gpu", "-c user.box.gpu=true", "-c limits.cpu=6"}},
		{runFlags("small"), []string{"-c user.box.size=small", "-c user.box.gpu=true", "-c limits.cpu=2", "-c limits.memory=2GiB", "-d root,size=18GiB", "-c " + throwawayKey + "=true"}},
		{runFlags("gpu"), []string{"-c user.box.size=gpu", "-c limits.cpu=6"}},
	} {
		t.Run(strings.Join(tc.args[:3], " ")+" "+tc.want[0], func(t *testing.T) {
			f := &fakePC{t: t, exit: "0"}
			a, out := testApp(f)
			t.Chdir(newRepo(t))
			if code := run(context.Background(), a, tc.args, nil); code != 0 || len(f.launches) != 1 {
				t.Fatalf("%q = %d, launches %q\n%s", tc.args, code, f.launches, out)
			}
			got := strings.Join(f.launches[0], " ")
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("launch %s\nlacks %s", got, want)
				}
			}
			var in struct {
				Devices map[string]map[string]string `json:"devices"`
			}
			if err := json.Unmarshal([]byte(f.stdins[0]), &in); err != nil || !reflect.DeepEqual(in.Devices, mode.GPUDevices) {
				t.Errorf("launch stdin = %q (%v)", f.stdins[0], err)
			}
		})
	}
}

func TestGPUNewAndMCP(t *testing.T) {
	f := &fakePC{t: t}
	a, out := testApp(f)
	if code := run(context.Background(), a, []string{"new", "trainer", "--gpu"}, nil); code != 0 {
		t.Fatalf("box new --gpu = %d\n%s", code, out)
	}
	if got := strings.Join(f.launches[0], " "); !strings.Contains(got, "user.box.size=gpu") || strings.Contains(got, throwawayKey) {
		t.Errorf("launch = %s", got)
	}
	// A second GPU box shares the GPU; a third is refused while both hold it.
	out.Reset()
	if code := run(context.Background(), a, []string{"new", "trainer2", "--gpu"}, nil); code != 0 || len(f.launches) != 2 {
		t.Errorf("second box new --gpu = %d\n%s", code, out)
	}
	out.Reset()
	if code := run(context.Background(), a, []string{"new", "--gpu"}, nil); code == 0 || !strings.Contains(out.String(), "the GPU boxes are in use (box trainer; box trainer2)") || len(f.launches) != 2 {
		t.Errorf("third box new --gpu = %d\n%s", code, out)
	}
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	for _, tl := range tools {
		if tl.Name == "box_run" {
			b, _ := json.Marshal(tl.InputSchema)
			json.Unmarshal(b, &schema)
			if schema.Properties["gpu"]["type"] != "boolean" {
				t.Errorf("%s has no gpu flag", tl.Name)
			}
		}
	}
}

func TestGPUInUseExits75(t *testing.T) {
	busy := func(t *testing.T) *fakePC {
		return &fakePC{t: t, mode: "shared", running: "other-1234.20261123-110000-beef\n",
			insts: []instance{{Name: "other-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")},
				{Name: "paused-1234", Status: "Frozen", Config: gpuConfig(throwawayKey, "true")}}}
	}
	want := "box: refused: the GPU boxes are in use (job other-1234.20261123-110000-beef; box paused-1234, frozen); nothing started\n"

	f := busy(t)
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"})
	if err != nil || r.Code != exitPaused || r.State != statePaused || !strings.Contains(out.String(), want) {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if len(f.launches) != 0 || f.pushed != 0 || f.names() != "other-1234 paused-1234" {
		t.Errorf("launches %q, pushed %d, boxes %s", f.launches, f.pushed, f.names())
	}

	f = busy(t)
	a, _ = testApp(f)
	dir := newRepo(t)
	res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_run","arguments":{"dir":`+jsonString(dir)+`,"command":"true","gpu":true,"reason":"Run the tests in a box for this change."}}`), nil)
	var sc struct {
		State    string
		ExitCode int
	}
	raw, _ := json.Marshal(res["structuredContent"])
	if json.Unmarshal(raw, &sc); sc.ExitCode != exitPaused || sc.State != stateRefused {
		t.Errorf("box_run gpu = %v", res)
	}

	f = busy(t)
	a, out = testApp(f)
	if code := run(context.Background(), a, []string{"new", "--gpu"}, nil); code != exitPaused || !strings.Contains(out.String(), "the GPU boxes are in use") {
		t.Errorf("box new --gpu = %d\n%s", code, out)
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestGPUClaimRemovesDeadThrowaways(t *testing.T) {
	for name, in := range map[string]instance{
		"stopped by the tray": {Name: "old-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")},
		"no job left":         {Name: "old-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePC{t: t, mode: "shared", insts: []instance{in}, exit: "0"}
			a, out := testApp(f)
			r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"})
			if err != nil || r.Code != 0 {
				t.Fatalf("Run = %+v, %v\n%s", r, err, out)
			}
			if f.names() != "" || len(f.launches) != 1 || !strings.Contains(out.String(), "box: removing old-1234") {
				t.Errorf("boxes %q, launches %q\n%s", f.names(), f.launches, out)
			}
		})
	}
	// A throwaway a person extended isn't deleted for the GPU (#198).
	held := instance{Name: "held-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc", mode.HoldKey, "2026-11-23T13:00:00Z")}
	f0 := &fakePC{t: t, mode: "shared", insts: []instance{held}}
	a0, _ := testApp(f0)
	if err := a0.claimGPU(context.Background(), f0.insts, ""); err != nil || f0.names() != "held-1234" {
		t.Errorf("claimGPU = %v, boxes %q", err, f0.names())
	}
	// An idle GPU throwaway whose job ended under jobrun.PullGrace ago holds the GPU, kept for
	// its agent's box pull; past the grace it is deleted as before (#309).
	for _, tc := range []struct {
		expires string
		kept    bool
	}{{"2026-11-23T12:29:00Z", true}, {"2026-11-23T12:20:00Z", false}} {
		f := &fakePC{t: t, mode: "shared", insts: []instance{{Name: "pulled-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true", expiresKey, tc.expires)},
			{Name: "trainer", Status: "Running", Config: gpuConfig()}}}
		a, _ := testApp(f)
		err := a.claimGPU(context.Background(), f.insts, "")
		if tc.kept && (err == nil || !strings.Contains(err.Error(), "kept for box pull") || f.names() != "pulled-1234 trainer") {
			t.Errorf("in the grace: claimGPU = %v, boxes %q", err, f.names())
		}
		if !tc.kept && (err != nil || f.names() != "trainer") {
			t.Errorf("past the grace: claimGPU = %v, boxes %q", err, f.names())
		}
	}
	// A stopped GPU box someone made with box new is left alone, and doesn't hold the GPU.
	f := &fakePC{t: t, mode: "shared", insts: []instance{{Name: "mine", Status: "Stopped", Config: gpuConfig()}}, exit: "0"}
	a, out := testApp(f)
	if r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"}); err != nil || r.Code != 0 || f.names() != "mine" {
		t.Errorf("Run = %+v, %v, boxes %s\n%s", r, err, f.names(), out)
	}
}

// A finished GPU throwaway isn't deleted for a run that is refused anyway.
func TestGPUClaimRefusedDeletesNothing(t *testing.T) {
	f := &fakePC{t: t, mode: "full", insts: []instance{
		{Name: "old-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")},
		{Name: "a", Status: "Running", Config: gpuConfig()}, {Name: "b", Status: "Running", Config: gpuConfig()}}}
	a, _ := testApp(f)
	if err := a.claimGPU(context.Background(), f.insts, ""); err == nil || f.names() != "old-1234 a b" {
		t.Errorf("claimGPU = %v, boxes %q", err, f.names())
	}
}

// Two runs that launch at once both keep their boxes: the GPU takes two.
func TestGPULaunchRaceSharesTheGPU(t *testing.T) {
	f := &fakePC{t: t, mode: "full", exit: "0"}
	f.launched = func(f *fakePC) {
		f.insts = append(f.insts, instance{Name: "rival-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")})
		f.launched = nil
	}
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"})
	if err != nil || r.Code != 0 || f.names() != "rival-1234" { // ours ran, and went once its job was done
		t.Fatalf("Run = %+v, %v, boxes %s\n%s", r, err, f.names(), out)
	}
}

func TestGPULaunchRaceBacksOff(t *testing.T) {
	f := &fakePC{t: t, mode: "shared", insts: []instance{{Name: "trainer", Status: "Running", Config: gpuConfig()}}}
	f.launched = func(f *fakePC) { // another run's GPU box appears right after ours
		f.insts = append(f.insts, instance{Name: "rival-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")})
		f.launched = nil
	}
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"})
	if err != nil || r.Code != exitPaused || !strings.Contains(out.String(), "the GPU boxes are in use (box trainer; box rival-1234)") {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if f.names() != "trainer rival-1234" || f.pushed != 0 {
		t.Errorf("boxes %s, pushed %d", f.names(), f.pushed)
	}
}

func TestGPURunWithBox(t *testing.T) {
	f := &fakePC{t: t, mode: "shared", insts: []instance{{Name: "plain", Status: "Running"}}}
	a, _ := testApp(f)
	if r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Box: "plain", Size: "gpu"}); err == nil || r.Code != 2 || !strings.Contains(err.Error(), "isn't a GPU box") {
		t.Errorf("Run on a CPU box = %+v, %v", r, err)
	}
	// A box new --gpu box is reused by name, and doesn't count against itself.
	f = &fakePC{t: t, mode: "shared", insts: []instance{{Name: "trainer", Status: "Running", Config: gpuConfig()}}, exit: "0"}
	a, out := testApp(f)
	if r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Box: "trainer", Size: "gpu"}); err != nil || r.Code != 0 || r.Box != "trainer" || len(f.launches) != 0 {
		t.Errorf("Run on the GPU box = %+v, %v, launches %q\n%s", r, err, f.launches, out)
	}
	// A GPU box of another size doesn't serve the run: it gets a throwaway, and the named box counts.
	small := RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Box: "trainer", Size: "small+gpu"}
	f = &fakePC{t: t, mode: "full", insts: []instance{{Name: "trainer", Status: "Running", Config: gpuConfig()}}, exit: "0"}
	a, out = testApp(f)
	if r, err := a.Run(context.Background(), small); err != nil || r.Code != 0 || r.Box == "trainer" || len(f.launches) != 1 ||
		!strings.Contains(out.String(), "box: trainer is gpu, so this run uses a throwaway small GPU box") {
		t.Errorf("Run at another size = %+v, %v, launches %q\n%s", r, err, f.launches, out)
	}
	f = &fakePC{t: t, mode: "full", insts: []instance{{Name: "trainer", Status: "Running", Config: gpuConfig()}, {Name: "render", Status: "Running", Config: gpuConfig()}}}
	a, out = testApp(f)
	if r, err := a.Run(context.Background(), small); err != nil || r.Code != exitPaused || len(f.launches) != 0 {
		t.Errorf("Run at another size beside two GPU boxes = %+v, %v, launches %q\n%s", r, err, f.launches, out)
	}
}

func TestGPUBoxStoppedByTrayTellsTheAgent(t *testing.T) {
	for why, want := range map[string]string{
		"mypc": "box: the GPU box was stopped because the PC's owner switched it to My PC; rerun later or on CPU\n",
	} {
		t.Run(why, func(t *testing.T) {
			f := &fakePC{t: t, mode: "mypc", stopFor: why,
				insts: []instance{{Name: "my-repo-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")}}}
			a, out := testApp(f)
			if code := run(context.Background(), a, []string{"job", "my-repo-1234.20261123-110000-beef"}, nil); code != exitPaused {
				t.Fatalf("box job = %d\n%s", code, out)
			}
			if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "Instance is not running") {
				t.Errorf("output = %s", out)
			}
		})
	}
	// box run --gpu: the follow can fail between the tray's mark and the stop
	// showing in incus. The agent hears the GPU message and no reattach hint
	// (#118).
	f0 := &fakePC{t: t, mode: "full", stopFor: "mypc", stillRunning: true}
	f0.launched = func(f *fakePC) { f.insts[len(f.insts)-1].Config = gpuConfig(throwawayKey, "true") }
	a0, out0 := testApp(f0)
	if code := run(context.Background(), a0, []string{"run", "--reason", "a GPU job the tray stops mid-run", "--gpu", "--", "true"}, nil); code != exitPaused {
		t.Fatalf("box run --gpu = %d\n%s", code, out0)
	}
	if s := out0.String(); !strings.Contains(s, "switched it to My PC") || strings.Contains(s, "nothing started") || strings.Contains(s, "keeping") || strings.Contains(s, "Instance is not running") {
		t.Errorf("box run --gpu said:\n%s", s)
	}
	// Back in Shared, the stopped box still explains itself.
	f := &fakePC{t: t, mode: "shared",
		insts: []instance{{Name: "my-repo-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")}}}
	a, out := testApp(f)
	r, err := a.Job(context.Background(), "my-repo-1234.20261123-110000-beef", time.Minute)
	if err != nil || r.Code != exitPaused || !strings.Contains(out.String(), "switched it to My PC") || strings.Contains(out.String(), "Instance is not running") {
		t.Errorf("Job = %+v, %v\n%s", r, err, out)
	}
	// A stopped box that isn't a GPU box keeps incus's own reason.
	f = &fakePC{t: t, mode: "shared", insts: []instance{{Name: "my-repo", Status: "Stopped", Config: map[string]string{}}}}
	a, out = testApp(f)
	if _, err := a.Job(context.Background(), "my-repo.20261123-110000-beef", time.Minute); err == nil || !strings.Contains(out.String(), "Error: Instance is not running") {
		t.Errorf("non-GPU stopped box: %v\n%s", err, out)
	}
}

func TestStatusGPU(t *testing.T) {
	caps := map[string]string{"limits.instances": "6", "limits.cpu": "24", "limits.memory": "12GiB"}
	for name, tc := range map[string]struct {
		f    *fakePC
		want string
	}{
		"free": {&fakePC{mode: "shared", project: caps}, "free"},
		"in use": {&fakePC{mode: "full", project: caps, running: "g-1.20261123-110000-beef\n",
			insts: []instance{{Name: "g-1", Status: "Running", Config: gpuConfig()}}}, "in use: job g-1.20261123-110000-beef; 1 more fits at size medium or smaller"},
		"one more": {&fakePC{mode: "full", project: map[string]string{"limits.memory": "32GiB"},
			insts: []instance{{Name: "g-1", Status: "Running", Config: gpuConfig()}}}, "in use: box g-1; 1 more fits"},
		"both in use": {&fakePC{mode: "full", project: map[string]string{"limits.memory": "32GiB"},
			insts: []instance{{Name: "g-1", Status: "Running", Config: gpuConfig()}, {Name: "g-2", Status: "Frozen", Config: gpuConfig()}}}, "in use: box g-1; box g-2, frozen"},
		"stopped box": {&fakePC{mode: "shared", project: map[string]string{"limits.memory": "24GiB"},
			insts: []instance{{Name: "g-1", Status: "Stopped", Config: gpuConfig()}}}, "free"},
		"no room": {&fakePC{mode: "shared", project: caps,
			insts: []instance{{Name: "a", Config: map[string]string{mode.SizeKey: "large"}}, {Name: "b", Config: map[string]string{mode.SizeKey: "medium"}}}}, "free, but no room for a GPU box now"},
		"no room beside one": {&fakePC{mode: "shared", project: caps,
			insts: []instance{{Name: "g-1", Status: "Running", Config: gpuConfig()}, {Name: "b", Config: map[string]string{mode.SizeKey: "medium"}}}}, "in use: box g-1; no room for another GPU box now"},
		"no room for the gpu size": {&fakePC{mode: "shared", project: caps,
			insts: []instance{{Name: "a", Config: map[string]string{mode.SizeKey: "medium"}}, {Name: "b", Config: map[string]string{mode.SizeKey: "small"}}}}, "free, at size medium or smaller"},
		"small box has it": {&fakePC{mode: "shared", project: caps,
			insts: []instance{{Name: "g-1", Status: "Running", Config: map[string]string{mode.SizeKey: "small", mode.GPUKey: "true"}}, {Name: "a", Config: map[string]string{mode.SizeKey: "medium"}}}}, "in use: box g-1; 1 more fits at size medium or smaller"},
		"my pc": {&fakePC{mode: "mypc", project: caps}, "unavailable: the PC is in My PC mode"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.f.t = t
			a, _ := testApp(tc.f)
			s := a.Status(context.Background(), "")
			if s.GPU != tc.want {
				t.Errorf("gpu = %q, want %q", s.GPU, tc.want)
			}
			var b strings.Builder
			writeStatus(&b, s)
			if !strings.Contains(b.String(), "\ngpu: "+tc.want+"\n") {
				t.Errorf("text =\n%s", b.String())
			}
			if strings.Contains(s.Room, "gpu") {
				t.Errorf("room = %q", s.Room)
			}
		})
	}
}

// A GPU box the tray stopped still holds its memory and disk against the
// caps, so a CPU run that doesn't fit deletes it and tries once more.
func TestNoRoomReclaimsStoppedGPUThrowaways(t *testing.T) {
	stopped := instance{Name: "gpu-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")}
	f := &fakePC{t: t, mode: "shared", refuse: memoryRefusal, insts: []instance{stopped}}
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, New: true})
	if err != nil || r.Code != exitPaused {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if f.names() != "" || len(f.launches) != 2 || !strings.Contains(out.String(), "box: removing gpu-1234") {
		t.Errorf("boxes %q, %d launches\n%s", f.names(), len(f.launches), out)
	}
	// Nothing to reclaim (a box new --gpu box is the owner's): one launch.
	f = &fakePC{t: t, mode: "shared", refuse: memoryRefusal, insts: []instance{{Name: "mine", Status: "Stopped", Config: gpuConfig()}}}
	a, out = testApp(f)
	if r, _ := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, New: true}); r.Code != exitPaused || len(f.launches) != 1 || f.names() != "mine" {
		t.Errorf("Run = %+v, %d launches, boxes %q\n%s", r, len(f.launches), f.names(), out)
	}
}

func TestStatusDoesntCountStoppedGPUThrowaways(t *testing.T) {
	f := &fakePC{t: t, mode: "shared", project: map[string]string{
		"limits.instances": "2", "limits.cpu": "24", "limits.memory": "12GiB",
		"info": fmt.Sprintf(`{"resources":{"disk":{"Limit":%d,"Usage":%d},"containers":{"Limit":2,"Usage":2}}}`, int64(150)<<30, int64(110)<<30),
	}, insts: []instance{
		{Name: "pi-vi", Status: "Running", Config: map[string]string{"limits.memory": "4GiB"}},
		{Name: "gpu-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")},
	}}
	a, _ := testApp(f)
	if s := a.Status(context.Background(), ""); s.Room != "1 large, or 1 medium, or 1 small, or 1 mini" || s.GPU != "free" || s.SlotsFree != 1 || !s.Available {
		t.Errorf("room = %q, gpu = %q, slots %d, available %v", s.Room, s.GPU, s.SlotsFree, s.Available)
	}
}

// In Shared, a stopped GPU throwaway (8GiB) plus 6GiB of other boxes holds
// the tray's cap at 14GiB. Deleting the GPU box lets the tray lower it to
// 12GiB, so after eviction only 6GiB is free: no large box, though 14-6
// would say one fits.
func TestStatusRoomAfterEvictionUsesTheCapTheTrayWouldSet(t *testing.T) {
	f := &fakePC{t: t, mode: "shared", project: map[string]string{
		"limits.instances": "10", "limits.cpu": "24", "limits.memory": "14GiB", mode.ProjectEnforcerKey: "tray",
	}, insts: []instance{
		{Name: "a", Status: "Running", Config: map[string]string{"limits.memory": "4GiB"}},
		{Name: "b", Status: "Running", Config: map[string]string{mode.SizeKey: "small", "limits.memory": "2GiB"}},
		{Name: "gpu-1234", Status: "Stopped", Config: gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc")},
	}}
	a, _ := testApp(f)
	if s := a.Status(context.Background(), ""); s.Room != "1 medium, or 3 small, or 6 mini" {
		t.Errorf("room = %q", s.Room)
	}
	// In Full the budget is 32GiB, so the eviction frees the GPU box's 8GiB
	// under a cap that stays at 14GiB (the tray will raise it next tick).
	f.mode = "full"
	if s := a.Status(context.Background(), ""); s.Room != "1 large, or 2 medium, or 4 small, or 8 mini" {
		t.Errorf("full room = %q", s.Room)
	}
}

// Between launch and its job's PID file a GPU box runs no job, and Incus
// creates it stopped before starting it. A run in that window must not take
// it for dead.
func TestGPUClaimSparesStartingBoxes(t *testing.T) {
	for name, status := range map[string]string{"created, not started": "Stopped", "started, no job yet": "Running"} {
		t.Run(name, func(t *testing.T) {
			f := &fakePC{t: t, mode: "shared", exit: "0"}
			a, out := testApp(f)
			f.insts = []instance{{Name: "new-1234", Status: status, Config: gpuConfig(throwawayKey, "true"), CreatedAt: a.Now().Add(-time.Minute)},
				{Name: "trainer", Status: "Running", Config: gpuConfig()}}
			r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"})
			if err != nil || r.Code != exitPaused || f.names() != "new-1234 trainer" || len(f.launches) != 0 {
				t.Errorf("Run = %+v, %v, boxes %q, launches %q\n%s", r, err, f.names(), f.launches, out)
			}
		})
	}
}

// If another run deleted our new GPU box, we back off rather than run in it.
func TestGPUConfirmNoticesOwnBoxGone(t *testing.T) {
	f := &fakePC{t: t, mode: "shared", exit: "0"}
	f.launched = func(f *fakePC) { f.insts = nil }
	a, out := testApp(f)
	if r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"true"}, Size: "gpu"}); err != nil || r.Code != exitPaused {
		t.Errorf("Run = %+v, %v\n%s", r, err, out)
	}
}

// A host whose project blocks unix-char devices (setup-host.sh off WSL) has
// no GPU: status says so and leaves it out of the sizes and advice, and a GPU
// run or box new is refused with 75 before anything launches. allow (the
// WSL PC) and unset keep the GPU.
func TestGPUHostDetection(t *testing.T) {
	for _, v := range []string{"allow", ""} {
		f := &fakePC{t: t, mode: "shared", project: map[string]string{gpuKey: v}}
		a, _ := testApp(f)
		if s := a.Status(context.Background(), ""); s.GPU != "free" {
			t.Errorf("%s=%q: gpu = %q", gpuKey, v, s.GPU)
		}
	}

	// Unset on a restricted project is Incus's default, block.
	rf := &fakePC{t: t, mode: "shared", project: map[string]string{"restricted": "true"}}
	ra, _ := testApp(rf)
	if s := ra.Status(context.Background(), ""); s.GPU == "free" {
		t.Errorf("restricted project, key unset: gpu = %q", s.GPU)
	}

	block := map[string]string{gpuKey: "block", "limits.instances": "6", "limits.cpu": "24", "limits.memory": "12GiB"}
	for _, m := range []string{"shared", "mypc"} {
		f := &fakePC{t: t, mode: m, project: block}
		a, _ := testApp(f)
		s := a.Status(context.Background(), "")
		var b strings.Builder
		writeStatus(&b, s)
		if s.GPU != gpuNone || !strings.Contains(b.String(), "\ngpu: none on this host\n") {
			t.Errorf("%s: gpu = %q\n%s", m, s.GPU, b.String())
		}
		for _, sz := range s.Sizes {
			if sz.GPU {
				t.Errorf("%s: sizes list gpu: %+v", m, s.Sizes)
			}
		}
		if strings.Contains(strings.ToLower(s.Advice), "gpu") {
			t.Errorf("%s: advice = %q", m, s.Advice)
		}
	}

	f := &fakePC{t: t, mode: "shared", project: block}
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"nvidia-smi"}, Size: mode.GPUSize, Queue: true})
	if err != nil || r.Code != exitPaused || r.Job != "" || len(f.launches) != 0 || !strings.Contains(out.String(), "box: refused: this host has no GPU for boxes") {
		t.Errorf("Run = %+v, %v, %d launches\n%s", r, err, len(f.launches), out)
	}
	if _, err := a.New(context.Background(), "", time.Hour, mode.GPUSize, ""); !isTempFail(err) || len(f.launches) != 0 {
		t.Errorf("New = %v, %d launches", err, len(f.launches))
	}

	// box_run says refused, 75.
	repoJSON, _ := json.Marshal(newRepo(t))
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"box_run","arguments":{"dir":` + string(repoJSON) + `,"command":"nvidia-smi","gpu":true,"push":false,"reason":"Check that the GPU box sees the card."}}}`
	var resp bytes.Buffer
	if err := serveMCP(context.Background(), a, strings.NewReader(in), &resp); err != nil {
		t.Fatal(err)
	}
	if got := resp.String(); !strings.Contains(got, `"state":"refused"`) || !strings.Contains(got, `"exitCode":75`) || !strings.Contains(got, "no GPU for boxes") || len(f.launches) != 0 {
		t.Errorf("box_run = %s", got)
	}
}

// A stopped GPU throwaway a person extended (mode.HoldKey) isn't reclaimed, and
// status doesn't count it as replaceable, until the hold passes.
func TestHeldStoppedGPUThrowawayIsNotReclaimed(t *testing.T) {
	for _, tc := range []struct {
		hold      string
		reclaimed bool
	}{{"2026-11-23T14:00:00Z", false}, {"2026-11-23T11:00:00Z", true}, {"soon", true}} {
		cfg := gpuConfig(throwawayKey, "true", mode.StoppedKey, "mypc", mode.HoldKey, tc.hold)
		f := &fakePC{t: t, mode: "shared", project: map[string]string{"limits.instances": "2"},
			insts: []instance{{Name: "gpu-1234", Status: "Stopped", Config: cfg}}}
		a, out := testApp(f)
		if s := a.Status(context.Background(), ""); (s.Replaceable == 1) != tc.reclaimed {
			t.Errorf("hold %q: replaceable = %d\n%s", tc.hold, s.Replaceable, out)
		}
		if got := a.reclaim(context.Background()); got != tc.reclaimed || (f.names() == "") != tc.reclaimed {
			t.Errorf("hold %q: reclaim = %v, boxes %q", tc.hold, got, f.names())
		}
	}
}

// A repo's named box is reused only by a run that agrees on the GPU as well as the size.
func TestReusableBoxMatchesTheGPU(t *testing.T) {
	small := map[string]string{mode.SizeKey: "small"}
	smallGPU := map[string]string{mode.SizeKey: "small", mode.GPUKey: "true"}
	for _, tc := range []struct {
		config map[string]string
		size   string
		ok     bool
	}{
		{small, "small", true}, {small, "small+gpu", false}, {small, "gpu", false},
		{smallGPU, "small+gpu", true}, {smallGPU, "gpu", true}, {smallGPU, "", true},
		{smallGPU, "small", false}, {smallGPU, "medium+gpu", false},
		{gpuConfig(), "gpu", true}, {gpuConfig(), "small+gpu", false},
	} {
		if err := reusableBox(&instance{Name: "b", Config: tc.config}, tc.size, false, ""); (err == nil) != tc.ok {
			t.Errorf("%v for size %q: %v", tc.config, tc.size, err)
		}
	}
}

func TestPickFleetHostGPUOnASmallBox(t *testing.T) {
	small := pickTestSize(t, "small+gpu")
	full := readyHost("pc", "r1", mode.Project)
	full.Sizes = testSizes(1, 0, 0, 0)
	if pick := pickFleetHost([]fleetCandidate{full}, pickRequest{Size: small, ExplicitSize: true}); pick.Action != pickStart {
		t.Errorf("room for a small box: %+v", pick)
	}
	full.Sizes = testSizes(0, 0, 0, 0)
	if pick := pickFleetHost([]fleetCandidate{full}, pickRequest{Size: small, ExplicitSize: true}); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "no room for a small GPU box") {
		t.Errorf("no room: %+v", pick)
	}
	// A named GPU box of another size doesn't serve the run, so its throwaway needs room.
	full.RepoBox = &RepoBox{Name: "render", Size: "gpu", Status: "Running"}
	full.GPUHolders = []string{"render"}
	named := pickRequest{Box: "render", Size: small, ExplicitSize: true}
	if pick := pickFleetHost([]fleetCandidate{full}, named); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "no room for a small GPU box") {
		t.Errorf("named box of another size, no room: %+v", pick)
	}
	full.Sizes, full.GPUHolders = testSizes(1, 0, 0, 0), []string{"render", "other"}
	if pick := pickFleetHost([]fleetCandidate{full}, named); pick.Action != pickRefuse || pick.Why != refusedGPUBusy {
		t.Errorf("named box of another size, two GPU boxes: %+v", pick)
	}
	named.Size = pickTestSize(t, "gpu")
	full.RepoBox.Size = "small+gpu"
	if pick := pickFleetHost([]fleetCandidate{full}, named); pick.Action != pickStart {
		t.Errorf("--gpu alone with a named small GPU box: %+v", pick)
	}
	// A cloud runner has one GPU size, whatever the run asks.
	cloud := readyHost("cloud", "", "")
	cloud.Host.Kind, cloud.Sizes = "modal", []SizeRoom{{Size: testSize("gpu"), Fits: 1}}
	if pick := pickFleetHost([]fleetCandidate{cloud}, pickRequest{Size: small, ExplicitSize: true}); pick.Action != pickStart {
		t.Errorf("cloud: %+v", pick)
	}
}
