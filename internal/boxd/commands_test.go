package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

func TestAllowedCommand(t *testing.T) {
	key := "/api/jobs/w%2Fw.20261124-175900-ab12%2F2026-11-24T17:59:00Z/cancel"
	for _, tc := range []struct {
		method, path, want string
	}{
		{"POST", "/api/mode", "/api/mode"},
		{"POST", "/api/machine/name", "/api/machine/name"},
		{"POST", "/api/machine/updates", "/api/machine/updates"},
		{"POST", "/api/machine/updates/back", "/api/machine/updates/back"},
		{"POST", "/api/machine/history", "/api/machine/history"},
		{"POST", "/api/updates/check", "/api/updates/check"},
		{"POST", key, key},
		{"POST", "/api/queue/w.20261124-175900-ab12/cancel", "/api/queue/w.20261124-175900-ab12/cancel"},
		{"POST", "/api/queue/w-2.20261124-175900-ab12/front", "/api/queue/w-2.20261124-175900-ab12/front"},
		{"POST", "/api/queue/%77.20261124-175900-ab12/front", "/api/queue/w.20261124-175900-ab12/front"},
		{"POST", "/api/boxes/w/delete", "/api/boxes/w/delete"},
		{"POST", "/api/boxes/w-2/extend", "/api/boxes/w-2/extend"},
		{"POST", "/api/boxes/w/claim", "/api/boxes/w/claim"},
		{"POST", "/api/boxes/w/evict-idle", "/api/boxes/w/evict-idle"},
		{"POST", "/api/boxes/w/evict-kept", "/api/boxes/w/evict-kept"},
		{"POST", "/api/boxes/w/pool-expiry", "/api/boxes/w/pool-expiry"},
		// An escaped plain name is the same box.
		{"POST", "/api/boxes/%77/delete", "/api/boxes/w/delete"},

		// Other methods.
		{"GET", "/api/mode", ""},
		{"PUT", "/api/mode", ""},
		{"post", "/api/mode", ""},
		// Unknown or non-control paths.
		{"POST", "/api/state", ""},
		{"POST", "/api/queue", ""},
		{"POST", "/api/refusals", ""},
		{"POST", "/api/cloud/pause", ""},
		{"POST", "/", ""},
		{"POST", "", ""},
		{"POST", "api/mode", ""},
		{"POST", "/API/mode", ""},
		{"POST", "/api/mode/", ""},
		{"POST", "/api//mode", ""},
		{"POST", "/api/mode?x=1", ""},
		{"POST", "/api/mode#x", ""},
		{"POST", "https://evil.example/api/mode", ""},
		// Names that aren't one box.
		{"POST", "/api/boxes/../mode", ""},
		{"POST", "/api/boxes/..%2Fmode/delete", ""},
		{"POST", "/api/boxes/w%2Fdelete/extend", ""},
		{"POST", "/api/boxes/W/delete", ""},
		{"POST", "/api/boxes//delete", ""},
		{"POST", "/api/boxes/%zz/delete", ""},
		{"POST", "/api/boxes/w%00/delete", ""},
		{"POST", "/api/boxes/w/delete/x", ""},
		// Keys that aren't box/id/started.
		{"POST", "/api/jobs/w/cancel", ""},
		{"POST", "/api/jobs/w%2F..%2Fx/cancel", ""},
		{"POST", "/api/jobs/w%2Fx/cancel", ""},
		{"POST", "/api/jobs/..%2Fx%2Fy/cancel", ""},
		{"POST", "/api/jobs/w%2Fx%0A%2Fy/cancel", ""},
		{"POST", "/api/jobs/w/x/y/cancel", ""},
		// Names that aren't one queued job.
		{"POST", "/api/queue/w/cancel", ""},
		{"POST", "/api/queue/w.x/cancel", ""},
		{"POST", "/api/queue/W.20261124-175900-ab12/cancel", ""},
		{"POST", "/api/queue/w.20261124-175900-ab12%2F../cancel", ""},
		{"POST", "/api/queue/w.20261124-175900-ab12/start", ""},
	} {
		got, ok := allowedCommand(tc.method, tc.path)
		if ok != (tc.want != "") || got != tc.want {
			t.Errorf("allowedCommand(%q, %q) = %q, %v; want %q", tc.method, tc.path, got, ok, tc.want)
		}
	}
}

func TestPollInterval(t *testing.T) {
	for sec, want := range map[int]time.Duration{-1: 30 * time.Second, 0: 30 * time.Second, 1: 3 * time.Second, 3: 3 * time.Second, 30: 30 * time.Second, 3600: 60 * time.Second} {
		if got := pollInterval(sec); got != want {
			t.Errorf("pollInterval(%d) = %s, want %s", sec, got, want)
		}
	}
}

// commandQueue is the Worker's side of the controls: it hands out what was queued for
// a host once and keeps the results posted back.
type commandQueue struct {
	pollSec int
	mu      sync.Mutex
	waiting []controller.Command
	results map[string]controller.CommandResult
}

func (q *commandQueue) add(cmd controller.Command) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if cmd.ID == "" {
		cmd.ID = fmt.Sprintf("c-%d", len(q.waiting))
	}
	q.waiting = append(q.waiting, cmd)
	return cmd.ID
}

func (q *commandQueue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer host-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/hosts/pc/commands" {
		writeJSON(w, http.StatusOK, controller.CommandsResponse{PollSec: q.pollSec, Commands: q.waiting})
		q.waiting = nil
		return
	}
	id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/hosts/pc/commands/"), "/result")
	var res controller.CommandResult
	if !ok || r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&res) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if q.results == nil {
		q.results = map[string]controller.CommandResult{}
	}
	q.results[id] = res
	w.WriteHeader(http.StatusNoContent)
}

// commandRig is a CommandPoller on a commandQueue and boxd's real handler,
// behind Owners, over a fake Incus.
type commandRig struct {
	*queueRig
	queue  *commandQueue
	poller *CommandPoller
	logs   []string
}

func newCommandRig(t *testing.T) *commandRig {
	r := &commandRig{
		queueRig: newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB"}),
		queue:    &commandQueue{pollSec: 30},
	}
	owners := []string{"owner@example.com"}
	r.poller = &CommandPoller{
		Client:  &controller.Client{URL: "https://ctrl.test", Token: "host-secret", HTTP: &http.Client{Transport: handlerTransport{r.queue}}},
		HostID:  "pc",
		Handler: Owners(owners, (&Server{W: r.w}).Handler()),
		Owners:  owners,
		Logf:    func(f string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(f, a...)) },
	}
	r.poller.owners = ownerSet(owners)
	return r
}

func (r *commandRig) result(id string) (controller.CommandResult, dash.ErrorBody) {
	r.t.Helper()
	res, ok := r.queue.results[id]
	if !ok {
		r.t.Fatalf("no result for %s; logs %v", id, r.logs)
	}
	var eb dash.ErrorBody
	json.Unmarshal(res.Body, &eb)
	return res, eb
}

func TestCommandPollerRunsControls(t *testing.T) {
	r := newCommandRig(t)
	var fixture controller.CommandsResponse
	if err := json.Unmarshal(readControllerFixture(t, "commands.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	mode := fixture.Commands[0] // POST /api/mode {"mode":"shared"} by owner@example.com
	mode.By = "Owner@Example.com"
	mode.CreatedAt = t0
	r.queue.add(mode)
	notOwner := r.queue.add(controller.Command{Method: "POST", Path: "/api/mode", Body: json.RawMessage(`{"mode":"my-pc"}`), By: "stranger@example.com"})
	notControl := r.queue.add(controller.Command{Method: "POST", Path: "/api/queue", Body: json.RawMessage(`{}`), By: "owner@example.com"})
	getMode := r.queue.add(controller.Command{Method: "GET", Path: "/api/mode", By: "owner@example.com"})
	badBody := r.queue.add(controller.Command{Method: "POST", Path: "/api/mode", Body: json.RawMessage(`{"mode":"bored"}`), By: "owner@example.com"})
	noBody := r.queue.add(controller.Command{Method: "POST", Path: "/api/boxes/nope/extend", By: "owner@example.com"})
	cliBefore := len(r.f.cli)

	wait, err := r.poller.pollOnce(context.Background())
	if err != nil || wait != defaultCommandPoll {
		t.Fatalf("pollOnce() = %s, %v", wait, err)
	}

	// The mode control ran through the real handler, from the device "cloudflare".
	res, _ := r.result(mode.ID)
	var m dash.Machine
	if err := json.Unmarshal(res.Body, &m); err != nil || res.Status != http.StatusAccepted || m.ModeRequested == nil || m.ModeRequested.Mode != "shared" || m.ModeRequested.By != "cloudflare" {
		t.Fatalf("mode result = %d %s", res.Status, res.Body)
	}
	var modeWrites []string
	for _, c := range r.f.cli[cliBefore:] {
		if strings.Contains(c, "mode-request=") {
			modeWrites = append(modeWrites, c)
		}
	}
	if len(modeWrites) != 1 || !strings.Contains(modeWrites[0], `"mode":"shared"`) || !strings.Contains(modeWrites[0], `"by":"cloudflare"`) {
		t.Fatalf("mode requests written: %v", modeWrites)
	}
	var acts []string
	for _, rec := range readEvents(t, r.dir+"/history") {
		if rec.Type == recControl {
			acts = append(acts, rec.Control.Action+":"+rec.Control.By)
		}
	}
	if strings.Join(acts, ",") != "mode shared:cloudflare" {
		t.Fatalf("controls recorded: %v", acts)
	}

	// Failed checks are 403 and run nothing.
	for _, id := range []string{notOwner, notControl, getMode} {
		if res, eb := r.result(id); res.Status != http.StatusForbidden || eb.Code != dash.CodeForbidden {
			t.Fatalf("%s result = %d %s, want 403", id, res.Status, res.Body)
		}
	}
	// The handler's own validation and errors come back as they are.
	if res, eb := r.result(badBody); res.Status != http.StatusBadRequest || eb.Code != dash.CodeBadRequest {
		t.Fatalf("bad mode result = %d %s", res.Status, res.Body)
	}
	if res, _ := r.result(noBody); res.Status != http.StatusBadRequest {
		t.Fatalf("empty-body extend = %d %s, want 400 (createdAt names the box)", res.Status, res.Body)
	}
	for _, l := range r.logs {
		if strings.Contains(l, "host-secret") {
			t.Fatalf("token logged: %s", l)
		}
	}
}

func TestCommandPollerCancelsJob(t *testing.T) {
	r := newCommandRig(t)
	created := t0.Add(-time.Hour)
	r.f.set(func() {
		r.f.ins = []Instance{inst("w", "Running", "small", created)}
		r.f.jobs["w"] = []fakeJob{{name: "w.20261124-175900-ab12", state: "running", log: "x", meta: metaJSON}}
	})
	r.poll()
	key := dash.JobKey("w", "20261124-175900-ab12", t0.Add(-time.Minute))
	id := r.queue.add(controller.Command{Method: "POST", Path: "/api/jobs/" + strings.ReplaceAll(key, "/", "%2F") + "/cancel", By: "owner@example.com"})
	if _, err := r.poller.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, _ := r.result(id)
	var j dash.Job
	if json.Unmarshal(res.Body, &j); res.Status != 200 || j.Result() != dash.ResultCancelled {
		t.Fatalf("cancel result = %d %s", res.Status, res.Body)
	}
	if !strings.Contains(r.f.cancel, "cancelled from the dashboard by cloudflare") {
		t.Fatalf("cancel script:\n%s", r.f.cancel)
	}
}

func TestResultBody(t *testing.T) {
	if b := resultBody(nil); b != nil {
		t.Fatalf("empty reply = %s", b)
	}
	if b := resultBody([]byte(" {\"id\": \"pc\"}\n")); string(b) != `{"id":"pc"}` {
		t.Fatalf("small JSON = %s", b)
	}
	// Too large, plain text, and HTML-escaped growth all end as a string within the cap.
	big, _ := json.Marshal(map[string]string{"tail": strings.Repeat("x", 40<<10)})
	for name, in := range map[string][]byte{
		"large JSON": big,
		"text":       []byte(strings.Repeat("not json ", 4<<10)),
		"escapes":    []byte(strings.Repeat("<>&\"\n", 8<<10)),
		"bad utf-8":  append([]byte("é"), make([]byte, 20<<10)...),
		"near cap":   []byte(`"` + strings.Repeat("<", controller.MaxResultBodyBytes-2) + `"`),
	} {
		b := resultBody(in)
		var s string
		if len(b) > controller.MaxResultBodyBytes || json.Unmarshal(b, &s) != nil || s == "" {
			t.Fatalf("%s: %d bytes, %.40s", name, len(b), b)
		}
		// It survives the result's own encoding within the cap.
		enc, _ := json.Marshal(controller.CommandResult{Status: 200, Body: b})
		var back controller.CommandResult
		if json.Unmarshal(enc, &back) != nil || len(back.Body) > controller.MaxResultBodyBytes {
			t.Fatalf("%s: re-encoded body is %d bytes", name, len(back.Body))
		}
	}
}

// flakyController fails GET /v1/hosts/pc/commands while fail is set and counts the calls.
type flakyController struct {
	queue commandQueue
	mu    sync.Mutex
	fail  bool
	gets  int
	fails int
}

func (f *flakyController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	isGet := r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commands")
	if isGet {
		f.gets++
	}
	if isGet && f.fail {
		f.fails++
		f.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, controller.ErrorResponse{Error: "unavailable", Message: "controller down"})
		return
	}
	f.mu.Unlock()
	f.queue.ServeHTTP(w, r)
}

func (f *flakyController) counts() (gets, fails int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets, f.fails
}

func (f *flakyController) setFail(v bool) {
	f.mu.Lock()
	f.fail = v
	f.mu.Unlock()
}

func TestCommandPollerIntervalAndBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fc := &flakyController{queue: commandQueue{pollSec: 3}}
		var logsMu sync.Mutex
		var logs []string
		p := &CommandPoller{
			Client:  &controller.Client{URL: "https://ctrl.test", Token: "host-secret", HTTP: &http.Client{Transport: handlerTransport{fc}}},
			HostID:  "pc",
			Handler: http.NotFoundHandler(),
			Logf: func(f string, a ...any) {
				logsMu.Lock()
				logs = append(logs, fmt.Sprintf(f, a...))
				logsMu.Unlock()
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { p.Run(ctx); close(done) }()
		expect := func(when string, gets, fails int) {
			t.Helper()
			synctest.Wait()
			if g, f := fc.counts(); g != gets || f != fails {
				t.Fatalf("%s: gets=%d fails=%d, want %d %d", when, g, f, gets, fails)
			}
		}

		// pollSec 3: asks at once, then every 3 s.
		expect("start", 1, 0)
		time.Sleep(2999 * time.Millisecond)
		expect("before 3s", 1, 0)
		time.Sleep(time.Millisecond)
		expect("at 3s", 2, 0)

		// Errors back off 60 s, 120 s, ... as the Publisher's, logged once.
		fc.setFail(true)
		time.Sleep(3 * time.Second)
		expect("first failure", 3, 1)
		time.Sleep(59 * time.Second)
		expect("before 60s", 3, 1)
		time.Sleep(time.Second)
		expect("second failure", 4, 2)
		time.Sleep(119 * time.Second)
		expect("before 120s", 4, 2)
		fc.setFail(false)
		time.Sleep(time.Second)
		expect("recovered", 5, 2)
		time.Sleep(3 * time.Second)
		expect("back to 3s", 6, 2)

		logsMu.Lock()
		if len(logs) != 2 || !strings.Contains(logs[0], "retry in 1m0s") || !strings.Contains(logs[1], "recovered after 2 failure(s)") || strings.Contains(strings.Join(logs, "\n"), "host-secret") {
			t.Fatalf("logs = %v", logs)
		}
		logsMu.Unlock()

		cancel()
		synctest.Wait()
		<-done
	})
}

func TestNewCommandPoller(t *testing.T) {
	pub := &Publisher{Client: &controller.Client{URL: "https://ctrl.test"}, HostID: "pc"}
	on := Config{Owners: []string{"owner@example.com"}, Controller: &ControllerConfig{URL: "https://ctrl.test", Commands: true}}
	if p := NewCommandPoller(on, pub, http.NotFoundHandler(), nil); p == nil || p.Client != pub.Client || p.HostID != "pc" || len(p.Owners) != 1 {
		t.Fatalf("NewCommandPoller(on) = %+v", p)
	}
	if p := NewCommandPoller(on, nil, http.NotFoundHandler(), nil); p != nil {
		t.Fatal("poller without a publisher")
	}
	off := on
	off.Controller = &ControllerConfig{URL: "https://ctrl.test"}
	if p := NewCommandPoller(off, pub, http.NotFoundHandler(), nil); p != nil {
		t.Fatal("poller with commands off")
	}
}

func TestLoadConfigControllerCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boxd.json")
	if err := os.WriteFile(path, []byte(`{"controller":{"url":"https://ctrl.test","token_file":"/t","commands":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil || c.Controller == nil || !c.Controller.Commands {
		t.Fatalf("LoadConfig = %+v, %v", c.Controller, err)
	}
}

func readControllerFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "protocol", "controller-v1", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
