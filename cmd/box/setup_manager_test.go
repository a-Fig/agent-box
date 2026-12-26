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
	"strings"
	"testing"
)

func TestSetupManager(t *testing.T) {
	dir := setupConfigDir(t)
	_ = os.MkdirAll(dir, 0o700)
	controllerPath := filepath.Join(dir, "controller.json")
	_ = os.WriteFile(controllerPath, []byte(`{"url":"https://old.workers.dev","token_file":"old","note":"kept"}`), 0o644)
	r := &setupRunner{}
	var out, errb bytes.Buffer
	a := &App{R: r, Out: &out, Err: &errb, HTTP: managerState(t, `{"machines":[{"id":"srv","noTray":true}],"boxes":[],"jobs":[]}`)}
	const url = "https://agent-box.example.ts.net"
	if code := run(context.Background(), a, []string{"setup", "manager", "--url", url + "/"}, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if len(r.calls) != 0 {
		t.Errorf("ran commands: %v", r.calls)
	}
	var cfg map[string]string
	b, _ := os.ReadFile(controllerPath)
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	clientFile := filepath.Join(dir, "controller-client-token")
	if cfg["url"] != url || cfg["token_file"] != clientFile || cfg["note"] != "kept" {
		t.Fatalf("controller.json = %s", b)
	}
	host, _ := os.ReadFile(filepath.Join(dir, "controller-host-token"))
	client, _ := os.ReadFile(clientFile)
	h, c := strings.TrimSpace(string(host)), strings.TrimSpace(string(client))
	if len(h) != 64 || len(c) != 64 || h == c {
		t.Fatalf("tokens: host %q client %q", h, c)
	}
	s := out.String()
	if strings.Contains(s, h) || strings.Contains(s, c) {
		t.Fatal("a token was printed")
	}
	for _, want := range []string{`"manager"`, `"client_token_file"`, `"http://127.0.0.1:7766"`, `"url": "` + url + `"`, "curl -s " + url + "/v1/health", "always on"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
}

func TestSetupManagerDryRunWritesNothing(t *testing.T) {
	dir := setupConfigDir(t)
	var out, errb bytes.Buffer
	a := &App{R: &setupRunner{}, Out: &out, Err: &errb}
	if code := run(context.Background(), a, []string{"setup", "manager", "--dry-run", "--url", "https://pc.example.ts.net"}, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dry run created %s", dir)
	}
	for _, want := range []string{"dry run", `"url": "https://pc.example.ts.net"`, `"manager"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out.String())
		}
	}

	// With a config already there, a dry run leaves it as it was.
	_ = os.MkdirAll(dir, 0o700)
	const old = `{"url":"https://old.workers.dev","token_file":"old"}`
	_ = os.WriteFile(filepath.Join(dir, "controller.json"), []byte(old), 0o644)
	if code := run(context.Background(), a, []string{"setup", "manager", "--dry-run", "--url", "https://pc.example.ts.net"}, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "controller.json")); string(b) != old {
		t.Fatalf("dry run changed controller.json: %s", b)
	}
}

// A re-run, or a move from box setup cloudflare, keeps the tokens hosts already have.
func TestSetupManagerKeepsExistingTokens(t *testing.T) {
	dir := setupConfigDir(t)
	_ = os.MkdirAll(dir, 0o700)
	hostFile := filepath.Join(dir, "controller-host-token")
	_ = os.WriteFile(hostFile, []byte("existing-host-token\n"), 0o600)
	var out, errb bytes.Buffer
	a := &App{R: &setupRunner{}, Out: &out, Err: &errb, HTTP: managerState(t, "")}
	if code := run(context.Background(), a, []string{"setup", "manager", "--url", "https://pc.example.ts.net"}, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if b, _ := os.ReadFile(hostFile); string(b) != "existing-host-token\n" {
		t.Fatalf("host token replaced: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "controller-client-token")); len(strings.TrimSpace(string(b))) != 64 {
		t.Fatalf("missing client token not made: %q", b)
	}
}

func TestSetupManagerRefusesBadURL(t *testing.T) {
	setupConfigDir(t)
	for _, url := range []string{"", "http://pc.example.ts.net", "https://pc.example.ts.net/v1", "https://user:pw@pc.example.ts.net", "pc",
		"https://pc.example.ts.net:8443", "https://pc.example.ts.net?x=1"} {
		var out, errb bytes.Buffer
		a := &App{R: &setupRunner{}, Out: &out, Err: &errb}
		if code := run(context.Background(), a, []string{"setup", "manager", "--url", url}, nil); code != 1 || !strings.Contains(errb.String(), "tailnet address") {
			t.Errorf("--url %q: exit %d: %s", url, code, errb.String())
		}
	}
}

// managerState is the manager-to-be's boxd answering GET /api/state with body, or not answering
// when body is empty. Setup asks it once, and asks nothing else.
func managerState(t *testing.T, body string) func(*http.Request) (*http.Response, error) {
	t.Helper()
	asked := 0
	return func(req *http.Request) (*http.Response, error) {
		if asked++; asked > 1 || req.Method != http.MethodGet || req.URL.Path != "/api/state" {
			t.Errorf("setup asked %s %s (question %d), want one GET /api/state", req.Method, req.URL, asked)
		}
		if body == "" {
			return nil, errors.New("dial tcp: no route to host")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

// Setup says what kind of machine the manager would be, and warns when it is one that sleeps
// (#528). It goes on either way: the choice is the owner's.
func TestSetupManagerWarnsWhenTheManagerSleeps(t *testing.T) {
	here, _ := os.Hostname()
	here, _, _ = strings.Cut(here, ".")
	for name, c := range map[string]struct {
		url, state string
		dry        bool
		want       string
		warn       bool
	}{
		"an overflow host":        {"https://lent.example.ts.net", `{"machines":[{"config":{"overflow":true},"noTray":true}],"boxes":[],"jobs":[]}`, false, "WARNING: lent.example.ts.net is an overflow host", true},
		"a PC with a tray":        {"https://pc.example.ts.net", `{"machines":[{"id":"pc","enforcer":"tray"}],"boxes":[],"jobs":[]}`, false, "WARNING: pc.example.ts.net is a Windows PC its owner uses", true},
		"a PC, headless enforcer": {"https://pc.example.ts.net", `{"machines":[{"id":"pc","trayLastSeen":"2026-12-10T05:00:00Z"}],"boxes":[],"jobs":[]}`, false, "WARNING: pc.example.ts.net is a Windows PC its owner uses", true},
		// v0.2.0's boxd doesn't send noTray: a Linux server on it must not be called a PC.
		"an older boxd": {"https://old.example.ts.net", `{"machines":[{"id":"pc"}],"boxes":[],"jobs":[]}`, false, "old.example.ts.net doesn't say whether it is a server or a PC", false},
		// An overflow host is off most of the time: hosts.json names it, and nothing is asked.
		"an overflow host, off":  {"https://agent-box-lent.example.ts.net", "never asked", false, "WARNING: agent-box-lent.example.ts.net is an overflow host", true},
		"its waker's machine":    {"https://lent-machine.example.ts.net", "never asked", true, "WARNING: lent-machine.example.ts.net is an overflow host", true},
		"a server":               {"https://nas.example.ts.net", `{"machines":[{"noTray":true}],"boxes":[],"jobs":[]}`, false, "nas.example.ts.net is a server with no tray: a good manager", false},
		"no answer":              {"https://off.example.ts.net", "", false, "Couldn't ask off.example.ts.net what kind of machine it is", false},
		"not a boxd":             {"https://web.example.ts.net", `<html>`, false, "Couldn't ask web.example.ts.net", false},
		"a dry run asks nothing": {"https://pc.example.ts.net", "never asked", true, "dry run: pc.example.ts.net isn't asked", false},
		"this machine":           {"https://" + strings.ToLower(here) + ".example.ts.net", "never asked", false, "is the machine this command runs on", true},
	} {
		if name == "this machine" && here == "" {
			continue
		}
		dir := setupConfigDir(t)
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[{"name":"pc","remote":"pc"},
			{"name":"lent","remote":"lent","project":"agents","role":"overflow","dashboard_url":"https://agent-box-lent.example.ts.net","wake":"https://lent-machine.example.ts.net:7790"}]}`), 0o644)
		var out, errb bytes.Buffer
		a := &App{R: &setupRunner{}, Out: &out, Err: &errb, Project: "agents", HTTP: managerState(t, c.state)}
		if c.state == "never asked" {
			a.HTTP = func(req *http.Request) (*http.Response, error) {
				t.Errorf("%s: asked %s %s", name, req.Method, req.URL)
				return nil, errors.New("not asked")
			}
		}
		args := []string{"setup", "manager", "--url", c.url}
		if c.dry {
			args = append(args, "--dry-run")
		}
		if code := run(context.Background(), a, args, nil); code != 0 {
			t.Errorf("%s: exit %d: %s", name, code, errb.String())
			continue
		}
		s := out.String()
		if !strings.Contains(s, c.want) || strings.Contains(s, "box setup cloudflare (never sleeps") != c.warn {
			t.Errorf("%s: want %q (warning %v) in:\n%s", name, c.want, c.warn, s)
		}
		// The steps still follow the warning.
		if !strings.Contains(s, `"manager"`) {
			t.Errorf("%s: setup stopped after the warning:\n%s", name, s)
		}
	}
}
