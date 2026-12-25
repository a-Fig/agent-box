package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

func queueMeta(session string) json.RawMessage {
	return json.RawMessage(`{"v":1,"reason":"Race suite while the PC is busy; queue it.","command":"go test -race ./...",` +
		`"repo":"https://github.com/acme/widget.git","branch":"main","commit":"abc","agent":{"client":"claude-code","display":"` + session +
		`","worktree":"C:\\src\\widget"},"size":"small","gpu":false,"envNames":[]}`)
}

type queueRig struct {
	t   *testing.T
	f   *fakeIncus
	c   *clock
	w   *Watcher
	srv *httptest.Server
	dir string
}

func newQueueRig(t *testing.T, cfg map[string]string) *queueRig {
	dir := t.TempDir()
	q, err := OpenQueue(filepath.Join(dir, "queue"))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: t0}
	f := &fakeIncus{cfg: cfg, jobs: map[string][]fakeJob{}}
	w := newWatcher(t, filepath.Join(dir, "history"), f, c)
	w.Queue = q
	rig := &queueRig{t: t, f: f, c: c, w: w, srv: httptest.NewServer((&Server{W: w}).Handler()), dir: dir}
	t.Cleanup(rig.srv.Close)
	w.Poll(context.Background())
	return rig
}

// enqueue posts a request and a bundle; it returns the status and reply.
func (r *queueRig) enqueue(req dash.QueueRequest, bundle string) (int, dash.QueueReply, dash.ErrorBody) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	pw, _ := mw.CreateFormField("request")
	json.NewEncoder(pw).Encode(req)
	fw, _ := mw.CreateFormFile("bundle", "snapshot.bundle")
	fw.Write([]byte(bundle))
	mw.Close()
	hr, _ := http.NewRequest("POST", r.srv.URL+"/api/queue", &body)
	hr.Header.Set("Content-Type", mw.FormDataContentType())
	hr.Header.Set(dash.ControlHeader, "1")
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var rep dash.QueueReply
	var eb dash.ErrorBody
	json.Unmarshal(b, &rep)
	json.Unmarshal(b, &eb)
	return resp.StatusCode, rep, eb
}

// poll polls once, then waits until no start is in flight.
func (r *queueRig) poll() {
	r.w.Poll(context.Background())
	r.settled()
}

// settled waits until no start is in flight.
func (r *queueRig) settled() {
	r.t.Helper()
	for i := 0; i < 200; i++ {
		r.w.mu.Lock()
		busy := r.w.starting != ""
		r.w.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatal("a start never finished")
}

func small(box, session string) dash.QueueRequest {
	return dash.QueueRequest{Box: box, New: true, Size: "small", Checkout: "widget", Ref: "20261124-180000-aaaa",
		Command: []string{"go test -race ./..."}, Meta: queueMeta(session)}
}

const queueSourceCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const queueSnapshotCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestQueueWaitsForRoomThenStarts(t *testing.T) {
	// A 1GiB memory cap: no small box (2GiB) fits.
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "1GiB", "limits.instances": "10"})
	req := small("widget", "quiet-otter")
	req.Meta = json.RawMessage(strings.TrimSuffix(string(req.Meta), "}") + `,"source":{"commit":"` + queueSourceCommit + `","dirty":true,"snapshotCommit":"` + queueSnapshotCommit + `"}}`)
	code, rep, eb := r.enqueue(req, "BUNDLE")
	if code != 201 || rep.Position != 1 || rep.Why != dash.RefusedFull || !strings.HasPrefix(rep.Job, "widget-") {
		t.Fatalf("enqueue: %d %+v %+v", code, rep, eb)
	}
	hasSource := func(j dash.Job) bool {
		return j.Source != nil && j.Source.Commit == queueSourceCommit && j.Source.SnapshotCommit == queueSnapshotCommit && j.Source.Dirty != nil && *j.Source.Dirty
	}
	st := r.w.State()
	if len(st.Jobs) != 1 || st.Jobs[0].State != dash.JobQueued || st.Jobs[0].Agent.Session != "quiet-otter" ||
		st.Jobs[0].Reason == "" || st.Jobs[0].QueuedAt == nil || !hasSource(st.Jobs[0]) || st.Jobs[0].Machine != r.w.MachineID || r.w.MachineID == "" {
		t.Fatalf("state: %+v", st.Jobs)
	}
	bundle := r.w.Queue.BundlePath(rep.Job)
	if b, _ := os.ReadFile(bundle); string(b) != "BUNDLE" {
		t.Fatalf("bundle %q", b)
	}
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("started with no room: %v", r.f.cli)
	}

	// Room appears 30 minutes later.
	r.f.set(func() { r.f.cfg["limits.memory"] = "24GiB" })
	r.c.add(30 * time.Minute)
	r.poll() // the poll that sees the room starts it
	cli := strings.Join(r.f.cli, "\n")
	box, _, _ := strings.Cut(rep.Job, ".")
	for _, want := range []string{"launch agent-base " + box + " -c user.expires=", "user.box.size=small", "user.box.throwaway=true",
		"file push --create-dirs " + bundle + " " + box + "/work/.box/" + rep.Job + ".bundle",
		".meta.tmp " + box + "/work/.box/" + rep.Job + ".meta", "exec " + box + " -- bash -lc "} {
		if !strings.Contains(cli, want) {
			t.Errorf("no %q in\n%s", want, cli)
		}
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Error("the snapshot outlived the start")
	}
	if q := r.w.Queued(); len(q) != 0 {
		t.Fatalf("still queued: %+v", q)
	}

	// The started job: its .meta says when it was queued and started, and
	// its key is the start, so the box launched 30 minutes after the ID's time
	// is still its box.
	started := r.c.now().UTC().Format(time.RFC3339)
	m := strings.TrimSuffix(string(req.Meta), "}") + `,"queuedAt":"2026-11-24T18:00:00Z","startedAt":"` + started + `"}`
	r.f.set(func() {
		for i := range r.f.ins {
			r.f.ins[i].CreatedAt = r.c.now()
			r.f.ins[i].Config["user.box.throwaway"] = "true"
		}
		r.f.jobs[box] = []fakeJob{{name: rep.Job, state: "running", log: "ok\n", meta: m}}
	})
	r.c.add(3 * time.Second)
	r.poll()
	st = r.w.State()
	if len(st.Jobs) != 1 || st.Jobs[0].State != dash.JobRunning || st.Jobs[0].QueuedAt == nil ||
		st.Jobs[0].StartedAt.Format(time.RFC3339) != started || !hasSource(st.Jobs[0]) {
		t.Fatalf("running: %+v", st.Jobs)
	}

	// It ends: the cleanup timer keeps the throwaway for half an hour.
	r.f.set(func() {
		j := &r.f.jobs[box][0]
		j.state, j.exit, j.endedAt = "done", "0", r.c.now().Unix()
	})
	r.c.add(3 * time.Second)
	r.poll()
	if err := r.w.ReapExpired(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	sets := r.f.expirySets
	r.f.mu.Unlock()
	start := box + " " + jobrun.ProtectedExpiry
	if want := box + " " + r.c.now().UTC().Add(30*time.Minute-3*time.Second).Format(time.RFC3339); len(sets) != 2 || sets[0] != start || sets[1] != want {
		t.Fatalf("throwaway's expiry: %v, want the job's %s then %s", sets, start, want)
	}
	var h dash.History
	resp, _ := http.Get(r.srv.URL + "/api/history?range=day")
	json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	if b := h.Buckets[23]; b.Queued.Jobs != 1 || b.Queued.MedianWaitSeconds != 1800 {
		t.Fatalf("history: %+v", b.Queued)
	}
	reloaded, err := OpenHistory(r.w.Hist.dir, r.c.now)
	if err != nil {
		t.Fatal(err)
	}
	_, id, _ := strings.Cut(rep.Job, ".")
	if j, ok := reloaded.JobByID(box, id); !ok || j.State != dash.JobDone || !hasSource(j) {
		t.Fatalf("reloaded history job = %+v, present %t", j, ok)
	}
}

func TestQueueIsFairAcrossSessions(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	// quiet-otter already runs two jobs.
	r.f.set(func() {
		r.f.ins = []Instance{inst("busy", "Running", "small", t0)}
		r.f.jobs["busy"] = []fakeJob{
			{name: "busy.20261124-180000-0001", state: "running", log: "x", meta: string(queueMeta("quiet-otter"))},
			{name: "busy.20261124-180000-0002", state: "running", log: "x", meta: string(queueMeta("quiet-otter"))},
		}
	})
	r.c.add(time.Minute)
	r.poll()
	_, first, _ := r.enqueue(small("a", "quiet-otter"), "A")
	_, second, _ := r.enqueue(small("b", "brisk-heron"), "B")
	if first.Why != dash.RefusedMyPC || second.Position != 2 {
		t.Fatalf("%+v %+v", first, second)
	}
	r.f.set(func() { r.f.cfg["user.agent-box.mode"] = "full" })
	r.poll()
	if len(r.f.cli) == 0 || !strings.Contains(r.f.cli[0], "launch agent-base b-") {
		t.Fatalf("brisk-heron's job should start first: %v", r.f.cli)
	}

	// Front, then cancel, the one left.
	req, _ := http.NewRequest("POST", r.srv.URL+"/api/queue/"+first.Job+"/front", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(dash.ControlHeader, "1")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("front: %d", resp.StatusCode)
	}
	bundle := r.w.Queue.BundlePath(first.Job)
	r.f.set(func() { r.f.cfg["user.agent-box.mode"] = "mypc" })
	r.poll()
	req, _ = http.NewRequest("POST", r.srv.URL+"/api/queue/"+first.Job+"/cancel", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(dash.ControlHeader, "1")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("cancel: %d", resp.StatusCode)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) || len(r.w.Queued()) != 0 {
		t.Fatal("cancel left the job or its snapshot")
	}
}

func TestQueueRefusalsAndLimits(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.instances": "10"})
	gpu := small("g", "s")
	gpu.GPU = true
	if code, _, eb := r.enqueue(gpu, "G"); code != 409 || eb.Code != dash.CodeFrozen {
		t.Fatalf("gpu in My PC: %d %+v", code, eb)
	}
	bad := small("w", "s")
	bad.Checkout = "../etc"
	if code, _, _ := r.enqueue(bad, "X"); code != 400 {
		t.Fatalf("bad checkout: %d", code)
	}
	bad = small("w", "s")
	bad.Env = map[string]string{"GH_TOKEN": "x"}
	if code, _, _ := r.enqueue(bad, "X"); code != 400 {
		t.Fatalf("secret env: %d", code)
	}
	r.w.Queue.max = 10
	if code, _, eb := r.enqueue(small("w", "s"), "0123456789AB"); code != 507 || eb.Code != dash.CodeQueueFull {
		t.Fatalf("over the cap: %d %+v", code, eb)
	}
	r.w.Queue.max = dash.QueueBytes
	_, rep, _ := r.enqueue(small("w", "s"), "OK")

	// A restart reloads the queue and drops a stray bundle.
	stray := filepath.Join(r.dir, "queue", "stray.20261124-180000-ffff.bundle")
	os.WriteFile(stray, []byte("x"), 0o600)
	q2, err := OpenQueue(filepath.Join(r.dir, "queue"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q2.get(rep.Job); !ok {
		t.Fatal("not reloaded")
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatal("stray bundle kept")
	}

	// A failed reply after dispatch may have run the job (#377), so it stays
	// queued for a scan of its box. Here the box is gone, so the job is lost.
	r.f.set(func() {
		r.f.cfg["user.agent-box.mode"] = "full"
		r.f.cliErr = func(args []string) error {
			if args[0] == "exec" {
				return errors.New("exec failed")
			}
			return nil
		}
	})
	r.poll()
	time.Sleep(20 * time.Millisecond)
	if len(r.w.Queued()) != 1 {
		t.Fatal("a start that may have run left the queue")
	}
	r.f.set(func() { r.f.cliErr = nil; r.f.ins = nil })
	r.c.add(noRoomBackoff + time.Second)
	r.poll()
	time.Sleep(20 * time.Millisecond)
	if len(r.w.Queued()) != 0 {
		t.Fatal("a start whose box went stayed queued")
	}
	var jobs []dash.Job
	for _, j := range r.w.State().Jobs {
		jobs = append(jobs, j)
	}
	// TestQueueStartFailedAfterScriptIsSettledByAScan checks that its start
	// time says it was lost, not that it never ran; this clock doesn't move.
	if len(jobs) != 1 || jobs[0].State != dash.JobLost {
		t.Fatalf("after a failed start: %+v", jobs)
	}

	// Over 24 hours waiting: dropped.
	r.f.set(func() { r.f.cliErr = nil; r.f.cfg["user.agent-box.mode"] = "mypc" })
	_, rep, _ = r.enqueue(small("w", "s"), "OK")
	r.c.add(25 * time.Hour)
	r.poll()
	if len(r.w.Queued()) != 0 {
		t.Fatal("kept past 24 hours")
	}
}

// From the review of 820d791: a request with no meta, and Incus refusing
// a launch at the instance cap, which must leave the job waiting.
func TestQueueNoMetaAndInstanceCap(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB"})
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if args[0] == "launch" {
				return errors.New(`incus launch: Error: Failed instance creation: Reached maximum number of instances in project "agents"`)
			}
			return nil
		}
	})
	req := small("w", "s")
	req.Meta = nil
	code, rep, eb := r.enqueue(req, "B")
	if code != 201 {
		t.Fatalf("no meta: %d %+v", code, eb)
	}
	r.poll()
	if q := r.w.Queued(); len(q) != 1 || q[0].Box+"."+q[0].ID != rep.Job {
		t.Fatalf("a launch refused at the cap dropped the job: %+v", q)
	}
	r.f.set(func() { r.f.cliErr = nil })
	r.c.add(noRoomBackoff + time.Second)
	r.poll()
	if q := r.w.Queued(); len(q) != 0 {
		t.Fatalf("not started after the backoff: %+v", q)
	}
	if j, ok := r.w.QueuedView(rep.Job); !ok || j.State != dash.JobRunning {
		t.Fatalf("GET /api/queue/{job} right after the start: %+v %v", j, ok)
	}
}

// A throwaway kept after its job ended gives way to a queued job that needs
// its room; one whose job hasn't ended, or that isn't kept, doesn't. The
// room short is a box, or disk (#103: the fake's disk is 50 of 200GiB used,
// so a 66GiB cap leaves 16, and a small box needs 18).
func TestQueueDeletesKeptThrowawayForRoom(t *testing.T) {
	for _, tt := range []struct{ name, limit string }{
		{"short of instances", "limits.instances=2"},
		{"short of disk", "limits.disk=66GiB"},
		{"already stopped", "limits.instances=2"},
		{"stopped after idle", "limits.instances=2"},
		{"stopped by first delete attempt", "limits.instances=2"},
	} {
		t.Run(tt.name, func(t *testing.T) { testQueueDeletesKeptThrowawayForRoom(t, tt.limit, tt.name) })
	}
}

func testQueueDeletesKeptThrowawayForRoom(t *testing.T, short, scenario string) {
	cfg := map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"}
	k, v, _ := strings.Cut(short, "=")
	cfg[k] = v
	r := newQueueRig(t, cfg)
	r.f.set(func() {
		repo := inst("widget", "Running", "small", t0)
		fresh := inst("fresh-0001", "Running", "small", t0)
		fresh.Config["user.box.throwaway"] = "true" // box run's, with its 2h launch expiry
		r.f.ins = append(r.f.ins, repo, fresh)
		r.f.jobs["fresh-0001"] = []fakeJob{{name: "fresh-0001.20261124-180000-bbbb", state: "running", log: "ok\n", meta: metaJSON}}
	})
	r.poll()
	code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B")
	if code != 201 || rep.Why != dash.RefusedFull {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("made room from a box not kept: %v", r.f.cli)
	}

	// A short expiry alone isn't enough: its job still runs.
	r.f.set(func() {
		r.f.ins[1].Config["user.expires"] = r.c.now().Add(30 * time.Minute).Format(time.RFC3339)
	})
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("made room from a box with a job running: %v", r.f.cli)
	}

	// fresh's job ended and nobody read it: boxd gives it 30 minutes, as box
	// would (its result stays in boxd's history, #90), so its room is spare.
	r.f.set(func() {
		r.f.jobs["fresh-0001"][0].state, r.f.jobs["fresh-0001"][0].exit = "done", "0"
		r.f.ins[1].Config["user.expires"] = r.c.now().Add(jobTTL).Format(time.RFC3339)
	})
	r.c.add(3 * time.Second)
	r.poll()
	for i := 0; i < 50; i++ {
		r.f.mu.Lock()
		n := len(r.f.expirySets)
		r.f.mu.Unlock()
		if n > 0 {
			break
		}
		if i == 49 {
			t.Fatal("boxd didn't shorten the unread throwaway's expiry")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Its job ended just now: it is left for the agent's box pull until jobrun.PullGrace has
	// passed (#309).
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("made room from a box whose job just ended: %v", r.f.cli)
	}

	// A person extended it (#198): it isn't spare until the hold passes.
	r.f.set(func() { r.f.ins[1].Config[mode.HoldKey] = r.c.now().Add(10 * time.Minute).Format(time.RFC3339) })
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("made room from a held box: %v", r.f.cli)
	}
	deletes := 1
	switch scenario {
	case "already stopped":
		r.f.set(func() { r.f.ins[1].Status = "Stopped" })
	case "stopped after idle":
		r.f.set(func() {
			r.f.ins[1].Status = "Stopped"
			r.f.ins[1].Config[jobrun.ThrowawayStopKey] = jobrun.ThrowawayStopped
		})
	case "stopped by first delete attempt":
		deletes = 2
		r.f.set(func() {
			r.f.cliErr = func(args []string) error {
				if args[0] != "delete" {
					return nil
				}
				r.f.ins[1].Status = "Stopped"
				r.f.cliErr = nil
				return errors.New(`Instance is busy running a "update" operation`)
			}
		})
	}
	r.c.add(10 * time.Minute)
	r.poll()
	if len(r.f.cli) <= deletes || r.f.cli[deletes-1] != "delete fresh-0001 --force" || !strings.HasPrefix(r.f.cli[deletes], "launch agent-base job-") {
		t.Fatalf("cli: %v", r.f.cli)
	}
	if q := r.w.Queued(); len(q) != 0 {
		t.Fatalf("still queued: %+v", q)
	}
}

// pollDuringStart runs poll once the start script has been sent, while the start is still open.
type pollDuringStart struct {
	Incus
	poll func(box string)
}

func (p *pollDuringStart) CLI(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	out, err := p.Incus.CLI(ctx, stdin, args...)
	if poll := p.poll; args[0] == "exec" && poll != nil {
		p.poll = nil
		poll(args[1])
	}
	return out, err
}

// A poll that sees a queued job before its start returns must not leave its box busy for good: the
// box is spare once the job ends, like any other (#600).
func TestQueueTakesABoxWhoseJobWasSeenMidStart(t *testing.T) {
	t.Run("running", func(t *testing.T) { testQueueTakesABoxSeenMidStart(t, "running", 0) })
	// Once recorded as ended, the job is known only by the time it was queued, before its box.
	t.Run("ended after a long wait", func(t *testing.T) {
		testQueueTakesABoxSeenMidStart(t, "done", dash.JobBoxGrace+time.Minute)
	})
}

func testQueueTakesABoxSeenMidStart(t *testing.T, state string, wait time.Duration) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "1GiB", "limits.instances": "1"})
	_, first, _ := r.enqueue(small("job", "quiet-otter"), "B")
	r.poll()
	r.c.add(wait + noRoomBackoff)
	r.f.set(func() { r.f.cfg["limits.memory"] = "24GiB" })
	seen := false
	r.w.Incus = &pollDuringStart{Incus: r.f, poll: func(box string) {
		meta := strings.TrimSuffix(string(queueMeta("quiet-otter")), "}") + `,"queuedAt":"` + t0.Format(time.RFC3339) +
			`","startedAt":"` + r.c.now().Format(time.RFC3339) + `"}`
		r.f.set(func() {
			r.f.ins[0].CreatedAt = r.c.now()
			r.f.ins[0].Config[jobrun.ThrowawayKey] = "true"
			j := fakeJob{name: first.Job, state: state, log: "x", meta: meta}
			if state == "done" {
				j.exit, j.endedAt = "0", r.c.now().Unix()
			}
			r.f.jobs[box] = []fakeJob{j}
		})
		r.w.Poll(context.Background())
		r.w.mu.Lock()
		_, seen = r.w.jobByID(box, strings.TrimPrefix(first.Job, box+"."))
		r.w.mu.Unlock()
	}}
	r.poll()
	if !seen {
		t.Fatal("the poll during the start didn't see the job")
	}
	box, _, _ := strings.Cut(first.Job, ".")

	r.c.add(3 * time.Second)
	r.f.set(func() {
		j := &r.f.jobs[box][0]
		j.state, j.exit, j.endedAt = "done", "0", r.c.now().Unix()
	})
	r.poll()
	if _, rep, _ := r.enqueue(small("job", "calm-heron"), "B"); rep.Why != dash.RefusedFull {
		t.Fatalf("second job: %+v", rep)
	}
	r.f.set(func() {
		cfg := maps.Clone(r.f.ins[0].Config)
		cfg[jobrun.ExpiresKey] = r.c.now().Add(20 * time.Minute).Format(time.RFC3339) // past PullGrace
		r.f.ins[0].Config = cfg
	})
	r.c.add(3 * time.Second)
	r.poll()
	if q := r.w.Queued(); len(q) != 0 {
		t.Fatalf("%s's job ended, but the next one still waits: %+v", box, q)
	}
	if _, ok := r.f.instance(box); ok {
		t.Fatalf("%s is still there", box)
	}
}

// idleRepoRig has two repo boxes whose jobs ended: murmur idle, and widget
// with another job still running. Both have the idle expiry (#187).
func idleRepoRig(t *testing.T, cfg map[string]string) *queueRig {
	r := newQueueRig(t, cfg)
	r.f.set(func() {
		for _, name := range []string{"murmur", "widget"} {
			r.f.ins = append(r.f.ins, inst(name, "Running", "small", t0))
			r.f.jobs[name] = []fakeJob{{name: name + ".20261124-180000-cccc", state: "running", log: "ok\n", meta: metaJSON}}
		}
		r.f.jobs["widget"] = append(r.f.jobs["widget"], fakeJob{name: "widget.20261124-180000-dddd", state: "running", log: "ok\n", meta: metaJSON})
	})
	r.poll()
	r.f.set(func() {
		for _, name := range []string{"murmur", "widget"} {
			r.f.jobs[name][0].state, r.f.jobs[name][0].exit = "done", "0"
		}
		for i := range r.f.ins {
			r.f.ins[i].Config["user.expires"] = r.c.now().Add(time.Hour).Format(time.RFC3339)
		}
	})
	r.c.add(3 * time.Second)
	r.poll()
	return r
}

func TestQueueKeepsReplacedThrowaway(t *testing.T) {
	for _, when := range []string{"during scan", "before delete retry"} {
		t.Run(when, func(t *testing.T) {
			r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.instances": "2"})
			r.f.set(func() {
				r.f.ins[0].Config["user.box.throwaway"] = "true"
				r.f.ins[0].Config["user.expires"] = r.c.now().Add(20 * time.Minute).Format(time.RFC3339)
				replace := func() {
					in := r.f.ins[0]
					in.Config = maps.Clone(in.Config)
					in.Config["volatile.uuid"] = "replacement"
					r.f.ins[0] = in
					r.f.jobs[in.Name] = nil
				}
				if when == "during scan" {
					r.f.onScan = func(box string) {
						if box == "murmur" {
							replace()
							r.f.onScan = nil
						}
					}
				} else {
					r.f.cliErr = func(args []string) error {
						if args[0] != "delete" {
							return nil
						}
						replace()
						r.f.cliErr = nil
						return errors.New(`Instance is busy running a "update" operation`)
					}
				}
			})
			if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 {
				t.Fatalf("enqueue: %d %+v", code, rep)
			}
			r.c.add(3 * time.Second)
			r.poll()
			replacement, ok := r.f.instance("murmur")
			if !ok || replacement.Config["volatile.uuid"] != "replacement" {
				t.Fatalf("replacement instance = %+v, exists = %v", replacement, ok)
			}
			if q := r.w.Queued(); len(q) != 1 {
				t.Fatalf("queued: %+v", q)
			}
		})
	}
}

// A queued job short of room takes an idle repo box, as it takes a kept
// throwaway: never one held, or one with a job running (#187).
func TestQueueDeletesIdleRepoBoxForRoom(t *testing.T) {
	r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
	r.f.set(func() { r.f.ins[0].Config[mode.HoldKey] = r.c.now().Add(10 * time.Minute).Format(time.RFC3339) })
	r.c.add(3 * time.Second)
	r.poll()
	code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B")
	if code != 201 || rep.Why != dash.RefusedFull {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("made room from a held box, or one with a job running: %v", r.f.cli)
	}
	r.c.add(10 * time.Minute)
	r.poll()
	if len(r.f.cli) < 2 || r.f.cli[0] != "delete murmur --force" || !strings.HasPrefix(r.f.cli[1], "launch agent-base job-") {
		t.Fatalf("cli: %v", r.f.cli)
	}
	if q := r.w.Queued(); len(q) != 0 {
		t.Fatalf("still queued: %+v", q)
	}
}

// A repo box is idle as soon as its job ends, while boxd still copies the job's log and files off
// it: the delete waits for the copy, as a throwaway's does, or box pull finds nothing.
func TestQueueDeletesIdleRepoBoxAfterItsCopy(t *testing.T) {
	r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
	r.w.Logs = &LogKeeper{Dir: t.TempDir(), Now: r.c.now}
	copied := r.w.Logs.begin("murmur")
	if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.c.add(3 * time.Second)
	r.w.Poll(context.Background())
	time.Sleep(50 * time.Millisecond)
	var cli []string
	r.f.set(func() { cli = slices.Clone(r.f.cli) })
	if len(cli) != 0 {
		t.Fatalf("deleted the box during the copy: %v", cli)
	}
	copied()
	r.settled()
	if len(r.f.cli) < 2 || r.f.cli[0] != "delete murmur --force" || !strings.HasPrefix(r.f.cli[1], "launch agent-base job-") {
		t.Fatalf("cli: %v", r.f.cli)
	}
}

// Recheck a repo box after the guest probe catches a hold or setup
// reservation that arrived after it was selected for pressure eviction.
func TestQueueRechecksIdleRepoBoxBeforeDelete(t *testing.T) {
	for _, state := range []string{"held", "setup with a shortened legacy deadline"} {
		t.Run(state, func(t *testing.T) {
			r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
			r.f.set(func() {
				r.f.afterRun = func(box string) {
					if box != "murmur" {
						return
					}
					cfg := maps.Clone(r.f.ins[0].Config)
					if state == "held" {
						cfg[mode.HoldKey] = r.c.now().Add(10 * time.Minute).Format(time.RFC3339)
					} else {
						cfg[jobrun.SetupKey] = jobrun.SetupValue("murmur.20261124-180000-0001", r.c.now())
						cfg[jobrun.ExpiresKey] = r.c.now().Add(idleTTL).Format(time.RFC3339)
					}
					r.f.ins[0].Config = cfg
					r.f.afterRun = nil
				}
			})
			if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 {
				t.Fatalf("enqueue: %d %+v", code, rep)
			}
			r.c.add(3 * time.Second)
			r.poll()
			if len(r.f.cli) != 0 {
				t.Fatalf("deleted a reserved box: %v", r.f.cli)
			}
			if q := r.w.Queued(); len(q) != 1 {
				t.Fatalf("queued: %+v", q)
			}
		})
	}
}

// A same-name box made in place of an idle one isn't idle on its
// predecessor's ended job: its own first job may still be starting (#187).
func TestQueueKeepsReplacedRepoBox(t *testing.T) {
	r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
	r.f.set(func() {
		in := inst("murmur", "Running", "small", r.c.now())
		in.Config["user.expires"] = r.c.now().Add(time.Hour).Format(time.RFC3339)
		r.f.ins[0] = in
		r.f.jobs["murmur"] = nil
	})
	r.c.add(3 * time.Second)
	r.poll()
	if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 || rep.Why != dash.RefusedFull {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("deleted the replacement box: %v", r.f.cli)
	}
}

// A cloud session's machine runs no jobs, so only its idle-stop mark says a queued job may have its
// room (#675).
func TestQueueTakesAStoppedSessionMachine(t *testing.T) {
	for _, mark := range []string{"", jobrun.ThrowawayStopped} {
		r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
		r.f.set(func() {
			in := inst("s-murmur-123456", "Stopped", "small", r.c.now())
			in.Config["user.expires"] = r.c.now().Add(time.Hour).Format(time.RFC3339)
			in.Config[jobrun.ThrowawayStopKey] = mark
			r.f.ins[0] = in
		})
		r.c.add(3 * time.Second)
		r.poll()
		if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 {
			t.Fatalf("enqueue: %d %+v", code, rep)
		}
		r.c.add(3 * time.Second)
		r.poll()
		if took := len(r.f.cli) > 0 && r.f.cli[0] == "delete s-murmur-123456"; took != (mark != "") {
			t.Fatalf("mark %q: cli %v", mark, r.f.cli)
		}
	}
}

// Idle repo boxes that together still wouldn't make room are all left (#187).
func TestQueueLeavesIdleRepoBoxesThatCantMakeRoom(t *testing.T) {
	// 8GiB of 10GiB held: deleting murmur frees 4GiB, short of a large box's 8GiB.
	r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "10GiB", "limits.instances": "10"})
	req := small("job", "quiet-otter")
	req.Size = "large"
	if code, rep, _ := r.enqueue(req, "B"); code != 201 || rep.Why != dash.RefusedFull {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 {
		t.Fatalf("deleted boxes that couldn't make room: %v", r.f.cli)
	}
}

// A start cut short by a boxd restart doesn't run the job twice, whether or
// not a scan finds it in its box.
func TestQueueStartCutShortIsNotRepeated(t *testing.T) {
	for _, inBox := range []bool{true, false} {
		r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
		_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
		box, _, _ := strings.Cut(rep.Job, ".")
		it, _ := r.w.Queue.get(rep.Job)
		began := r.c.now().UTC()
		in := inst(box, "Running", "small", r.c.now())
		in.Config["user.box.throwaway"] = "true"
		if err := r.w.Queue.markScript(it, began, boxUID(in)); err != nil {
			t.Fatal(err)
		}
		// The restart: the store reloads it marked, and the box it launched is there.
		q, err := OpenQueue(filepath.Join(r.dir, "queue"))
		if err != nil {
			t.Fatal(err)
		}
		if re, ok := q.get(rep.Job); !ok || re.Starting == nil || !re.Starting.Equal(began) {
			t.Fatalf("reloaded: %+v", re)
		}
		r.f.set(func() {
			r.f.ins = append(r.f.ins, in)
			if inBox {
				r.f.jobs[box] = []fakeJob{{name: rep.Job, state: "running", log: "x"}}
			}
			r.f.cfg["user.agent-box.mode"] = "full"
		})
		for range 2 {
			r.c.add(3 * time.Second)
			r.poll()
		}
		cli := strings.Join(r.f.cli, "\n")
		if strings.Contains(cli, "launch ") || strings.Contains(cli, "exec "+box+" -- bash -lc ") {
			t.Fatalf("in box %v: %s", inBox, cli)
		}
		if q := r.w.Queued(); len(q) != 0 {
			t.Fatalf("in box %v: still queued: %+v", inBox, q)
		}
		want := dash.JobLost
		if inBox {
			want = dash.JobRunning
		}
		if j, ok := r.w.JobByID(box, strings.TrimPrefix(rep.Job, box+".")); !ok || j.State != want {
			t.Fatalf("in box %v: job %+v, known %v; want it %s", inBox, j, ok, want)
		}
	}
}

// A second attempt at a start moves the mark to its own time, the start
// time its .meta holds, on disk too: a third boxd that finds the job in the
// box gives it the key the scan does.
func TestQueueStartMarkIsTheLatestAttempt(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
	it, _ := r.w.Queue.get(rep.Job)
	first, second := t0, t0.Add(time.Minute)
	r.w.Queue.markStarting(it, first)
	r.w.Queue.markStarting(it, second)
	q, err := OpenQueue(filepath.Join(r.dir, "queue"))
	if err != nil {
		t.Fatal(err)
	}
	re, ok := q.get(rep.Job)
	if !ok || re.Starting == nil || !re.Starting.Equal(second) || q.scriptRun(re) != nil {
		t.Fatalf("reloaded: %+v", re)
	}
}

// restart is a boxd started again on the same queue, history and Incus. It
// hasn't polled yet.
func (r *queueRig) restart() *Watcher {
	r.t.Helper()
	q, err := OpenQueue(filepath.Join(r.dir, "queue"))
	if err != nil {
		r.t.Fatal(err)
	}
	w := newWatcher(r.t, filepath.Join(r.dir, "history"), r.f, r.c)
	w.Queue = q
	return w
}

// A job whose script may have run isn't cancelled or dropped as if it only
// waited, nor before boxd has listed the boxes. Once its box is gone it is lost.
func TestQueueRestoredJobWithBoxIsNotCancelled(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
	box, _, _ := strings.Cut(rep.Job, ".")
	it, _ := r.w.Queue.get(rep.Job)
	in := inst(box, "Frozen", "small", r.c.now())
	r.w.Queue.markScript(it, r.c.now().UTC(), boxUID(in))
	r.f.set(func() { r.f.ins = append(r.f.ins, in) })
	w := r.restart()
	if w.CancelQueued(rep.Job, "tyler") {
		t.Fatal("cancelled before boxd listed the boxes")
	}
	w.Poll(context.Background())
	if w.CancelQueued(rep.Job, "tyler") {
		t.Fatal("cancelled a job that may run in its box")
	}
	r.c.add(dash.QueueMaxAge + time.Minute)
	w.Poll(context.Background())
	if q := w.Queued(); len(q) != 1 {
		t.Fatalf("dropped while its box is there: %+v", q)
	}
	r.f.set(func() { r.f.ins = nil }) // the box reaped at its expiry
	w.Poll(context.Background())
	if q := w.Queued(); len(q) != 0 {
		t.Fatalf("still queued with its box gone: %+v", q)
	}
}

// A job whose start was cut short before its script is only waiting, and
// cancels.
func TestQueueRestoredJobWithoutBoxCancels(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
	it, _ := r.w.Queue.get(rep.Job)
	r.w.Queue.markStarting(it, r.c.now().UTC())
	w := r.restart()
	w.Poll(context.Background())
	if !w.CancelQueued(rep.Job, "tyler") {
		t.Fatal("a restored job with no box didn't cancel")
	}
}

// The same within one boxd: My PC paused the start before its script, and its
// box is still there.
func TestQueuePausedStartStillCancels(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
	box, _, _ := strings.Cut(rep.Job, ".")
	it, _ := r.w.Queue.get(rep.Job)
	r.w.Queue.markStarting(it, r.c.now().UTC())
	r.f.set(func() { r.f.ins = append(r.f.ins, inst(box, "Frozen", "small", r.c.now())) })
	r.poll()
	if !r.w.CancelQueued(rep.Job, "tyler") {
		t.Fatal("a paused start's job didn't cancel")
	}
}

// A queued job for the repo's box starts it when boxd has stopped it for
// idling: a stopped box already counts against the caps.
func TestQueueStartsAStoppedRepoBox(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	spec := small("widget", "quiet-otter")
	spec.New = false
	_, rep, _ := r.enqueue(spec, "B")
	r.f.set(func() {
		in := inst("widget", "Stopped", "small", r.c.now())
		in.Config[jobrun.ThrowawayStopKey] = jobrun.ThrowawayStopped
		r.f.ins = []Instance{in}
		r.f.cfg["user.agent-box.mode"] = "full"
	})
	r.poll()
	for i := 0; i < 200 && len(r.w.Queued()) != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := r.f.instance("widget")
	if len(r.w.Queued()) != 0 || got.Status != "Running" || got.Config[jobrun.ThrowawayStopKey] != "" {
		t.Fatalf("queued job %s didn't start the stopped box: %+v, calls=%v", rep.Job, got, r.f.cli)
	}
	if calls := strings.Join(r.f.cli, "\n"); !strings.HasPrefix(calls, "start widget\nfile push") {
		t.Fatalf("expected the box started before the snapshot push: %s", calls)
	}
}

// A queued job that ends up reusing an existing box of a different size writes
// that box's actual size and GPU flag into .meta (#128).
func TestQueueReuseWritesActualBoxSizeInMeta(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.memory": "24GiB", "limits.instances": "10"})
	spec := small("widget", "quiet-otter")
	spec.New = false
	spec.Size = "medium"
	spec.Meta = json.RawMessage(`{"v":1,"reason":"Run tests","command":"go test ./...","size":"medium","gpu":true,"source":{"commit":"` + queueSourceCommit + `","dirty":false,"snapshotCommit":"` + queueSnapshotCommit + `"}}`)
	_, rep, _ := r.enqueue(spec, "B")

	var pushedMeta []byte
	r.f.set(func() {
		r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())}
		r.f.cfg["user.agent-box.mode"] = "full"
		r.f.cliErr = func(args []string) error {
			if len(args) >= 5 && args[0] == "file" && strings.HasSuffix(args[4], ".meta") {
				pushedMeta, _ = os.ReadFile(args[3])
			}
			return nil
		}
	})
	r.poll()
	for i := 0; i < 200; i++ {
		if len(r.w.Queued()) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(r.w.Queued()) != 0 {
		t.Fatal("queued job never started")
	}
	var got struct {
		Size   string               `json:"size"`
		GPU    bool                 `json:"gpu"`
		Source *dash.SourceRevision `json:"source"`
		Setup  *dash.RunSetup       `json:"setup"`
	}
	if err := json.Unmarshal(pushedMeta, &got); err != nil {
		t.Fatalf("pushed meta %q: %v", pushedMeta, err)
	}
	if got.Size != "small" || got.GPU {
		t.Fatalf("pushed meta size=%q gpu=%v, want small/false", got.Size, got.GPU)
	}
	if got.Source == nil || got.Source.Commit != queueSourceCommit || got.Source.SnapshotCommit != queueSnapshotCommit || got.Source.Dirty == nil || *got.Source.Dirty {
		t.Fatalf("scheduler changed the source metadata: %s", pushedMeta)
	}
	// The run's timing line reads boxd's setup phases from here (#255).
	if got.Setup == nil || got.Setup.Box != "ready" || got.Setup.BoxMs < 0 || got.Setup.SyncMs < 0 {
		t.Fatalf("pushed meta setup = %+v, want a ready box", got.Setup)
	}
	if j, ok := r.w.QueuedView(rep.Job); !ok || j.Size != "small" || j.GPU || j.Kind != dash.KindGoTest {
		t.Fatalf("started view = %+v, ok=%v", j, ok)
	}
}

// A delete Incus refuses because an extend holds the box is retried, but only after reading the box
// again: the extend's hold, written meanwhile, keeps it (#187).
func TestQueueRechecksIdleRepoBoxBeforeARetriedDelete(t *testing.T) {
	r := idleRepoRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "2"})
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if args[0] != "delete" {
				return nil
			}
			r.f.ins[0].Config = maps.Clone(r.f.ins[0].Config)
			r.f.ins[0].Config[mode.HoldKey] = r.c.now().Add(10 * time.Minute).Format(time.RFC3339)
			r.f.cliErr = nil
			return errors.New(`Instance is busy running a "update" operation`)
		}
	})
	if code, rep, _ := r.enqueue(small("job", "quiet-otter"), "B"); code != 201 {
		t.Fatalf("enqueue: %d %+v", code, rep)
	}
	r.c.add(3 * time.Second)
	r.poll()
	if len(r.f.cli) != 1 {
		t.Fatalf("retried the delete of an extended box: %v", r.f.cli)
	}
	if q := r.w.Queued(); len(q) != 1 {
		t.Fatalf("queued: %+v", q)
	}
}

func TestQueueRecordsAndEnforcesRepoOrigin(t *testing.T) {
	aliceKey := strings.Repeat("a", 64)
	bobKey := strings.Repeat("b", 64)

	// Start with no room so Alice's, Bob's, and an originless repo-box job queue while utils doesn't exist yet.
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "1GiB", "limits.instances": "10"})

	aliceReq := small("utils", "alice")
	aliceReq.New = false
	aliceReq.CheckOrigin = true
	aliceReq.OriginKey = aliceKey
	code, aliceRep, eb := r.enqueue(aliceReq, "ALICE")
	if code != 201 || !strings.HasPrefix(aliceRep.Job, "utils.") {
		t.Fatalf("alice enqueue: %d %+v %+v", code, aliceRep, eb)
	}

	// Bob queues for the same box name with a different origin: boxd atomically switches Bob to a throwaway.
	bobReq := small("utils", "bob")
	bobReq.New = false
	bobReq.CheckOrigin = true
	bobReq.OriginKey = bobKey
	code, bobRep, eb := r.enqueue(bobReq, "BOB")
	if code != 201 || !strings.HasPrefix(bobRep.Job, "utils-") {
		t.Fatalf("bob enqueue = %d %+v %+v, want throwaway utils-*", code, bobRep, eb)
	}

	// An implicit originless repo run (CheckOrigin=true, OriginKey="") also gets a throwaway while Alice owns utils.
	noOriginReq := small("utils", "local")
	noOriginReq.New = false
	noOriginReq.CheckOrigin = true
	code, noOriginRep, eb := r.enqueue(noOriginReq, "LOCAL")
	if code != 201 || !strings.HasPrefix(noOriginRep.Job, "utils-") {
		t.Fatalf("originless enqueue = %d %+v %+v, want throwaway utils-*", code, noOriginRep, eb)
	}

	// Explicit --box (CheckOrigin=false, OriginKey="") bypasses origin checks.
	explicitReq := small("utils", "explicit")
	explicitReq.New = false
	code, explicitRep, eb := r.enqueue(explicitReq, "EXPLICIT")
	if code != 201 || !strings.HasPrefix(explicitRep.Job, "utils.") {
		t.Fatalf("explicit --box enqueue = %d %+v %+v, want utils.*", code, explicitRep, eb)
	}
	r.w.CancelQueued(explicitRep.Job, "test")

	// Invalid originKey is rejected.
	badReq := small("utils", "bad")
	badReq.New = false
	badReq.OriginKey = "not-a-sha256"
	if code, _, _ := r.enqueue(badReq, "BAD"); code != 400 {
		t.Fatalf("invalid originKey status = %d, want 400", code)
	}

	// Give the host room so Alice's queued job launches utils and stamps user.box.origin.
	r.f.set(func() { r.f.cfg["limits.memory"] = "16GiB" })
	r.c.add(3 * time.Second)
	r.poll()
	var launchCmd string
	for _, cmd := range r.f.cli {
		if strings.HasPrefix(cmd, "launch agent-base utils ") {
			launchCmd = cmd
			break
		}
	}
	if launchCmd == "" || !strings.Contains(launchCmd, jobrun.RepoOriginKey+"="+aliceKey) {
		t.Fatalf("launch utils cmd = %q (all cli: %v), want %s=%s", launchCmd, r.f.cli, jobrun.RepoOriginKey, aliceKey)
	}

	// Immediately after Alice starts — with NO intervening poll to refresh lastIns —
	// Bob and an originless repo must still see Alice's ownership and get throwaways.
	code, bobRepImmediate, eb := r.enqueue(bobReq, "BOB-IMMEDIATE")
	if code != 201 || !strings.HasPrefix(bobRepImmediate.Job, "utils-") {
		t.Fatalf("immediate bob enqueue = %d %+v %+v, want throwaway utils-*", code, bobRepImmediate, eb)
	}
	code, noOriginImmediate, eb := r.enqueue(noOriginReq, "LOCAL-IMMEDIATE")
	if code != 201 || !strings.HasPrefix(noOriginImmediate.Job, "utils-") {
		t.Fatalf("immediate originless enqueue = %d %+v %+v, want throwaway utils-*", code, noOriginImmediate, eb)
	}

	// Refresh lastIns with utils, then verify a later enqueue from Bob or originless also switches to a throwaway.
	r.c.add(3 * time.Second)
	r.poll()
	r.c.add(3 * time.Second)
	r.poll()
	code, bobRep2, eb := r.enqueue(bobReq, "BOB2")
	if code != 201 || !strings.HasPrefix(bobRep2.Job, "utils-") {
		t.Fatalf("second bob enqueue = %d %+v %+v, want throwaway utils-*", code, bobRep2, eb)
	}
	code, noOriginRep2, eb := r.enqueue(noOriginReq, "LOCAL2")
	if code != 201 || !strings.HasPrefix(noOriginRep2.Job, "utils-") {
		t.Fatalf("second originless enqueue = %d %+v %+v, want throwaway utils-*", code, noOriginRep2, eb)
	}

	// Even if a conflicting repo-box job bypassed enqueue checks (direct-run race),
	// startJob refuses to reuse Alice's box rather than overwriting her checkout.
	raced, err := r.w.Queue.Add(bobReq, strings.NewReader("RACED"), r.c.now())
	if err != nil {
		t.Fatal(err)
	}
	r.w.Enqueued(raced)
	r.c.add(3 * time.Second)
	r.poll()
	for _, cmd := range r.f.cli {
		if strings.Contains(cmd, raced.Job) && strings.Contains(cmd, "utils/work/.box/") {
			t.Fatalf("raced job pushed into Alice's box: %q", cmd)
		}
	}
}

// boxd says it carries a queued job's user, and starts that job's command
// as ubuntu; a job without it starts as root, as before (#317).
func TestQueueCarriesUser(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	if !r.w.State().QueueUser {
		t.Fatal("state doesn't say this boxd carries user")
	}
	for _, user := range []bool{true, false} {
		r.f.set(func() { r.f.cli = nil })
		req := small("widget", "quiet-otter")
		req.User = user
		if code, rep, eb := r.enqueue(req, "BUNDLE"); code != 201 {
			t.Fatalf("enqueue: %d %+v %+v", code, rep, eb)
		}
		r.poll()
		var start string
		for _, c := range r.f.cli {
			if strings.Contains(c, "-- bash -lc ") {
				start = c
			}
		}
		if start == "" || strings.Contains(start, "setpriv --reuid=ubuntu") != user {
			t.Errorf("user %v: start = %.300q", user, start)
		}
	}
}

// A queued job starts with its repo's shared history, which its bundle may lean on, also after a
// boxd restart (#723).
func TestQueueCarriesHistoryKey(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	if !r.w.State().QueueHistory {
		t.Fatal("state doesn't say this boxd carries a history key")
	}
	req := small("widget", "quiet-otter")
	req.HistoryKey = "not a key"
	if code, _, _ := r.enqueue(req, "BUNDLE"); code != 400 {
		t.Errorf("a bad key: %d, want 400", code)
	}
	req.HistoryKey = strings.Repeat("ab", 32)
	code, rep, eb := r.enqueue(req, "BUNDLE")
	if code != 201 {
		t.Fatalf("enqueue: %d %+v %+v", code, rep, eb)
	}
	q, err := OpenQueue(r.w.Queue.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := q.get(rep.Job); !ok || got.HistoryKey != req.HistoryKey {
		t.Errorf("after reopening: %+v, %v", got, ok)
	}
	r.poll()
	if cli := strings.Join(r.f.cli, "\n"); !strings.Contains(cli, jobrun.HistoryDir(req.HistoryKey)) {
		t.Errorf("the start script doesn't name the shared history: %.600q", cli)
	}
}

// A queued job's user survives boxd restarting: it is in the queue's file,
// which a new boxd reads back (#521).
func TestQueueKeepsUserAcrossARestart(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "1GiB", "limits.instances": "10"})
	req := small("widget", "quiet-otter")
	req.User = true
	code, rep, eb := r.enqueue(req, "BUNDLE")
	if code != 201 {
		t.Fatalf("enqueue: %d %+v %+v", code, rep, eb)
	}
	q, err := OpenQueue(r.w.Queue.dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := q.get(rep.Job)
	if !ok || !got.User {
		t.Fatalf("after reopening: %+v, %v", got, ok)
	}
}
