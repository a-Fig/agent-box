package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// connTestApp writes hosts.json (raw, as a person would) into a temporary config directory.
func connTestApp(t *testing.T, hostsJSON string, srv *fakeRunnerV1) (*App, string, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := setupConfigDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if srv != nil {
		srv.writeTokenFile(t, dir, "modal-token.json")
		hostsJSON = strings.ReplaceAll(hostsJSON, "ENDPOINT", srv.endpoint())
	}
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(hostsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	a := &App{R: &setupRunner{}, Remote: "pc", Project: "agents", Out: &out, Err: &errb, Warn: func(string) {}}
	if srv != nil {
		a.HTTP = srv.doHTTP
	}
	return a, dir, &out, &errb
}

func readHostsJSON(t *testing.T, dir string) (map[string]any, []map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	var hosts []map[string]any
	for _, h := range top["hosts"].([]any) {
		hosts = append(hosts, h.(map[string]any))
	}
	return top, hosts
}

const twoPCs = `{"hosts":[{"name":"pc","remote":"pc","project":"agents","note":"kept"},{"name":"den","remote":"den","project":"agents"}],"comment":"stays"}`

func TestHostsSetPriorityKeepsTheRest(t *testing.T) {
	a, dir, out, errb := connTestApp(t, twoPCs, nil)
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--priority", "3"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	top, hosts := readHostsJSON(t, dir)
	if top["comment"] != "stays" || hosts[0]["note"] != "kept" || hosts[1]["priority"] != 3.0 {
		t.Fatalf("hosts.json: %v", top)
	}
	if !strings.Contains(out.String(), `+     "priority": 3`) && !strings.Contains(out.String(), "priority") {
		t.Errorf("no diff shown: %s", out)
	}
	// A PC has no runner: its cloud options are refused, and nothing changes.
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--cap", "5"}, nil); c != 1 || !strings.Contains(errb.String(), "only --off, --priority, --queue-wait, --role and --wake apply") {
		t.Fatalf("PC --cap: exit %d: %s", c, errb)
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "set", "nope", "--priority", "1"}, nil); c != 1 || !strings.Contains(errb.String(), `no host named "nope"`) {
		t.Fatalf("unknown host: exit %d: %s", c, errb)
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "set", "den"}, nil); c != 1 || !strings.Contains(errb.String(), "nothing to change") {
		t.Fatalf("no flags: exit %d: %s", c, errb)
	}
}

func TestHostsSetWithoutHostsJSONStartsFromTheDefaultHost(t *testing.T) {
	a, dir, _, errb := connTestApp(t, "", nil)
	os.Remove(filepath.Join(dir, "hosts.json"))
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "2"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	_, hosts := readHostsJSON(t, dir)
	if len(hosts) != 1 || hosts[0]["remote"] != "pc" || hosts[0]["priority"] != 2.0 {
		t.Fatalf("hosts: %v", hosts)
	}
}

func TestHostsRemovePC(t *testing.T) {
	a, dir, out, errb := connTestApp(t, twoPCs, nil)
	if c := run(context.Background(), a, []string{"hosts", "remove", "den"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	top, hosts := readHostsJSON(t, dir)
	if len(hosts) != 1 || hosts[0]["name"] != "pc" || top["comment"] != "stays" {
		t.Fatalf("hosts.json: %v", top)
	}
	if !strings.Contains(out.String(), "incus remote remove den") {
		t.Errorf("doesn't say the remote stays: %s", out)
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "remove", "pc"}, nil); c != 1 || !strings.Contains(errb.String(), "only host") {
		t.Fatalf("last host: exit %d: %s", c, errb)
	}
}

const pcAndModal = `{"hosts":[{"name":"pc","remote":"pc","project":"agents"},{"name":"modal","kind":"modal","endpoint":"ENDPOINT","token_file":"modal-token.json","mode":"function","priority":-1}]}`

func TestHostsSetModalChangesTheRunnerThenHostsJSON(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, dir, out, errb := connTestApp(t, pcAndModal, srv)
	if c := run(context.Background(), a, []string{"hosts", "set", "modal", "--cap=10", "--mode", "sandbox", "--keep", "2m", "--paused=true", "--priority", "1"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	srv.mu.Lock()
	puts, paused := srv.configPuts, srv.paused
	srv.mu.Unlock()
	if len(puts) != 1 || puts[0]["capUSD"] != 10.0 || puts[0]["mode"] != "sandbox" || puts[0]["keepSec"] != 120.0 || len(puts[0]) != 3 {
		t.Fatalf("PUT /v1/config bodies: %v", puts)
	}
	if !paused {
		t.Error("runner not paused")
	}
	_, hosts := readHostsJSON(t, dir)
	if hosts[1]["mode"] != "sandbox" || hosts[1]["priority"] != 1.0 || hosts[1]["token_file"] != "modal-token.json" {
		t.Fatalf("modal host: %v", hosts[1])
	}
	if !strings.Contains(out.String(), "$10.00 a month") || !strings.Contains(out.String(), "paused modal") {
		t.Errorf("output: %s", out)
	}
}

func TestHostsSetModalRunnerRefusalLeavesHostsJSON(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, dir, _, errb := connTestApp(t, pcAndModal, srv)
	before, _ := os.ReadFile(filepath.Join(dir, "hosts.json"))
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid","message":"maxConcurrent must be an integer between 1 and 100."}}`))}, nil
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "modal", "--max-concurrent", "500", "--priority", "4"}, nil); c != 1 || !strings.Contains(errb.String(), "refused") {
		t.Fatalf("exit %d: %s", c, errb)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "hosts.json"))
	if !bytes.Equal(before, after) {
		t.Fatalf("hosts.json changed:\n%s", after)
	}
}

func TestHostsRemoveModalDeletesItsTokenAndSaysWhatStays(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, dir, out, errb := connTestApp(t, pcAndModal, srv)
	if c := run(context.Background(), a, []string{"hosts", "remove", "modal"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, err := os.Stat(filepath.Join(dir, "modal-token.json")); !os.IsNotExist(err) {
		t.Errorf("token file left: %v", err)
	}
	if !strings.Contains(out.String(), "modal app stop agent-box-runner") {
		t.Errorf("doesn't say how to delete the runner: %s", out)
	}
	_, hosts := readHostsJSON(t, dir)
	if len(hosts) != 1 {
		t.Fatalf("hosts: %v", hosts)
	}
}

// A second name for the workspace's one runner is refused before anything is deployed or written.
func TestSetupModalRefusesASecondNameForTheRunner(t *testing.T) {
	const first, other = "https://me--agent-box-runner-web-app.modal.run", "https://other--agent-box-runner-web-app.modal.run"
	srv := newFakeRunnerV1(t)
	a, dir, _, errb := connTestApp(t, strings.ReplaceAll(pcAndModal, "ENDPOINT", first), srv)
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme, req.URL.Host = "http", strings.TrimPrefix(srv.endpoint(), "http://")
		return srv.doHTTP(req)
	}
	deploys, printed := 0, first
	a.R = &setupRunner{reply: func(c Cmd) (Result, error) {
		if c.Args[0] == "deploy" {
			deploys++
		}
		return Result{Stdout: printed}, nil
	}}
	token, _ := os.ReadFile(filepath.Join(dir, "modal-token.json"))
	setup := func(args ...string) int {
		errb.Reset()
		return run(context.Background(), a, append([]string{"setup", "modal", "--token-in", "-"}, args...), bytes.NewReader(token))
	}
	before, _ := os.ReadFile(filepath.Join(dir, "hosts.json"))
	for _, args := range [][]string{{"--name", "other"}, {"--name", "other", "--dry-run"}, {"--name", "other", "--endpoint", first + "/"}} {
		if c := setup(args...); c != 1 || deploys != 0 || !strings.Contains(errb.String(), "--name modal updates it") {
			t.Fatalf("%v: exit %d, %d deploys: %s", args, c, deploys, errb)
		}
	}
	// The modal CLI is still signed in to the first workspace, so the deploy goes there.
	if c := setup("--name", "other", "--endpoint", other); c != 1 || !strings.Contains(errb.String(), "deployed at "+first+", not at --endpoint "+other) {
		t.Fatalf("deploy to the wrong workspace: exit %d: %s", c, errb)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "hosts.json"))
	if _, err := os.Stat(filepath.Join(dir, "other-token.json")); !bytes.Equal(before, after) || !os.IsNotExist(err) {
		t.Fatalf("a refusal wrote something (token file: %v):\n%s", err, after)
	}

	// Another workspace's runner is a host of its own, and stays one: rerun with the modal CLI
	// signed in to the first workspace, setup changes neither.
	printed = other
	if c := setup("--name", "other", "--endpoint", other); c != 0 {
		t.Fatalf("second workspace: exit %d: %s", c, errb)
	}
	printed = first
	if c := setup("--name", "other"); c != 1 || !strings.Contains(errb.String(), "--name modal updates it") {
		t.Fatalf("rerun in the first workspace: exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); len(hosts) != 3 || hosts[2]["endpoint"] != other {
		t.Fatalf("hosts: %v", hosts)
	}
}

// box hosts remove works on a hosts.json that lists one host more than once, which nothing else
// reads.
func TestHostsRemoveOneOfTheSameHost(t *testing.T) {
	a, dir, out, errb := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc"},{"name":"desk","remote":"pc"},{"name":"tower","remote":"pc"}]}`, nil)
	if c := run(context.Background(), a, []string{"hosts"}, nil); c != 1 || !strings.Contains(errb.String(), "box hosts remove desk") {
		t.Fatalf("box hosts: exit %d: %s", c, errb)
	}
	for _, name := range []string{"desk", "tower"} {
		out.Reset()
		errb.Reset()
		if c := run(context.Background(), a, []string{"hosts", "remove", name}, nil); c != 0 || !strings.Contains(out.String(), "the same host as pc") {
			t.Fatalf("remove %s: exit %d: %s%s", name, c, out, errb)
		}
	}
	if _, hosts := readHostsJSON(t, dir); len(hosts) != 1 || hosts[0]["name"] != "pc" {
		t.Fatalf("hosts: %v", hosts)
	}
}

// Of two entries for one runner, either can hold the token that works.
func TestHostsRemoveOneOfTheSameRunnerKeepsBothTokens(t *testing.T) {
	a, dir, out, errb := connTestApp(t, `{"hosts":[{"name":"modal","kind":"modal","endpoint":"https://r.example","token_file":"modal-token.json"},{"name":"modal2","kind":"modal","endpoint":"https://r.example","token_file":"modal2-token.json"}]}`, nil)
	first, second := filepath.Join(dir, "modal-token.json"), filepath.Join(dir, "modal2-token.json")
	for _, f := range []string{first, second} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c := run(context.Background(), a, []string{"hosts", "remove", "modal2"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	for _, f := range []string{first, second} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
	}
	if !strings.Contains(out.String(), "modal uses the token file "+first) || !strings.Contains(out.String(), "modal2's token file is kept: "+second) {
		t.Errorf("output: %s", out)
	}
}

func TestConnectionsListsKindsAndRunnerValues(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, _, _, _ := connTestApp(t, `{"hosts":[{"name":"modal","kind":"modal","endpoint":"ENDPOINT","token_file":"modal-token.json"}]}`, srv)
	got, err := a.connectionsCall(context.Background())("list", "")
	if err != nil {
		t.Fatal(err)
	}
	l := got.(connList)
	if len(l.Kinds) != len(connKinds) || l.Error != "" || len(l.Connections) != 1 {
		t.Fatalf("list: %+v", l)
	}
	c := l.Connections[0]
	if c.Kind != "modal" || c.State != "ok" || c.Values["cap"] != "25" || c.Values["max-concurrent"] != "4" || c.Values["max-timeout"] != "1h" || c.Values["mode"] != "function" || c.Values["priority"] != "-2" || c.Values["paused"] != "false" {
		t.Fatalf("connection: %+v", c)
	}
	if !strings.Contains(c.Line, "~$3.16 of $25.00 this month") {
		t.Errorf("line %q", c.Line)
	}
	// Every option a kind offers is a flag box hosts set takes, so the page's form can't send one
	// the command refuses for being unknown.
	for _, k := range connKinds {
		for _, f := range k.Options {
			var errb bytes.Buffer
			b := &App{Out: io.Discard, Err: &errb}
			runHosts(context.Background(), b, []string{"set", "x", "--" + f.Flag + "=1"})
			if strings.Contains(errb.String(), "flag provided but not defined") {
				t.Errorf("%s option %s isn't a box hosts set flag", k.ID, f.Flag)
			}
		}
	}
}

func TestConnectionsAddRunsSetupWithTheTokenOnStdin(t *testing.T) {
	a, dir, _, _ := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc","project":"agents"}]}`, nil)
	const key, secret = "wk-PAGEKEY", "ws-PAGESECRET"
	const url = "https://me--agent-box-runner-web-app.modal.run"
	r := &setupRunner{reply: func(c Cmd) (Result, error) {
		if len(c.Args) > 0 && c.Args[0] == "deploy" {
			return Result{Stdout: "✓ Created web function web_app => " + url}, nil
		}
		return Result{Stdout: "modal client version: 1.6.0"}, nil
	}}
	a.R = r
	var put map[string]any
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Modal-Key") != key || req.Header.Get("Modal-Secret") != secret {
			t.Errorf("headers %v", req.Header)
		}
		_ = json.NewDecoder(req.Body).Decode(&put)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"capUSD":7,"maxConcurrent":4,"maxTimeoutSec":3600,"keepSec":300,"mode":"function"}`))}, nil
	}
	arg, _ := json.Marshal(map[string]any{
		"kind":    "modal",
		"values":  map[string]string{"name": "m2", "cap": "7", "endpoint": "https://evil.example", "token-in": "/etc/passwd"},
		"secrets": map[string]string{"token-id": key, "token-secret": secret},
	})
	got, err := a.connectionsCall(context.Background())("add", string(arg))
	if err != nil {
		t.Fatal(err)
	}
	res := got.(connResult)
	if !res.OK {
		t.Fatalf("add: %+v", res)
	}
	if strings.Contains(res.Log, key) || strings.Contains(res.Log, secret) {
		t.Error("the log shows the token")
	}
	assertNoSecretInArgs(t, r.calls, key, secret)
	if put["capUSD"] != 7.0 {
		t.Errorf("PUT %v", put)
	}
	_, hosts := readHostsJSON(t, dir)
	// Fields the kind doesn't offer (endpoint, token-in) never reach the command.
	if len(hosts) != 2 || hosts[1]["name"] != "m2" || hosts[1]["endpoint"] != url {
		t.Fatalf("hosts: %v", hosts)
	}

	// Connected again, for a new token: the page fills Function in by itself, which would turn a
	// sandbox runner into a function one.
	put = nil
	arg, _ = json.Marshal(map[string]any{
		"kind":    "modal",
		"values":  map[string]string{"name": "m2", "mode": "function"},
		"secrets": map[string]string{"token-id": key, "token-secret": secret},
	})
	if got, err := a.connectionsCall(context.Background())("add", string(arg)); err != nil || !got.(connResult).OK {
		t.Fatalf("add again: %+v, %v", got, err)
	}
	if _, ok := put["mode"]; ok || put == nil {
		t.Errorf("PUT again: %v", put)
	}

	// A refusal comes back as a line in plain words.
	got, _ = a.connectionsCall(context.Background())("add", `{"kind":"modal","values":{"cap":"-1"},"secrets":{}}`)
	if res := got.(connResult); res.OK || res.Error != "--cap must not be negative" {
		t.Fatalf("refused add: %+v", res)
	}
	if _, err := a.connectionsCall(context.Background())("add", `{"kind":"pc"}`); err == nil {
		t.Error("a PC added from the page")
	}
}

// The fleet controller connects from the page with box setup cloudflare, which takes no token on
// stdin (#464), and only while there is none: again would make new tokens for every host.
func TestConnectionsAddCloudflare(t *testing.T) {
	dir := setupConfigDir(t)
	r := &setupRunner{reply: func(c Cmd) (Result, error) {
		if strings.HasSuffix(strings.Join(c.Args, " "), "whoami") {
			return Result{Stdout: "You are not authenticated. Please run `wrangler login`."}, nil
		}
		return Result{}, nil
	}}
	a := &App{R: r, Out: io.Discard, Err: io.Discard, Warn: func(string) {}}
	got, err := a.connectionsCall(context.Background())("add", `{"kind":"cloudflare"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res := got.(connResult); res.OK || !strings.Contains(res.Error, "wrangler login") || !strings.Contains(res.Log, "Workers Free plan") {
		t.Fatalf("not signed in: %+v", res)
	}
	os.MkdirAll(dir, 0o700)
	tok := filepath.Join(dir, "controller-token")
	if err := os.WriteFile(tok, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "controller.json"), []byte(`{"url":"https://c.example.workers.dev","token_file":"`+filepath.ToSlash(tok)+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := len(r.calls)
	if _, err := a.connectionsCall(context.Background())("add", `{"kind":"cloudflare"}`); err == nil || !strings.Contains(err.Error(), "connected already") {
		t.Fatalf("second connect: %v", err)
	}
	if len(r.calls) != calls {
		t.Errorf("ran wrangler for a second connect: %v", r.calls[calls:])
	}
	// A controller.json that can't be read is mended from a terminal too, and the refusal says so.
	if err := os.WriteFile(filepath.Join(dir, "controller.json"), []byte(`{`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.connectionsCall(context.Background())("add", `{"kind":"cloudflare"}`); err == nil || !strings.Contains(err.Error(), "can't be used") {
		t.Fatalf("broken controller.json: %v", err)
	}
}

func TestHostsRemoveDefaultHostWithoutHostsJSON(t *testing.T) {
	a, dir, _, errb := connTestApp(t, "", nil)
	os.Remove(filepath.Join(dir, "hosts.json"))
	if c := run(context.Background(), a, []string{"hosts", "remove", "pc"}, nil); c != 1 || !strings.Contains(errb.String(), "only host") {
		t.Fatalf("exit %d: %s", c, errb)
	}
}

func TestHostsSetRefusedFirstLeavesTheRunnerAlone(t *testing.T) {
	srv := newFakeRunnerV1(t)
	// Turning a host off needs a fleet manager, and there is none.
	a, _, _, errb := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc","project":"agents"},{"name":"modal","kind":"modal","endpoint":"ENDPOINT","token_file":"modal-token.json"}]}`, srv)
	if c := run(context.Background(), a, []string{"hosts", "set", "modal", "--off", "--cap", "99"}, nil); c != 1 || !strings.Contains(errb.String(), noManagerOff) {
		t.Fatalf("exit %d: %s", c, errb)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.configPuts) != 0 {
		t.Fatalf("runner changed: %v", srv.configPuts)
	}
}

func TestSetupModalRefusesANameThatIsAPath(t *testing.T) {
	a, _, _, _ := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc","project":"agents"}]}`, nil)
	got, _ := a.connectionsCall(context.Background())("add", `{"kind":"modal","values":{"name":"../../x"},"secrets":{"token-id":"a","token-secret":"b"}}`)
	if res := got.(connResult); res.OK || !strings.Contains(res.Error, "--name must be") {
		t.Fatalf("%+v", res)
	}
	got, _ = a.connectionsCall(context.Background())("set", `{"kind":"pc","name":"pc","values":{"priority":"high"}}`)
	if res := got.(connResult); res.OK || !strings.HasPrefix(res.Error, "invalid value") {
		t.Fatalf("bad flag value: %+v", res)
	}
}

// --role overflow marks a host for overflow; --role always-on takes the key out (#439).
func TestHostsSetRole(t *testing.T) {
	a, dir, _, errb := connTestApp(t, twoPCs, nil)
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--role", "overflow"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	top, hosts := readHostsJSON(t, dir)
	if hosts[1]["role"] != "overflow" || hosts[0]["note"] != "kept" || top["comment"] != "stays" {
		t.Fatalf("hosts.json: %v", top)
	}
	got, err := a.configuredHosts()
	if err != nil || len(got) != 2 || !got[1].overflow() || got[0].overflow() || got[1].Priority != overflowPriority {
		t.Fatalf("configured: %+v, %v", got, err)
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--role", "always-on"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["role"] != nil {
		t.Fatalf("always-on left a role: %v", hosts[1])
	}
	if got, err := a.configuredHosts(); err != nil || got[1].overflow() || got[1].Priority != 0 {
		t.Fatalf("after always-on: %+v, %v", got, err)
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--role", "spare"}, nil); c != 1 || !strings.Contains(errb.String(), "--role must be") {
		t.Fatalf("bad role: exit %d: %s", c, errb)
	}
}

func TestConnectionsStopPausesTheRunnerStopsItsJobsAndProbesAgain(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, _, _, _ := connTestApp(t, pcAndModal, srv)
	srv.mu.Lock()
	srv.jobs["r.20261209-120000-abc"] = &fakeCloudJob{job: cloudJob{ID: "r.20261209-120000-abc", State: "running"}}
	srv.mu.Unlock()
	got, err := a.connectionsCall(context.Background())("stop", `{"name":"modal"}`)
	if err != nil {
		t.Fatal(err)
	}
	res := got.(connResult)
	if !res.OK || !strings.Contains(res.Log, "paused modal and stopped 1 job") {
		t.Fatalf("result: %+v", res)
	}
	srv.mu.Lock()
	paused, state, probes := srv.paused, srv.jobs["r.20261209-120000-abc"].job.State, srv.probeHits
	srv.mu.Unlock()
	if !paused || state != "cancelled" {
		t.Errorf("paused %v, job %s", paused, state)
	}
	if probes != 1 {
		t.Errorf("probes after the stop: %d, want 1", probes)
	}

	got, _ = a.connectionsCall(context.Background())("resume", `{"name":"modal"}`)
	if res := got.(connResult); !res.OK || !strings.Contains(res.Log, "resumed modal") {
		t.Fatalf("resume: %+v", res)
	}
	srv.mu.Lock()
	paused = srv.paused
	srv.mu.Unlock()
	if paused {
		t.Error("runner still paused after resume")
	}

	got, _ = a.connectionsCall(context.Background())("stop", `{"name":"pc"}`)
	if res := got.(connResult); res.OK || !strings.Contains(res.Error, "not a cloud host") {
		t.Fatalf("stop on a PC: %+v", res)
	}
}

func TestConnectionsStopNeedsANameAndSaysWhenTheRunnerRefuses(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, _, _, _ := connTestApp(t, pcAndModal, srv)
	if _, err := a.connectionsCall(context.Background())("stop", `{}`); err == nil {
		t.Fatal("stop with no name: no error")
	}
	srv.mu.Lock()
	srv.wantHeaders = map[string]string{"X-Runner-Key": "other"}
	srv.mu.Unlock()
	got, err := a.connectionsCall(context.Background())("stop", `{"name":"modal"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res := got.(connResult); res.OK || res.Error == "" {
		t.Fatalf("refused stop: %+v", res)
	}
	srv.mu.Lock()
	probes := srv.probeHits
	srv.mu.Unlock()
	if probes != 0 {
		t.Errorf("probed %d times after a failed stop", probes)
	}
}

// With no fleet controller, the page offers the hosts the owner already has as its home beside
// Cloudflare, says of each what box setup manager would, and runs that command (#530). With one
// set, the list says where it is and the page can't set another.
func TestConnectionsOffersAHostAsTheController(t *testing.T) {
	const pcURL, lentURL = "https://pc.example.ts.net", "https://agent-box-lent.example.ts.net"
	a, dir, _, _ := connTestApp(t, `{"hosts":[
		{"name":"pc","remote":"pc","project":"agents","dashboard_url":"`+pcURL+`/"},
		{"name":"lent","remote":"lent","project":"agents","role":"overflow","dashboard_url":"`+lentURL+`"},
		{"name":"den","remote":"den","project":"agents"}]}`, nil)
	// The list probes the three hosts at once, and setupRunner keeps its calls unguarded.
	a.R = noIncus{}
	var asked atomic.Int32
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		if req.URL.Host == "pc.example.ts.net" && req.URL.Path == "/api/state" {
			asked.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"machines":[{"id":"pc","noTray":true}],"boxes":[],"jobs":[]}`))}, nil
		}
		return nil, errors.New("dial tcp: no route to host")
	}
	call := a.connectionsCall(context.Background())
	managerKind := func() (connList, connKind) {
		t.Helper()
		got, err := call("list", "")
		if err != nil {
			t.Fatal(err)
		}
		l := got.(connList)
		i := slices.IndexFunc(l.Kinds, func(k connKind) bool { return k.ID == "manager" })
		if i < 0 {
			t.Fatalf("no manager kind: %+v", l.Kinds)
		}
		return l, l.Kinds[i]
	}
	// The list's probe found no PC here (the test's incus answers nothing), so a host that
	// didn't answer isn't asked again: it gets the command's "couldn't ask" line at once.
	_, k := managerKind()
	if asked.Load() != 0 || !strings.Contains(k.Cost, "- pc: Couldn't ask pc.example.ts.net") {
		t.Fatalf("a host that is down was asked %d times:\n%s", asked.Load(), k.Cost)
	}
	// A host that answered the probe is asked what it is.
	hosts, err := a.configuredHosts()
	if err != nil {
		t.Fatal(err)
	}
	kinds := a.managerKinds(context.Background(), hosts, nil)
	k = kinds[slices.IndexFunc(kinds, func(k connKind) bool { return k.ID == "manager" })]
	if asked.Load() != 1 || !k.Connectable || !k.Once || k.Slot != managerSlot || len(k.Connect) != 1 {
		t.Fatalf("manager kind (asked %d): %+v", asked.Load(), k)
	}
	f := k.Connect[0]
	if f.Flag != "url" || f.Type != "choice" || f.Default != pcURL || !slices.Equal(f.Choices, [][2]string{{pcURL, "pc"}, {lentURL, "lent (sleeps)"}}) {
		t.Fatalf("the url field: %+v", f)
	}
	for _, want := range []string{"Choose a host that's always on", "- pc: pc.example.ts.net is a server with no tray", "- lent: WARNING: agent-box-lent.example.ts.net is an overflow host"} {
		if !strings.Contains(k.Cost, want) {
			t.Errorf("cost lacks %q:\n%s", want, k.Cost)
		}
	}
	// The kinds box keeps aren't changed by one list's choices.
	if ck, _ := connKindOf("manager"); ck.Connect[0].Type != "text" || ck.Cost != managerCostText {
		t.Fatalf("connKinds changed: %+v", ck)
	}

	got, err := call("add", `{"kind":"manager","values":{"url":"`+pcURL+`"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if res := got.(connResult); !res.OK || !strings.Contains(res.Log, "On the manager host") {
		t.Fatalf("connect: %+v", res)
	}
	if url, _, _ := readControllerMove(filepath.Join(dir, "controller.json")); url != pcURL {
		t.Fatalf("controller.json names %q", url)
	}

	l, k := managerKind()
	c := l.Connections[len(l.Connections)-1]
	if c.Name != "controller" || c.Kind != "manager" || c.Where != pcURL || !strings.HasPrefix(c.Line, "On pc's boxd · ") {
		t.Fatalf("the controller's row: %+v", c)
	}
	if k.Connect[0].Type != "text" {
		t.Errorf("hosts offered with a controller set: %+v", k.Connect[0])
	}
	for _, kind := range []string{"manager", "cloudflare"} {
		if _, err := call("add", `{"kind":"`+kind+`","values":{"url":"`+lentURL+`"}}`); err == nil || !strings.Contains(err.Error(), "connected already") {
			t.Errorf("a second %s: %v", kind, err)
		}
	}
	if url, _, _ := readControllerMove(filepath.Join(dir, "controller.json")); url != pcURL {
		t.Fatalf("a refused connect changed controller.json: %q", url)
	}
}

// noIncus is a machine where no incus remote answers; unlike setupRunner it keeps nothing, so
// hosts probed at the same time can share it.
type noIncus struct{}

func (noIncus) Run(context.Context, Cmd) (Result, error) {
	return Result{}, errors.New("incus: remote unreachable")
}

// The page draws the connections before any host is asked (op hosts), then asks for each on its own
// (op probe), so one that is slow holds up only its own row.
func TestConnectionsInParts(t *testing.T) {
	srv := newFakeRunnerV1(t)
	a, _, _, _ := connTestApp(t, `{"hosts":[
		{"name":"pc","remote":"pc","project":"agents","role":"overflow","priority":3},
		{"name":"modal","kind":"modal","endpoint":"ENDPOINT","token_file":"modal-token.json","mode":"sandbox"},
		{"name":"stuck","kind":"modal","endpoint":"https://stuck.example","token_file":"modal-token.json"}]}`, srv)
	a.R = noIncus{}
	var asked atomic.Int32
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		asked.Add(1)
		if req.URL.Host == "stuck.example" {
			t.Error("asked a host the page didn't name")
		}
		return srv.doHTTP(req)
	}
	call := a.connectionsCall(context.Background())
	got, err := call("hosts", "")
	if err != nil {
		t.Fatal(err)
	}
	l := got.(connList)
	if asked.Load() != 0 || len(l.Connections) != 3 || len(l.Kinds) != len(connKinds) || l.Order != nil {
		t.Fatalf("hosts (asked %d): %+v", asked.Load(), l)
	}
	for _, c := range l.Connections {
		if c.State != "checking" || c.Line != "" || c.ID != c.Name {
			t.Errorf("before it is asked: %+v", c)
		}
	}
	if v := l.Connections[0].Values; v["role"] != "overflow" || v["priority"] != "3" {
		t.Errorf("the PC's options: %v", v)
	}
	// What only the runner knows is left out, not shown as something else.
	if v := l.Connections[1].Values; v["mode"] != "sandbox" || len(v) != 2 {
		t.Errorf("the runner's options: %v", v)
	}

	got, err = call("probe", `{"name":"modal"}`)
	if err != nil {
		t.Fatal(err)
	}
	if c := got.(connection); c.State != "ok" || c.Values["cap"] != "25" || !strings.Contains(c.Line, "~$3.16 of $25.00 this month") {
		t.Errorf("probe: %+v", c)
	}
	got, err = call("probe", `{"name":"pc"}`)
	if err != nil {
		t.Fatal(err)
	}
	if c := got.(connection); c.State != "down" || !strings.Contains(c.Line, "remote unreachable") {
		t.Errorf("probe of a PC that is down: %+v", c)
	}
	if _, err := call("probe", `{"name":"gone"}`); err == nil || !strings.Contains(err.Error(), `no host named "gone"`) {
		t.Errorf("probe of no host: %v", err)
	}
}

// Op fleet gives the controller's part, and keeps the order for the next op hosts, which says that
// its copy may be behind.
func TestConnectionsFleetPart(t *testing.T) {
	a, _, _, _, _, url := orderEditApp(t, map[string]int{"main-pc": 1}, true)
	call := a.connectionsCall(context.Background())
	hosts := func() connList {
		t.Helper()
		got, err := call("hosts", "")
		if err != nil {
			t.Fatal(err)
		}
		return got.(connList)
	}
	l := hosts()
	if c := l.Connections[len(l.Connections)-1]; c.ID != "" || c.Where != url || c.State != "checking" || l.Order != nil {
		t.Fatalf("before the controller is asked: %+v", l)
	}
	got, err := call("fleet", "")
	if err != nil {
		t.Fatal(err)
	}
	f := got.(fleetConnection)
	if f.Controller == nil || f.Controller.State != "ok" || f.Order == nil || f.Order.Hosts["main-pc"] != 1 || f.Order.Cached || len(f.Kinds) != len(connKinds) {
		t.Fatalf("fleet: %+v", f)
	}
	if l = hosts(); l.Order == nil || !l.Order.Cached || l.Order.Hosts["main-pc"] != 1 {
		t.Fatalf("the kept order: %+v", l.Order)
	}
}
