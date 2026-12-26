package boxd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

const drainSet = "project set " + mode.Project + " " + mode.DrainingKey + "=true"
const drainUnset = "project unset " + mode.Project + " " + mode.DrainingKey

// overflowRig is a rig whose boxd is an overflow host's: only that one drains.
func overflowRig(t *testing.T, cfg map[string]string) *queueRig {
	r := newQueueRig(t, cfg)
	r.w.Overflow = true
	return r
}

func (r *queueRig) drain() DrainReply {
	r.t.Helper()
	code, b := r.post("/api/drain", "{}")
	var reply DrainReply
	if err := json.Unmarshal(b, &reply); err != nil || code != http.StatusOK {
		r.t.Fatalf("POST /api/drain = %d %s (%v)", code, b, err)
	}
	return reply
}

func (r *queueRig) cliCount(line string) (n int) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, c := range r.f.cli {
		if c == line {
			n++
		}
	}
	return n
}

// With nothing left a drain succeeds: the project says so for box, and the queue refuses.
func TestDrainWithNothingLeftRefusesNewRuns(t *testing.T) {
	r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	if reply := r.drain(); reply.Left != "" || !reply.Draining {
		t.Fatalf("drain of an empty host = %+v, want draining", reply)
	}
	if r.cliCount(drainSet) != 1 || r.cliCount(drainUnset) != 0 {
		t.Fatalf("project writes: %v", r.f.cli)
	}
	code, _, body := r.enqueue(small("site", "quiet-otter"), "bundle")
	if code != http.StatusConflict || body.Code != dash.CodeDraining {
		t.Fatalf("enqueue while draining = %d %+v, want 409 draining", code, body)
	}
	if n := len(r.w.Queue.list()); n != 0 {
		t.Fatalf("%d jobs queued while draining", n)
	}
	// boxd wasn't shut down after all: it takes runs again.
	r.c.add(drainHold)
	if r.w.Draining() {
		t.Fatal("still draining after the hold")
	}
	if code, _, body := r.enqueue(small("site", "quiet-otter"), "bundle"); code != http.StatusCreated {
		t.Fatalf("enqueue after the drain ended = %d %+v", code, body)
	}
}

// A box, whatever its state, or a queued job is something left: the drain says what, and
// boxd goes on taking runs.
func TestDrainWithSomethingLeftIsTakenBack(t *testing.T) {
	t.Run("a box", func(t *testing.T) {
		r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
		idleFinished(t, r, "kept", r.c.now().Add(-1), false)
		reply := r.drain()
		if reply.Draining || !strings.Contains(reply.Left, "kept") {
			t.Fatalf("drain with a kept box = %+v", reply)
		}
		// The key was set before the count and cleared after it.
		r.f.mu.Lock()
		set, unset := slices.Index(r.f.cli, drainSet), slices.Index(r.f.cli, drainUnset)
		r.f.mu.Unlock()
		if set < 0 || unset < set || r.w.Draining() {
			t.Fatalf("project writes %v, draining %v", r.f.cli, r.w.Draining())
		}
	})
	t.Run("a queued job", func(t *testing.T) {
		r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeMyPC})
		if code, _, body := r.enqueue(small("site", "quiet-otter"), "bundle"); code != http.StatusCreated {
			t.Fatalf("enqueue = %d %+v", code, body)
		}
		if reply := r.drain(); reply.Draining || !strings.Contains(reply.Left, "queued") {
			t.Fatalf("drain with a queued job = %+v", reply)
		}
	})
	t.Run("Incus can't be asked", func(t *testing.T) {
		r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
		r.f.set(func() { r.f.err = context.DeadlineExceeded })
		if code, b := r.post("/api/drain", "{}"); code != http.StatusBadGateway {
			t.Fatalf("drain with Incus down = %d %s", code, b)
		}
		if r.w.Draining() {
			t.Fatal("a drain that couldn't count the boxes is still refusing runs")
		}
	})
}

// A drain asked for again is a new one with its own hold.
func TestASecondDrainStartsTheHoldOver(t *testing.T) {
	r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	r.drain()
	r.c.add(drainHold - time.Second)
	r.drain()
	r.c.add(drainHold - time.Second)
	if !r.w.Draining() {
		t.Fatal("the second drain ended with the first one's hold")
	}
	r.c.add(time.Second)
	if r.w.Draining() {
		t.Fatal("still draining after the second hold")
	}
}

// An always-on host doesn't drain at all.
func TestAnAlwaysOnHostDoesNotDrain(t *testing.T) {
	r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	code, b := r.post("/api/drain", "{}")
	if code != http.StatusConflict || !strings.Contains(string(b), "only an overflow host drains") || r.w.Draining() || r.cliCount(drainSet) != 0 {
		t.Fatalf("drain on an always-on host = %d %s (writes %v)", code, b, r.f.cli)
	}
}

// The key outlives the shutdown it was set for. The boxd that starts next clears it, and if
// that fails each poll tries again.
func TestADrainFromBeforeTheShutdownIsCleared(t *testing.T) {
	r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	r.f.set(func() {
		r.f.cfg[mode.DrainingKey] = "true"
		r.f.cliErr = func([]string) error { return context.DeadlineExceeded }
	})
	if err := r.w.ClearStaleDrain(context.Background()); err == nil {
		t.Fatal("ClearStaleDrain hid that Incus didn't answer")
	}
	r.poll()
	r.f.set(func() { r.f.cliErr = nil })
	r.poll()
	if n := r.cliCount(drainUnset); n != 3 {
		t.Fatalf("a stale drain key was cleared %d times, want 3 tries: %v", n, r.f.cli)
	}
	r.f.set(func() { delete(r.f.cfg, mode.DrainingKey) }) // as Incus now reads
	r.poll()
	if n := r.cliCount(drainUnset); n != 3 {
		t.Fatalf("a poll cleared a key that isn't set: %v", r.f.cli)
	}
}

// A poll leaves the key of the drain under way, and clears it once the hold has passed.
func TestAPollClearsTheKeyOnlyAfterTheHold(t *testing.T) {
	r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	r.drain()
	r.f.set(func() { r.f.cfg[mode.DrainingKey] = "true" }) // as Incus now reads
	r.c.add(drainHold - time.Second)
	r.poll()
	if !r.w.Draining() || r.cliCount(drainUnset) != 0 {
		t.Fatalf("a poll during a drain: draining %v, writes %v", r.w.Draining(), r.f.cli)
	}
	r.c.add(time.Second)
	r.poll()
	if r.w.Draining() || r.cliCount(drainUnset) != 1 {
		t.Fatalf("a poll after the hold: draining %v, writes %v", r.w.Draining(), r.f.cli)
	}
}

// GET looks without changing anything, and boxd -idle and -drain reach both.
func TestAskDrain(t *testing.T) {
	r := overflowRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	u, _ := url.Parse(r.srv.URL)
	cfg := Config{Listen: u.Host, Owners: []string{"owner@example.com"}}
	reply, err := AskDrain(context.Background(), cfg, false)
	if err != nil || reply.Left != "" || reply.Draining || r.w.Draining() {
		t.Fatalf("idle = %+v, %v (draining %v)", reply, err, r.w.Draining())
	}
	if reply, err = AskDrain(context.Background(), cfg, true); err != nil || !reply.Draining || !r.w.Draining() {
		t.Fatalf("drain = %+v, %v", reply, err)
	}
	if _, err := AskDrain(context.Background(), Config{Listen: u.Host}, true); err == nil {
		t.Fatal("a config with no owner asked anyway")
	}
}
