package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestConnectionsAgentsJoinAndLeave(t *testing.T) {
	home := isolateHome(t)
	for _, d := range []string{".claude", ".claude_work", ".codex", filepath.Join(".gemini", "config"), filepath.Join(".t3", "userdata")} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A T3 Code Claude provider with its own home: its sessions use it as CLAUDE_CONFIG_DIR, which
	// box app's environment doesn't have.
	work := filepath.Join(home, ".claude_work")
	settings, _ := json.Marshal(map[string]any{"providerInstances": map[string]any{
		"claude_work": map[string]any{"driver": "claudeAgent", "config": map[string]any{"homePath": work}},
		"codex":       map[string]any{"driver": "codex"},
	}})
	write(t, filepath.Join(home, ".t3", "userdata", "settings.json"), string(settings))
	agents := &fakeAgents{registered: map[string]bool{}}
	c := joinConfig{
		R: agents,
		LookPath: func(name string) (string, error) {
			if name == "claude" {
				return filepath.Join(home, "bin", "claude.exe"), nil
			}
			return "", errors.New("not found")
		},
		Home: home, Exe: filepath.Join(home, "bin", "box.exe"), Out: io.Discard,
	}
	a := &App{Out: io.Discard, Err: io.Discard, Warn: func(string) {}}
	a.JoinConfig = func(out io.Writer) (joinConfig, error) { c := c; c.Out = out; return c, nil }
	call := a.connectionsCall(context.Background())
	status := func() map[string]agentState {
		t.Helper()
		got, err := call("agents", "")
		if err != nil {
			t.Fatal(err)
		}
		info := got.(agentsInfo)
		if info.Manual == "" {
			t.Error("no manual server entry")
		}
		m := map[string]agentState{}
		for _, s := range info.Agents {
			if s.Name == "Claude Code" && s.Where == work {
				s.Name += "@" + work // two Claude rows
			}
			m[s.Name] = s
		}
		return m
	}
	before := status()
	if len(before) != 4 || before["Claude Code@"+work].Where != work {
		t.Fatalf("agents = %+v", before)
	}
	for name, s := range before {
		if s.MCP || s.Skill {
			t.Errorf("%s joined before join: %+v", name, s)
		}
	}
	if before["Codex"].Note == "" || before["Claude Code"].Note != "" || before["Claude Code"].Hook {
		t.Errorf("notes: %+v", before)
	}

	got, err := call("join", "")
	if res := got.(connResult); err != nil || !res.OK {
		t.Fatalf("join: %+v %v", res, err)
	}
	// claude mcp add ran in each Claude home, the T3 one pointed at by CLAUDE_CONFIG_DIR.
	if !agents.registered["claudeCLAUDE_CONFIG_DIR="+work] || !agents.registered["claude"] {
		t.Errorf("registered = %v", agents.registered)
	}
	// It is faked, so write what it writes; Antigravity's file join writes itself.
	box := `{"mcpServers":{"box":{"command":"box","args":["mcp"]}}}`
	write(t, filepath.Join(home, ".claude.json"), box)
	write(t, filepath.Join(work, ".claude.json"), "\ufeff"+box)
	write(t, filepath.Join(home, ".codex", "config.toml"), "model = \"x\"\n\n[mcp_servers.box]\ncommand = \"box\"\n")
	after := status()
	for name, s := range after {
		if !s.MCP || !s.Skill || !s.Hook {
			t.Errorf("%s not joined after join: %+v", name, s)
		}
	}

	got, err = call("leave", "")
	if res := got.(connResult); err != nil || !res.OK {
		t.Fatalf("leave: %+v %v", res, err)
	}
	// Leave takes the server out of every Claude home join put it in, the T3 one too.
	if agents.has("claude") {
		t.Errorf("still registered after leave: %v", agents.registered)
	}
	for name, s := range status() {
		if s.Skill || name == "Antigravity" && s.MCP || name == "Claude Code" && s.Hook {
			t.Errorf("%s still joined after leave: %+v", name, s)
		}
	}
}

func TestConnectionsJoinWithNoAgentSaysSo(t *testing.T) {
	home := isolateHome(t)
	c := joinConfig{Home: home, Exe: filepath.Join(home, "box.exe"), Out: io.Discard,
		LookPath: func(string) (string, error) { return "", os.ErrNotExist }}
	a := &App{Out: io.Discard, Err: io.Discard, Warn: func(string) {}}
	a.JoinConfig = func(out io.Writer) (joinConfig, error) { c := c; c.Out = out; return c, nil }
	call := a.connectionsCall(context.Background())
	got, _ := call("agents", "")
	if info := got.(agentsInfo); len(info.Agents) != 0 {
		t.Fatalf("agents = %+v", info.Agents)
	}
	got, _ = call("join", "")
	if res := got.(connResult); res.OK || res.Error != "no coding agent found" {
		t.Fatalf("join = %+v", res)
	}
}
