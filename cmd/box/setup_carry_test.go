package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
)

const (
	oldManager = "https://old.example.ts.net"
	newManager = "https://new.example.ts.net"
)

// managers answers for each manager by host name; a name it doesn't hold is a machine that is
// off, and so is every boxd (/api/state).
func managers(m map[string]http.Handler) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		h, ok := m[req.URL.Scheme+"://"+req.URL.Host]
		if !ok || req.URL.Path == "/api/state" {
			return nil, errors.New("dial tcp: no route to host")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result(), nil
	}
}

// answering is h, but every route that starts with prefix answers status: 404 is a manager
// from before the route, 500 one that can't read what it keeps.
func answering(h http.Handler, prefix string, status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, prefix) {
			http.Error(w, `{"error":"refused","message":"Can't answer that."}`, status)
			return
		}
		h.ServeHTTP(w, r)
	})
}

var oldTiers = map[string]int{"pc": 10, "modal": 5}

// carryFixture is a laptop whose controller.json names oldManager, which holds a cloud pause,
// a tier list and notes for two hosts.
func carryFixture(t *testing.T) (dir string, old *controller.MemServer, a *App, out *bytes.Buffer) {
	t.Helper()
	dir = setupConfigDir(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "controller-client-token"), []byte("client-secret\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "controller-host-token"), []byte("host-secret\n"), 0o600)
	cfg := `{"url":"` + oldManager + `","token_file":"` + filepath.ToSlash(filepath.Join(dir, "controller-client-token")) + `"}`
	_ = os.WriteFile(filepath.Join(dir, "controller.json"), []byte(cfg), 0o644)
	hosts := `{"hosts":[{"name":"pc","remote":"pc","dashboard_url":"https://pc.example.ts.net"},` +
		`{"name":"srv","remote":"srv","dashboard_url":"https://srv.example.ts.net"},` +
		`{"name":"modal","kind":"modal","endpoint":"https://x.modal.run","token_file":"modal-token.json"}]}`
	_ = os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(hosts), 0o644)

	old = &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	out = &bytes.Buffer{}
	a = &App{R: &setupRunner{}, Out: out, Err: out, Remote: "pc", Project: "agents"}
	a.HTTP = managers(map[string]http.Handler{oldManager: old})
	ctx := context.Background()
	if _, err := a.managerClient(oldManager, "host-secret").SetCloudPause(ctx, true, "tyler"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.managerClient(oldManager, "host-secret").PutPriorities(ctx, oldTiers, "tyler"); err != nil {
		t.Fatal(err)
	}
	c := a.managerClient(oldManager, "client-secret")
	must := func(_ controller.HostNotes, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.PutNotes(ctx, "pc", controller.PutNotesRequest{By: "tyler", Prose: "The gaming PC.", Specs: map[string]string{"gpu": "3080"}}))
	must(c.AppendNote(ctx, "pc", controller.AppendNoteRequest{By: "an agent", Text: "Slow on Tuesday.", Specs: map[string]string{"reliability": "good"}}))
	must(c.AppendNote(ctx, "pc", controller.AppendNoteRequest{By: "tyler", Text: "New fan."}))
	must(c.AppendNote(ctx, "srv", controller.AppendNoteRequest{By: "tyler", Text: "Old note about srv."}))
	return dir, old, a, out
}

// Tokens kept away from controller.json are the ones setup keeps and the carry opens both
// managers with: new ones would lock every host out, and the carry out of the old manager.
func TestSetupManagerThenCarryWithTokensElsewhere(t *testing.T) {
	dir, _, a, out := carryFixture(t)
	elsewhere := t.TempDir()
	for _, f := range []string{"controller-client-token", "controller-host-token"} {
		if err := os.Rename(filepath.Join(dir, f), filepath.Join(elsewhere, f)); err != nil {
			t.Fatal(err)
		}
	}
	controllerPath := filepath.Join(dir, "controller.json")
	cfg, _ := json.Marshal(controllerConfig{URL: oldManager, TokenFile: filepath.Join(elsewhere, "controller-client-token")})
	if err := os.WriteFile(controllerPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if code := run(ctx, a, []string{"setup", "manager", "--url", newManager}, nil); code != 0 {
		t.Fatalf("setup manager: exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "controller-client-token")); !os.IsNotExist(err) {
		t.Fatalf("setup made a second client token (%v)", err)
	}
	got, token, err := configuredController()
	if err != nil || token != "client-secret" || got.URL != newManager {
		t.Fatalf("controller.json: %+v, %v", got, err)
	}
	fresh := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	old := a.HTTP
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if "https://"+req.URL.Host == newManager {
			return managers(map[string]http.Handler{newManager: fresh})(req)
		}
		return old(req)
	}
	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry"}, nil); code != 0 {
		t.Fatalf("carry: exit %d: %s", code, out)
	}
	if f, err := a.managerClient(newManager, "client-secret").Fleet(ctx); err != nil || !f.CloudPause.Paused || len(f.Priorities.Hosts) != len(oldTiers) {
		t.Fatalf("carried %+v, %v", f, err)
	}
}

// Moving to a host-run manager: setup records the old one, cloud launches stop until the
// carry, and box setup carry copies the pause and the notes without overwriting any (#529).
func TestSetupManagerThenCarry(t *testing.T) {
	dir, old, a, out := carryFixture(t)
	ctx := context.Background()
	controllerPath := filepath.Join(dir, "controller.json")
	if code := run(ctx, a, []string{"setup", "manager", "--url", newManager}, nil); code != 0 {
		t.Fatalf("setup manager: exit %d: %s", code, out.String())
	}
	if _, prev, _ := readControllerMove(controllerPath); prev != oldManager {
		t.Fatalf("previous_url = %q", prev)
	}
	for _, want := range []string{"The manager until now was " + oldManager, "box setup carry"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup manager output lacks %q:\n%s", want, out.String())
		}
	}
	if why := a.cloudPauseReason(ctx); why != cloudPauseMoved {
		t.Fatalf("before the carry, cloud launches: %q", why)
	}

	// The new manager isn't up yet: nothing is carried, and the record stays.
	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry"}, nil); code != 1 || !strings.Contains(out.String(), "the new manager didn't answer") {
		t.Fatalf("carry to a manager that is down: exit %d: %s", code, out.String())
	}
	if _, prev, _ := readControllerMove(controllerPath); prev != oldManager {
		t.Fatalf("a failed carry dropped previous_url (%q)", prev)
	}

	// It comes up with the same tokens. srv already has notes there, and only pc pushes to it.
	next := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	a.HTTP = managers(map[string]http.Handler{oldManager: old, newManager: next})
	nc := a.managerClient(newManager, "client-secret")
	if _, err := nc.AppendNote(ctx, "srv", controller.AppendNoteRequest{By: "tyler", Text: "Written on the new one."}); err != nil {
		t.Fatal(err)
	}
	if err := a.managerClient(newManager, "host-secret").PutState(ctx, "pc", controller.PutStateRequest{ID: "pc", Name: "pc", Seq: 1, SentAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// Notes at the size cap: the date in front of each entry needs room the cap doesn't
	// have, so the oldest entries stay behind and the carry says how many.
	oc := a.managerClient(oldManager, "client-secret")
	for i := 0; i < 40; i++ {
		if _, err := oc.AppendNote(ctx, "full", controller.AppendNoteRequest{By: "tyler", Text: strings.Repeat("x", 480)}); err != nil {
			t.Fatal(err)
		}
	}
	full, _ := oc.HostNotes(ctx, "full")

	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry", "--dry-run"}, nil); code != 0 {
		t.Fatalf("dry run: exit %d: %s", code, out.String())
	}
	if p, _ := nc.CloudPause(ctx); p.Paused {
		t.Fatal("the dry run set the pause")
	}
	if f, _ := nc.Fleet(ctx); len(f.Priorities.Hosts) != 0 {
		t.Fatalf("the dry run wrote the tier list: %+v", f.Priorities)
	}
	if n, _ := nc.HostNotes(ctx, "pc"); n.Rev != 0 {
		t.Fatalf("the dry run wrote notes: %+v", n)
	}
	if !strings.Contains(out.String(), "would be carried") {
		t.Errorf("dry run output:\n%s", out.String())
	}

	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry"}, nil); code != 0 {
		t.Fatalf("carry: exit %d: %s", code, out.String())
	}
	if p, _ := nc.CloudPause(ctx); !p.Paused || p.By != "tyler" {
		t.Fatalf("pause on the new manager: %+v", p)
	}
	if f, _ := nc.Fleet(ctx); !maps.Equal(f.Priorities.Hosts, oldTiers) || f.Priorities.By != "tyler" {
		t.Fatalf("tier list on the new manager: %+v", f.Priorities)
	}
	pc, _ := nc.HostNotes(ctx, "pc")
	if pc.Prose == nil || pc.Prose.Text != "The gaming PC." || pc.Prose.By != "tyler" {
		t.Errorf("pc prose: %+v", pc.Prose)
	}
	if g, r := pc.Specs["gpu"], pc.Specs["reliability"]; g.Value != "3080" || g.By != "tyler" || r.Value != "good" || r.By != "an agent" {
		t.Errorf("pc specs: %+v", pc.Specs)
	}
	if len(pc.Log) != 2 || !strings.HasSuffix(pc.Log[0].Text, ": Slow on Tuesday.") || pc.Log[0].By != "an agent" || !strings.HasSuffix(pc.Log[1].Text, ": New fan.") {
		t.Errorf("pc log: %+v", pc.Log)
	}
	got, _ := nc.HostNotes(ctx, "full")
	if lost := len(full.Log) - len(got.Log); lost < 1 || !strings.Contains(out.String(), fmt.Sprintf("its oldest %d of %d entries didn't fit", lost, len(full.Log))) {
		t.Errorf("the full log: %d entries on the old manager, %d on the new:\n%s", len(full.Log), len(got.Log), out.String())
	}
	if srv, _ := nc.HostNotes(ctx, "srv"); len(srv.Log) != 1 || srv.Log[0].Text != "Written on the new one." {
		t.Errorf("srv's notes on the new manager were touched: %+v", srv)
	}
	for _, want := range []string{
		"cloud pause: carried", "tier list: 2 hosts carried", "notes for pc: prose, 2 specs, 2 log entries carried",
		"notes for srv: the new manager already has some, which stay as they are.",
		"Not carried, and not needed", "Not pushing to " + newManager + " now: srv.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("carry output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "secret") {
		t.Error("a token was printed")
	}
	if url, prev, _ := readControllerMove(controllerPath); url != newManager || prev != "" {
		t.Fatalf("after the carry: url %q previous_url %q", url, prev)
	}
	if why := a.cloudPauseReason(ctx); why != cloudPausedWhy {
		t.Fatalf("after the carry, cloud launches: %q", why)
	}

	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry"}, nil); code != 0 || !strings.Contains(out.String(), "Nothing to carry") {
		t.Fatalf("a second carry: exit %d: %s", code, out.String())
	}
}

// The tier list is never overwritten, and whatever happens to it, the pause is carried (#544).
func TestCarryTierList(t *testing.T) {
	own := map[string]int{"srv": 1}
	for name, tc := range map[string]struct {
		have         map[string]int // on the new manager
		oldIs, newIs int            // what /v1/fleet answers, when not the list
		refuse       bool           // the new manager refuses the host token
		done         bool
		want         map[string]int
		line         string
	}{
		"the new one is empty":       {done: true, want: oldTiers, line: "tier list: 2 hosts carried."},
		"the new one has its own":    {have: own, done: true, want: own, line: "tier list: the new manager has its own, which stays (2 hosts not carried)."},
		"a second carry":             {have: oldTiers, done: true, want: oldTiers, line: "tier list: already on the new manager."},
		"the old one is too old":     {oldIs: 404, done: true, line: "tier list: not set, so there is nothing to carry."},
		"the new one is too old":     {newIs: 404, line: "tier list: NOT carried (2 hosts). The new manager's version is too old"},
		"the old one can't read its": {oldIs: 500, line: "tier list: NOT carried: the old manager couldn't give it (controller HTTP 500"},
		"the new one can't read its": {have: own, newIs: 500, want: own, line: "tier list: NOT carried (2 hosts): the new manager couldn't say whether it has one"},
		"the write is refused":       {refuse: true, line: "tier list: NOT carried (controller HTTP 401"},
	} {
		t.Run(name, func(t *testing.T) {
			_, old, a, out := carryFixture(t)
			ctx := context.Background()
			next := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
			a.HTTP = managers(map[string]http.Handler{newManager: next})
			if tc.have != nil {
				if _, err := a.managerClient(newManager, "host-secret").PutPriorities(ctx, tc.have, "someone"); err != nil {
					t.Fatal(err)
				}
			}
			var from, to http.Handler = old, next
			if tc.oldIs != 0 {
				from = answering(old, "/v1/fleet", tc.oldIs)
			}
			if tc.newIs != 0 {
				to = answering(next, "/v1/fleet", tc.newIs)
			}
			a.HTTP = managers(map[string]http.Handler{oldManager: from, newManager: to})
			end := managerEnd{URL: newManager, ClientToken: "client-secret", HostToken: "host-secret"}
			if tc.refuse {
				end.HostToken = "wrong"
			}
			done := a.carryManager(ctx, out, managerEnd{URL: oldManager, ClientToken: "client-secret"}, end, false)
			if done != tc.done || !strings.Contains(out.String(), tc.line) {
				t.Errorf("done %v, want %v with %q:\n%s", done, tc.done, tc.line, out.String())
			}
			a.HTTP = managers(map[string]http.Handler{newManager: next})
			f, err := a.managerClient(newManager, "client-secret").Fleet(ctx)
			if err != nil || !maps.Equal(f.Priorities.Hosts, tc.want) {
				t.Errorf("tier list on the new manager: %v (%v), want %v", f.Priorities.Hosts, err, tc.want)
			}
			if !tc.refuse && !f.CloudPause.Paused { // a refused token can't set the pause either
				t.Error("the pause wasn't carried")
			}
		})
	}
}

// A manager on v0.2.0 has the pause but neither the tier list nor notes: its pause is carried.
func TestCarryFromBeforeNotes(t *testing.T) {
	_, old, a, out := carryFixture(t)
	ctx := context.Background()
	next := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	v020 := answering(answering(old, "/v1/fleet", http.StatusNotFound), "/v1/notes", http.StatusNotFound)
	a.HTTP = managers(map[string]http.Handler{oldManager: v020, newManager: next})
	if !a.carryManager(ctx, out, managerEnd{URL: oldManager, ClientToken: "client-secret"},
		managerEnd{URL: newManager, ClientToken: "client-secret", HostToken: "host-secret"}, false) {
		t.Errorf("not done:\n%s", out.String())
	}
	if p, _ := a.managerClient(newManager, "client-secret").CloudPause(ctx); !p.Paused {
		t.Errorf("the pause wasn't carried:\n%s", out.String())
	}
}

// An old manager that is gone can't be carried from: --forget is the way on.
func TestSetupCarryForget(t *testing.T) {
	dir, _, a, out := carryFixture(t)
	ctx := context.Background()
	controllerPath := filepath.Join(dir, "controller.json")
	if code := run(ctx, a, []string{"setup", "manager", "--url", newManager}, nil); code != 0 {
		t.Fatalf("setup manager: exit %d: %s", code, out.String())
	}
	// A typo fixed by a second run still carries from the first manager, not the typo.
	if code := run(ctx, a, []string{"setup", "manager", "--url", "https://newer.example.ts.net"}, nil); code != 0 {
		t.Fatal(out.String())
	}
	if _, prev, _ := readControllerMove(controllerPath); prev != oldManager {
		t.Fatalf("previous_url after a second move = %q", prev)
	}
	// Going back to the old manager leaves nothing to carry.
	if code := run(ctx, a, []string{"setup", "manager", "--url", oldManager}, nil); code != 0 {
		t.Fatal(out.String())
	}
	if _, prev, _ := readControllerMove(controllerPath); prev != "" {
		t.Fatalf("previous_url after moving back = %q", prev)
	}

	_ = run(ctx, a, []string{"setup", "manager", "--url", newManager}, nil)
	next := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	a.HTTP = managers(map[string]http.Handler{newManager: next})
	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry"}, nil); code != 1 || !strings.Contains(out.String(), "the old manager didn't answer") {
		t.Fatalf("carry from a manager that is gone: exit %d: %s", code, out.String())
	}
	out.Reset()
	if code := run(ctx, a, []string{"setup", "carry", "--forget"}, nil); code != 0 || !strings.Contains(out.String(), "pause them again") {
		t.Fatalf("--forget: exit %d: %s", code, out.String())
	}
	if _, prev, _ := readControllerMove(controllerPath); prev != "" {
		t.Fatalf("--forget left previous_url %q", prev)
	}
	if why := a.cloudPauseReason(ctx); why != "" {
		t.Fatalf("after --forget, cloud launches: %q", why)
	}
	if b, _ := os.ReadFile(controllerPath); !strings.Contains(string(b), "controller-client-token") {
		t.Fatalf("--forget lost token_file: %s", b)
	}
}

// box setup cloudflare makes new tokens and its Worker answers at once, so it carries from
// the manager it replaces as its last step.
func TestSetupCloudflareCarries(t *testing.T) {
	dir, old, a, out := carryFixture(t)
	const worker = "https://agent-box-controller.me.workers.dev"
	next := &controller.MemServer{}
	a.HTTP = managers(map[string]http.Handler{oldManager: old, worker: next})
	r := a.R.(*setupRunner)
	r.reply = func(c Cmd) (Result, error) {
		args := strings.Join(c.Args, " ")
		switch {
		case strings.HasSuffix(args, "whoami"):
			return Result{Stdout: "You are logged in with an OAuth Token."}, nil
		case strings.HasSuffix(args, "deploy --keep-vars"):
			return Result{Stdout: "Deployed agent-box-controller triggers\n  " + worker + "\n"}, nil
		case strings.Contains(args, "secret put"):
			// The runner has read the token from stdin into its last call.
			tok := strings.TrimSpace(r.calls[len(r.calls)-1].stdin)
			if strings.HasSuffix(args, "HOST_TOKEN") {
				next.HostToken = tok
			} else {
				next.ClientToken = tok
			}
		}
		return Result{}, nil
	}
	ctx := context.Background()
	if code := run(ctx, a, []string{"setup", "cloudflare"}, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	nc := a.managerClient(worker, next.ClientToken)
	if p, _ := nc.CloudPause(ctx); !p.Paused {
		t.Errorf("the pause wasn't carried to the Worker:\n%s", out.String())
	}
	if f, _ := nc.Fleet(ctx); !maps.Equal(f.Priorities.Hosts, oldTiers) {
		t.Errorf("tier list on the Worker: %+v", f.Priorities)
	}
	if pc, _ := nc.HostNotes(ctx, "pc"); pc.Prose == nil || len(pc.Log) != 2 {
		t.Errorf("pc's notes on the Worker: %+v", pc)
	}
	if !strings.Contains(out.String(), "Not pushing to "+worker+" now: pc, srv.") {
		t.Errorf("output:\n%s", out.String())
	}
	if strings.Contains(out.String(), next.HostToken) || strings.Contains(out.String(), next.ClientToken) {
		t.Error("a token was printed")
	}
	if _, prev, _ := readControllerMove(filepath.Join(dir, "controller.json")); prev != "" {
		t.Fatalf("previous_url = %q", prev)
	}
}
