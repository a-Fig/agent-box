package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

func TestCloudUsageAndPause(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	_, ch, cancel := r.w.Subscribe()
	defer cancel()
	next := func() dash.CloudState {
		t.Helper()
		select {
		case e := <-ch:
			if e.Name != dash.EventCloud {
				t.Fatalf("event %s, want cloud", e.Name)
			}
			return e.Data.(dash.CloudState)
		default:
			t.Fatal("no cloud event")
		}
		return dash.CloudState{}
	}

	body := `{"host":{"name":"modal","kind":"modal","mode":"function","running":1,"maxConcurrent":4,
		"budget":{"month":"2026-11","spentUSD":3.12,"runningUSD":0.04,"capUSD":25,"creditUSD":30,"warnAt":0.75},
		"reportedBy":"spoofed"},"controller":{"day":"2026-11-27","requests":2412,"limit":100000}}`
	if code, b := r.post("/api/cloud/usage", body); code != http.StatusNoContent {
		t.Fatalf("usage: %d %s", code, b)
	}
	ev := next()
	if len(ev.Cloud) != 1 || ev.Cloud[0].Running != 1 || ev.Cloud[0].Budget.CapUSD != 25 || ev.Controller.Requests != 2412 {
		t.Fatalf("event %+v", ev)
	}
	st := r.w.State()
	if len(st.Cloud) != 1 || st.Cloud[0].ReportedAt != t0 || st.Cloud[0].ReportedBy != "owner@example.com" || st.CloudPaused {
		t.Fatalf("state %+v", st.Cloud)
	}
	// A later report replaces the host's, and a controller-only report keeps the hosts.
	r.post("/api/cloud/usage", `{"host":{"name":"modal","kind":"modal","running":3,"maxConcurrent":4}}`)
	next()
	r.post("/api/cloud/usage", `{"controller":{"day":"2026-11-27","requests":2500,"limit":100000}}`)
	ev = next()
	if len(ev.Cloud) != 1 || ev.Cloud[0].Running != 3 || ev.Cloud[0].Budget != nil || ev.Controller.Requests != 2500 {
		t.Fatalf("after replace %+v", ev)
	}

	// An overflow host's report is kept beside them (#910).
	if code, b := r.post("/api/cloud/usage", `{"overflow":{"id":"laptop","name":"Laptop","asleep":true,"memFree":5,"reportedBy":"spoofed"}}`); code != http.StatusNoContent {
		t.Fatalf("overflow: %d %s", code, b)
	}
	if ev = next(); len(ev.Overflow) != 1 || len(ev.Cloud) != 1 {
		t.Fatalf("after an overflow report %+v", ev)
	}
	if o := r.w.State().Overflow; len(o) != 1 || !o[0].Asleep || o[0].MemFree != 5 || o[0].ReportedAt != t0 || o[0].ReportedBy != "owner@example.com" {
		t.Fatalf("state's overflow hosts %+v", o)
	}

	for _, bad := range []string{
		`{}`,
		`{"overflow":{"name":"x"}}`,
		`{"overflow":{"id":"x","name":"x","memFree":-1}}`,
		`not json`,
		`{"host":{"kind":"modal"}}`,
		`{"host":{"name":"x","kind":"modal","mode":"vm"}}`,
		`{"host":{"name":"x","kind":"modal","running":-1}}`,
		`{"host":{"name":"x","kind":"modal","budget":{"spentUSD":-2}}}`,
		`{"host":{"name":"x","kind":"modal","budget":{"warnAt":1.5}}}`,
		`{"controller":{"requests":-1}}`,
		`{"job":{"key":"r/1/2026-11-27T10:00:00Z","id":"1","box":"r","machine":"pc","state":"running","startedAt":"2026-11-27T10:00:00Z"}}`,
		`{"host":{"name":"` + strings.Repeat("x", 20<<10) + `","kind":"modal"}}`,
	} {
		if code, b := r.post("/api/cloud/usage", bad); code != http.StatusBadRequest {
			t.Fatalf("%.40s: %d %s", bad, code, b)
		}
	}
	// No control header, no control.
	req, _ := http.NewRequest("POST", r.srv.URL+"/api/cloud/pause", strings.NewReader(`{"paused":true}`))
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("pause without the header: %v %v", resp, err)
	}

	code, b := r.post("/api/cloud/pause", `{"paused":true}`)
	var got dash.CloudState
	json.Unmarshal(b, &got)
	if code != 200 || !got.CloudPaused || len(got.Cloud) != 1 {
		t.Fatalf("pause: %d %s", code, b)
	}
	if !next().CloudPaused || !r.w.State().CloudPaused {
		t.Fatal("pause not announced")
	}
	// Pausing again changes nothing, so nothing is announced or recorded.
	r.post("/api/cloud/pause", `{"paused":true}`)
	select {
	case e := <-ch:
		t.Fatalf("event %s for no change", e.Name)
	default:
	}
	r.post("/api/cloud/pause", `{"paused":false}`)
	if next().CloudPaused || r.w.State().CloudPaused {
		t.Fatal("resume not announced")
	}
	if got := r.controls(); got != "cloud pause cloud:owner@example.com,cloud resume cloud:owner@example.com" {
		t.Fatalf("controls recorded: %s", got)
	}
}

// A cloud host's jobs (#753): listed from their start's report to their end's, with what the start
// said of them, and lost once their host says it runs nothing.
func TestCloudJobs(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	job := func(n int, state string) dash.Job {
		id := fmt.Sprintf("20261127-1000%02d-00aa", n)
		j := dash.Job{ID: id, Box: "repo", Machine: dash.CloudMachine + "modal", State: state, StartedAt: t0.Add(time.Duration(n) * time.Second)}
		j.Key = dash.JobKey(j.Box, j.ID, j.StartedAt)
		if state != dash.JobRunning {
			j.EndedAt = &t0
		}
		return j
	}
	post := func(j dash.Job) {
		t.Helper()
		b, _ := json.Marshal(dash.CloudUsageBody{Job: &j})
		if code, b := r.post("/api/cloud/usage", string(b)); code != http.StatusNoContent {
			t.Fatalf("job report: %d %s", code, b)
		}
	}
	get := func(key string) dash.Job {
		t.Helper()
		for _, j := range r.w.State().Jobs {
			if j.Key == key {
				if one, ok := r.w.Job(key); !ok || one.State != j.State {
					t.Fatalf("Job(%s) = %+v, %v", key, one, ok)
				}
				return j
			}
		}
		t.Fatalf("no job %s", key)
		return dash.Job{}
	}

	a, b := job(1, dash.JobRunning), job(2, dash.JobRunning)
	a.Command, a.Reason, a.Size = "go test ./...", "The whole suite.", "medium"
	post(a)
	post(b)
	if j := get(a.Key); j.State != dash.JobRunning || j.Kind != dash.KindGoTest || j.Machine != "cloud/modal" {
		t.Fatalf("started: %+v", j)
	}
	end, exit := job(1, dash.JobDone), 3
	end.Exit, end.Tail = &exit, "FAIL"
	post(end)
	post(a) // a start that comes late doesn't bring it back
	if j := get(a.Key); j.State != dash.JobDone || *j.Exit != 3 || j.Tail != "FAIL" || j.Command != a.Command || j.Size != "medium" {
		t.Fatalf("ended: %+v", j)
	}

	idle := `{"host":{"name":"modal","kind":"modal","running":0,"maxConcurrent":4}}`
	r.post("/api/cloud/usage", idle)
	if j := get(b.Key); j.State != dash.JobRunning {
		t.Fatalf("lost to a probe from before its start: %+v", j)
	}
	r.c.add(3 * time.Minute)
	r.post("/api/cloud/usage", strings.Replace(idle, `"modal"`, `"other"`, 1))
	if j := get(b.Key); j.State != dash.JobRunning {
		t.Fatalf("lost to another host's report: %+v", j)
	}
	r.post("/api/cloud/usage", idle)
	if j := get(b.Key); j.State != dash.JobLost || j.EndedAt == nil {
		t.Fatalf("still running on a host that runs nothing: %+v", j)
	}
	if j := get(a.Key); j.State != dash.JobDone {
		t.Fatalf("an ended job changed: %+v", j)
	}
	post(job(2, dash.JobDone))
	if j := get(b.Key); j.State != dash.JobDone {
		t.Fatalf("its real end came later: %+v", j)
	}

	// They have their own 50 in the state, and the history has them all (#846).
	pc := job(0, dash.JobDone)
	pc.Machine = "pc"
	r.w.Hist.Record(record{Type: recJobEnd, At: *pc.EndedAt, Job: &pc})
	for n := 3; n < 3+dash.FinishedInState; n++ {
		post(job(n, dash.JobDone))
	}
	if n := len(r.w.State().Jobs); n != dash.FinishedInState+1 {
		t.Fatalf("%d jobs in the state, want %d of the cloud's and the PC's one", n, dash.FinishedInState)
	}
	get(pc.Key)
	page := func(query string) dash.JobsPage {
		t.Helper()
		resp, err := http.Get(r.srv.URL + "/api/jobs?" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p dash.JobsPage
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := page("machine=cloud/modal")
	older := page("machine=cloud/modal&before=" + url.QueryEscape(first.Jobs[len(first.Jobs)-1].Key))
	if len(first.Jobs) != 50 || !first.More || len(older.Jobs) != 2 || older.Jobs[1].Key != a.Key || older.Jobs[1].Tail != "FAIL" || older.More {
		t.Fatalf("pages of %d and %d: %+v", len(first.Jobs), len(older.Jobs), older)
	}
	if p := page("machine=pc"); len(p.Jobs) != 1 || p.Jobs[0].Key != pc.Key {
		t.Fatalf("the PC's: %+v", p.Jobs)
	}
	// Nothing about a box here, or the PC's charts, counts them.
	if j, ok := r.w.Hist.JobByID("repo", a.ID); ok {
		t.Fatalf("a job of the PC's box: %+v", j)
	}
	h, n := r.w.Hist.Range(dash.RangeDay, Live{}), 0
	for _, b := range h.Buckets {
		n += b.Jobs.ByKind[dash.KindGoTest] + b.Jobs.ByKind[dash.KindOther] + b.Jobs.ByKind[""]
	}
	if n != 1 || h.RunTimes.All.Jobs > 1 {
		t.Fatalf("%d jobs counted, %d timed, want the PC's one", n, h.RunTimes.All.Jobs)
	}
}

// A restart of boxd forgets no cloud job (#846): one still running can end after it, and one whose
// host never reports again is lost once it can't still run.
func TestCloudJobsSurviveARestart(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	job := func(id string) dash.Job {
		return dash.Job{Key: dash.JobKey("repo", id, t0), ID: id, Box: "repo", Machine: dash.CloudMachine + "modal",
			State: dash.JobRunning, StartedAt: t0, Command: "go test ./..."}
	}
	exit := 0
	done, runs, stuck := job("done"), job("runs"), job("stuck")
	for _, j := range []dash.Job{done, runs, stuck} {
		r.w.ReportCloud(dash.CloudUsageBody{Job: &j}, "")
	}
	end := func(j dash.Job) dash.Job {
		at := t0.Add(time.Minute)
		j.State, j.Exit, j.EndedAt, j.Command = dash.JobDone, &exit, &at, ""
		return j
	}
	done = end(done)
	r.w.ReportCloud(dash.CloudUsageBody{Job: &done}, "")

	w := newWatcher(t, filepath.Join(r.dir, "history"), r.f, r.c)
	w.Poll(context.Background())
	state := func(w *Watcher, key string) string {
		j, ok := w.Job(key)
		if !ok {
			t.Fatalf("no job %s", key)
		}
		return j.State
	}
	if got := state(w, done.Key) + state(w, runs.Key) + state(w, stuck.Key); got != "donerunningrunning" {
		t.Fatalf("after a restart: %s", got)
	}
	if _, err := w.CancelJob(context.Background(), runs.Key, ""); err != errJobGone {
		t.Fatalf("cancel of a cloud job: %v", err)
	}
	runs = end(runs)
	w.ReportCloud(dash.CloudUsageBody{Job: &runs}, "")
	if j, _ := w.Job(runs.Key); j.State != dash.JobDone || j.Command != "go test ./..." {
		t.Fatalf("ended after the restart: %+v", j)
	}

	r.c.add(cloudJobMax)
	w = newWatcher(t, filepath.Join(r.dir, "history"), r.f, r.c)
	if n := len(w.State().Jobs); n != 3 || state(w, stuck.Key) != dash.JobLost {
		t.Fatalf("%d jobs, the stuck one %s", n, state(w, stuck.Key))
	}
	// Its real end was the day before it was called lost, and still wins after another restart.
	stuck = end(stuck)
	w.ReportCloud(dash.CloudUsageBody{Job: &stuck}, "")
	w = newWatcher(t, filepath.Join(r.dir, "history"), r.f, r.c)
	if got := state(w, stuck.Key); got != dash.JobDone {
		t.Fatalf("the real end was lost: %s", got)
	}
}

func TestCloudReportsAreBounded(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	for i := range dash.MaxCloudHosts {
		if code, b := r.post("/api/cloud/usage", fmt.Sprintf(`{"host":{"name":"c%d","kind":"modal"}}`, i)); code != http.StatusNoContent {
			t.Fatalf("host %d: %d %s", i, code, b)
		}
	}
	if code, _ := r.post("/api/cloud/usage", `{"host":{"name":"one-more","kind":"modal"}}`); code != http.StatusBadRequest {
		t.Fatalf("past the bound: %d", code)
	}
	if code, _ := r.post("/api/cloud/usage", `{"host":{"name":"c0","kind":"modal","running":1}}`); code != http.StatusNoContent {
		t.Fatalf("a known host at the bound: %d", code)
	}
	if st := r.w.State(); len(st.Cloud) != dash.MaxCloudHosts || st.Cloud[0].Name != "c0" {
		t.Fatalf("hosts %d", len(st.Cloud))
	}
}

// Reports, pauses and state reads at once, for -race.
func TestCloudConcurrent(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			r.w.ReportCloud(dash.CloudUsageBody{Host: &dash.CloudHost{Name: fmt.Sprint("c", i%3), Kind: "modal", Budget: &dash.CloudBudget{SpentUSD: float64(i)}}}, "t")
			r.w.PauseCloud(i%2 == 0, "t")
			r.w.State()
		})
	}
	wg.Wait()
}

// With a fleet controller, the page's switch sets the controller's pause, and boxd mirrors the
// controller's (docs/dashboard-cloud.md).
func TestCloudPauseThroughController(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	cs := httptest.NewServer(ms)
	defer cs.Close()
	host := &controller.Client{URL: cs.URL, Token: "host-secret"}
	r.srv.Close()
	r.srv = httptest.NewServer((&Server{W: r.w, Controller: host}).Handler())
	t.Cleanup(r.srv.Close)

	code, b := r.post("/api/cloud/pause", `{"paused":true}`)
	if code != 200 || !r.w.State().CloudPaused {
		t.Fatalf("pause: %d %s", code, b)
	}
	if p, err := host.CloudPause(context.Background()); err != nil || !p.Paused || p.By != "owner@example.com" {
		t.Fatalf("controller pause = %+v, %v", p, err)
	}

	// A controller that refuses leaves both pauses as they were.
	r.srv.Close()
	r.srv = httptest.NewServer((&Server{W: r.w, Controller: &controller.Client{URL: cs.URL, Token: "wrong"}}).Handler())
	t.Cleanup(r.srv.Close)
	code, b = r.post("/api/cloud/pause", `{"paused":false}`)
	var e dash.ErrorBody
	json.Unmarshal(b, &e)
	if code != http.StatusBadGateway || e.Code != dash.CodeController || !r.w.State().CloudPaused {
		t.Fatalf("refused resume: %d %s", code, b)
	}
	if p, _ := host.CloudPause(context.Background()); !p.Paused {
		t.Fatal("controller resumed")
	}

	// A resume pressed on the Cloudflare page reaches boxd through the mirror, recorded as by
	// whoever the controller says pressed it.
	if _, err := host.SetCloudPause(context.Background(), false, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { SyncFleet(ctx, r.w, host, time.Hour); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for r.w.State().CloudPaused && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if r.w.State().CloudPaused {
		t.Fatal("the mirror didn't resume")
	}
	if got := r.controls(); got != "cloud pause cloud:owner@example.com,cloud resume cloud:owner@example.com" {
		t.Fatalf("controls recorded: %s", got)
	}
}

// With a fleet controller, the page changes the tier list and turns hosts off on the controller,
// with this host's token and as the owner who pressed it, and boxd mirrors both (#568).
func TestFleetThroughController(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	if code, b := r.post("/api/hosts/pc/off", `{"off":true}`); code != http.StatusNotFound || !strings.Contains(string(b), dash.CodeNoManager) {
		t.Fatalf("without a controller: %d %s", code, b)
	}
	ctx := context.Background()
	cs := httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"})
	defer cs.Close()
	host := &controller.Client{URL: cs.URL, Token: "host-secret"}
	serve := func(c *controller.Client) {
		r.srv.Close()
		r.srv = httptest.NewServer((&Server{W: r.w, Controller: c}).Handler())
		t.Cleanup(r.srv.Close)
	}
	serve(host)

	if code, b := r.post("/api/fleet/priorities", `{"hosts":{"pc":2,"modal":-1}}`); code != 200 {
		t.Fatalf("order: %d %s", code, b)
	}
	code, b := r.post("/api/hosts/modal/off", `{"off":true}`)
	var got controller.HostOffChange
	if json.Unmarshal(b, &got); code != 200 || got.Off == nil || !*got.Off || got.At == nil {
		t.Fatalf("off: %d %s", code, b)
	}
	f, err := host.Fleet(ctx)
	if err != nil || f.Priorities.Hosts["pc"] != 2 || f.Priorities.By != "owner@example.com" || f.Off["modal"].By != "owner@example.com" {
		t.Fatalf("the controller has %+v, %v", f, err)
	}
	st := r.w.State()
	if st.Priorities == nil || st.Priorities.Hosts["modal"] != -1 || st.HostsOff["modal"].By != "owner@example.com" {
		t.Fatalf("the page has %+v, %+v", st.Priorities, st.HostsOff)
	}
	if code, b := r.post("/api/hosts/daytona/limits", `{"capUSD":40,"by":"someone"}`); code != 200 {
		t.Fatalf("limits: %d %s", code, b)
	}
	st = r.w.State()
	if l := st.HostLimits["daytona"]; l.CapUSD == nil || *l.CapUSD != 40 || l.By != "owner@example.com" || l.At == nil {
		t.Fatalf("the page has %+v", st.HostLimits)
	}
	if _, fs, err := readFleet(ctx, host); err != nil || len(fs.HostLimits) != 1 {
		t.Errorf("readFleet = %+v, %v", fs, err)
	}
	// It is the controller's own, so boxd doesn't send it back.
	if sent := controller.TrimState(st); sent.Priorities != nil || sent.HostsOff != nil || sent.HostLimits != nil {
		t.Errorf("published %+v, %+v", sent.Priorities, sent.HostsOff)
	}

	// What can't be saved changes nothing here: a bad body, a value the controller refuses, its
	// token, and one from before On/Off.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	for _, tc := range []struct {
		c          *controller.Client
		path, body string
		status     int
		msg        string
	}{
		{host, "/api/hosts/pc/off", `{}`, 400, "{off}"},
		{host, "/api/hosts/PC/off", `{"off":true}`, 400, "host ID"},
		{host, "/api/hosts/daytona/limits", `{"capUSD":-1}`, 400, "capUSD"},
		{host, "/api/hosts/daytona/limits", `{"capUSD":"x"}`, 400, ""},
		{host, "/api/fleet/priorities", `{"hosts":{"pc":999999}}`, 400, "priorit"},
		{host, "/api/fleet/priorities", `{}`, 400, "hosts"},
		{host, "/api/fleet/priorities", `{"hosts":{"pc":null}}`, 400, "number"},
		{&controller.Client{URL: cs.URL, Token: "wrong"}, "/api/hosts/pc/off", `{"off":true}`, 502, "didn't take the change"},
		{&controller.Client{URL: old.URL, Token: "host-secret"}, "/api/hosts/pc/off", `{"off":true}`, 502, "too old"},
	} {
		serve(tc.c)
		if code, b := r.post(tc.path, tc.body); code != tc.status || !strings.Contains(string(b), tc.msg) {
			t.Errorf("%s %s: %d %s, want %d %q", tc.path, tc.body, code, b, tc.status, tc.msg)
		}
	}
	if st := r.w.State(); len(st.HostsOff) != 1 || len(st.Priorities.Hosts) != 2 {
		t.Errorf("after refusals the page has %+v, %+v", st.Priorities, st.HostsOff)
	}

	// Turned on elsewhere, it reaches boxd through the mirror. A controller that can't give the
	// list still gives the pause, and what the page has stays.
	if _, err := host.SetHostOff(ctx, "modal", false, ""); err != nil {
		t.Fatal(err)
	}
	if _, st, err := readFleet(ctx, host); err != nil || len(st.HostsOff) != 0 || st.Priorities.Hosts["pc"] != 2 {
		t.Errorf("readFleet = %+v, %v", st, err)
	}
	noFleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/v1/fleet" {
			http.Error(w, `{"error":"internal","message":"Can't read the saved priorities."}`, 500)
			return
		}
		w.Write([]byte(`{"paused":true}`))
	}))
	defer noFleet.Close()
	if p, st, err := readFleet(ctx, &controller.Client{URL: noFleet.URL, Token: "x"}); err != nil || st != nil || !p.Paused {
		t.Errorf("with no list: %+v, %+v, %v", p, st, err)
	}
}
