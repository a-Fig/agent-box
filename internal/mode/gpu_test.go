package mode

import (
	"strings"
	"testing"
	"time"
)

func gpuFake(expires string) *fake {
	f := newFake("g", "Running", "a", "Running")
	f.config["g"] = map[string]string{SizeKey: GPUSize, ExpiresKey: expires}
	return f
}

const later = "2026-01-02T12:00:00Z" // t0 + 24h

func TestMyPCStopsGPUBoxInsteadOfPausing(t *testing.T) {
	f := gpuFake(later)
	m := New(f, MyPC)
	tick(m, 0)
	equal(t, f.take(), []string{
		"project user.agent-box.mode=mypc",
		"set g user.box.stopped=mypc", "stop g", "set g user.expires=2026-01-01T12:30:00Z",
		"pause a",
	})
	tick(m, time.Minute)
	equal(t, f.take(), nil)
	// Back in Shared, the GPU box stays stopped; the other box resumes.
	m.SetChosen(Shared)
	tick(m, 2*time.Minute)
	for _, c := range f.take() {
		if c == "resume g" || c == "start g" {
			t.Errorf("GPU box restarted: %s", c)
		}
	}
	if f.state["g"] != "Stopped" || f.state["a"] != "Running" {
		t.Errorf("states = %v", f.state)
	}
}

func TestMyPCStopsFrozenGPUBox(t *testing.T) {
	f := gpuFake(later)
	f.state["g"] = "Frozen" // an agent can't revive VRAM by pausing first
	m := New(f, MyPC)
	tick(m, 0)
	equal(t, f.take(), []string{
		"project user.agent-box.mode=mypc",
		"set g user.box.stopped=mypc", "stop g", "set g user.expires=2026-01-01T12:30:00Z",
		"pause a",
	})
	// The tray leaves expiry to the distro timer.
	tick(m, GPUStoppedTTL+time.Second)
	equal(t, f.take(), []string{"stop a"}) // a has been frozen 15 minutes
}

func TestGPUStopKeepsEarlierExpiry(t *testing.T) {
	f := gpuFake("2026-01-01T12:10:00Z")
	f.config["g"][StoppedKey] = "mypc"
	m := New(f, MyPC)
	tick(m, 0)
	equal(t, f.take(), []string{"project user.agent-box.mode=mypc", "stop g", "pause a"})
}

func TestGPUStopFailurePausesAndRetries(t *testing.T) {
	f := gpuFake(later)
	f.failOn = "stop g"
	m := New(f, MyPC)
	st := tick(m, 0)
	if st.Err == nil || f.state["g"] != "Frozen" {
		t.Fatalf("err %v, state %s", st.Err, f.state["g"])
	}
	// No shortened expiry for a box that may resume: the reaper would delete it.
	for _, c := range f.take() {
		if strings.Contains(c, ExpiresKey) {
			t.Errorf("expiry changed before the stop worked: %s", c)
		}
	}
	f.failOn = ""
	tick(m, time.Second)
	equal(t, f.take(), []string{"stop g", "set g user.expires=2026-01-01T12:30:01Z"})
}

func TestGPUBoxCPUs(t *testing.T) {
	f := newFake("g", "Frozen")
	f.config["g"] = map[string]string{SizeKey: GPUSize}
	m := New(f, Shared)
	tick(m, 0)
	equal(t, f.take(), []string{"project user.agent-box.mode=shared", "set g limits.cpu=6", "set g limits.cpu.priority=0", "resume g"})
	m.SetChosen(Full)
	tick(m, time.Second)
	equal(t, f.take(), []string{"project user.agent-box.mode=full", "set g limits.cpu.priority=10"})
	if !IsGPU(f.config["g"]) || IsGPU(map[string]string{SizeKey: "large"}) {
		t.Error("IsGPU")
	}
}

// A stopped GPU box the tray marked keeps getting its short expiry in any
// mode, in case the write failed in My PC; it is not started again.
func TestStoppedGPUExpiryRetriedInShared(t *testing.T) {
	f := gpuFake(later)
	f.state["g"] = "Stopped"
	f.config["g"][StoppedKey] = "mypc"
	m := New(f, Shared)
	tick(m, 0)
	calls := strings.Join(f.take(), " | ")
	if !strings.Contains(calls, "set g user.expires=2026-01-01T12:30:00Z") || strings.Contains(calls, "start g") {
		t.Errorf("calls: %s", calls)
	}
	tick(m, time.Second) // done once; nothing more for g
	if calls := strings.Join(f.take(), " | "); strings.Contains(calls, " g ") || strings.Contains(calls, "set g") {
		t.Errorf("second tick: %s", calls)
	}
}

// A person's extend outlives the tray's stop: the short expiry is written as
// Held of itself, so it never lands before the hold.
func TestGPUStopRespectsHold(t *testing.T) {
	f := gpuFake(later)
	f.config["g"][HoldKey] = "2026-01-01T14:00:00Z"
	m := New(f, MyPC)
	tick(m, 0)
	equal(t, f.take(), []string{
		"project user.agent-box.mode=mypc",
		"set g user.box.stopped=mypc", "stop g", "set g user.expires=2026-01-01T14:00:00Z",
		"pause a",
	})
	// Stopped and held, the expiry already says the hold: no write each tick.
	tick(m, 5*time.Second)
	if calls := strings.Join(f.take(), " | "); strings.Contains(calls, "set g user.expires") {
		t.Errorf("second tick rewrote the expiry: %s", calls)
	}
}

func TestHeldIgnoresMalformedHold(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, hold := range []string{"", "soon", "2026-01-01T14:00:00+02:00", "2026-01-01 14:00:00Z", "\"2026-01-01T14:00:00Z\"", "2026-01-01T14:00:00,5Z", "2026-01-01T14:00:00Z\nnote"} {
		if got := Held(map[string]string{HoldKey: hold}, t0); !got.Equal(t0) {
			t.Errorf("Held(%q) = %v, want it ignored", hold, got)
		}
	}
	if got := Held(map[string]string{HoldKey: "2026-01-01T14:00:00Z"}, t0); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("Held = %v", got)
	}
}

// A box of any size can have the GPU, in a key of its own beside the size.
func TestSizesWithTheGPU(t *testing.T) {
	for label, want := range map[string]Size{
		"small":     {Name: "small", CPUs: 2, Memory: "2GiB", Disk: "18GiB"},
		"small+gpu": {Name: "small", CPUs: 2, Memory: "2GiB", Disk: "18GiB", GPU: true},
		"gpu":       {Name: "gpu", CPUs: 6, Memory: "8GiB", Disk: "40GiB", GPU: true},
	} {
		got, ok := LookupSize(label)
		if !ok || got != want || got.Label() != label {
			t.Errorf("LookupSize(%q) = %+v, %v, label %q", label, got, ok, got.Label())
		}
		config := map[string]string{SizeKey: want.Name}
		if want.GPU && want.Name != GPUSize { // a gpu box from before the key has the GPU too
			config[GPUKey] = "true"
		}
		if got := SizeOf(config); got != want || IsGPU(config) != want.GPU {
			t.Errorf("SizeOf(%v) = %+v", config, got)
		}
	}
	for _, bad := range []string{"gpu+gpu", "+gpu", "small+", "huge+gpu"} {
		if sz, ok := LookupSize(bad); ok {
			t.Errorf("LookupSize(%q) = %+v", bad, sz)
		}
	}
	for name, want := range map[string]string{"": "gpu", "gpu": "gpu", "small": "small+gpu", "small+gpu": "small+gpu"} {
		if got := WithGPU(name); got != want {
			t.Errorf("WithGPU(%q) = %q", name, got)
		}
	}
}

func TestMyPCStopsASmallGPUBox(t *testing.T) {
	f := gpuFake(later)
	f.config["g"][SizeKey], f.config["g"][GPUKey] = "small", "true"
	m := New(f, Shared)
	tick(m, 0)
	if got := strings.Join(f.take(), "; "); !strings.Contains(got, "set g limits.cpu=2") {
		t.Errorf("Shared: %s", got)
	}
	m.SetChosen(MyPC)
	tick(m, time.Second)
	if got := strings.Join(f.take(), "; "); !strings.Contains(got, "stop g") || strings.Contains(got, "pause g") {
		t.Errorf("My PC: %s", got)
	}
}
