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
	r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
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
	r.w.endDrain(context.Background(), r.w.drains)
	if r.w.Draining() || r.cliCount(drainUnset) != 1 {
		t.Fatalf("after the hold: draining %v, writes %v", r.w.Draining(), r.f.cli)
	}
	if code, _, body := r.enqueue(small("site", "quiet-otter"), "bundle"); code != http.StatusCreated {
		t.Fatalf("enqueue after the drain ended = %d %+v", code, body)
	}
}

// A box, whatever its state, or a queued job is something left: the drain says what, and
// boxd goes on taking runs.
func TestDrainWithSomethingLeftIsTakenBack(t *testing.T) {
	t.Run("a box", func(t *testing.T) {
		r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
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
		r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeMyPC})
		if code, _, body := r.enqueue(small("site", "quiet-otter"), "bundle"); code != http.StatusCreated {
			t.Fatalf("enqueue = %d %+v", code, body)
		}
		if reply := r.drain(); reply.Draining || !strings.Contains(reply.Left, "queued") {
			t.Fatalf("drain with a queued job = %+v", reply)
		}
	})
	t.Run("Incus can't be asked", func(t *testing.T) {
		r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
		r.f.set(func() { r.f.err = context.DeadlineExceeded })
		if code, b := r.post("/api/drain", "{}"); code != http.StatusBadGateway {
			t.Fatalf("drain with Incus down = %d %s", code, b)
		}
		if r.w.Draining() {
			t.Fatal("a drain that couldn't count the boxes is still refusing runs")
		}
	})
}

// A later drain's hold isn't cut short by an earlier one's timer.
func TestAnOlderDrainsEndLeavesTheLatest(t *testing.T) {
	r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
	r.drain()
	first := r.w.drains
	r.drain()
	r.w.endDrain(context.Background(), first)
	if !r.w.Draining() {
		t.Fatal("the first drain's end took the second one back")
	}
}

// The key outlives the shutdown it was set for. The boxd that starts next clears it.
func TestADrainFromBeforeTheShutdownIsCleared(t *testing.T) {
	r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared, mode.DrainingKey: "true"})
	for i := 0; i < 200 && r.cliCount(drainUnset) == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if r.cliCount(drainUnset) == 0 {
		t.Fatalf("a stale drain key wasn't cleared: %v", r.f.cli)
	}
}

// GET looks without changing anything, and boxd -idle and -drain reach both.
func TestAskDrain(t *testing.T) {
	r := newQueueRig(t, map[string]string{mode.ProjectModeKey: dash.ModeShared})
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
