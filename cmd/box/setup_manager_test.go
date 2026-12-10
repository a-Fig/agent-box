package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	a := &App{R: r, Out: &out, Err: &errb}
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
	a := &App{R: &setupRunner{}, Out: &out, Err: &errb}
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
