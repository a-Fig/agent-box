package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// agentState is one coding agent's home on this laptop as the Connections page shows it (#466):
// whether box join's MCP server and skill are there. It reads the agents' own config files, so it
// runs no agent CLI.
type agentState struct {
	Name  string `json:"name"`  // Claude Code, Codex or Antigravity
	Where string `json:"where"` // its config folder
	MCP   bool   `json:"mcp"`   // box mcp is registered there
	Skill bool   `json:"skill"` // the box skill is installed there
	// Hook is Claude Code's box hook in settings.json; always true for the others, which have none.
	Hook bool   `json:"hook"`
	Note string `json:"note,omitempty"`
}

// agentsInfo is the page's Agents section: each agent box join would set up, and the server entry
// to add by hand to any other.
type agentsInfo struct {
	Agents []agentState `json:"agents"`
	Manual string       `json:"manual"`
}

func joinStatus(c joinConfig) agentsInfo {
	f := c.findAgents()
	info := agentsInfo{Agents: []agentState{}, Manual: manualMCP(c.Exe)}
	skill := func(dir string) bool { return isFile(filepath.Join(dir, "skills", "box", "SKILL.md")) }
	for _, d := range f.claudeDirs {
		s := agentState{Name: "Claude Code", Where: d, MCP: jsonHasBox(c.claudeMCPFile(d)), Skill: skill(d), Hook: hasBoxHook(filepath.Join(d, "settings.json"))}
		if f.cli["claude"] == "" {
			s.Note = "claude isn't on PATH here"
		}
		info.Agents = append(info.Agents, s)
	}
	if h := f.codexHome; h != "" {
		s := agentState{Name: "Codex", Where: h, MCP: tomlHasBox(filepath.Join(h, "config.toml")), Skill: skill(h), Hook: true}
		if f.cli["codex"] == "" {
			s.Note = "codex isn't on PATH here"
		}
		info.Agents = append(info.Agents, s)
	}
	for _, h := range f.agHomes {
		info.Agents = append(info.Agents, agentState{Name: "Antigravity", Where: h,
			MCP: jsonHasBox(filepath.Join(h, "config", "mcp_config.json")), Skill: skill(filepath.Join(h, "config")), Hook: true})
	}
	return info
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// jsonHasBox says whether a JSON config's mcpServers names box.
func jsonHasBox(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(bytes.TrimPrefix(b, utf8BOM), &cfg) != nil {
		return false
	}
	_, ok := cfg.MCPServers["box"]
	return ok
}

// hasBoxHook says whether a Claude Code settings.json has box's PostToolUse hook (hook.go).
func hasBoxHook(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var s struct {
		Hooks struct {
			PostToolUse []struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"PostToolUse"`
		} `json:"hooks"`
	}
	if json.Unmarshal(bytes.TrimPrefix(b, utf8BOM), &s) != nil {
		return false
	}
	for _, g := range s.Hooks.PostToolUse {
		for _, h := range g.Hooks {
			if isBoxHook.MatchString(h.Command) {
				return true
			}
		}
	}
	return false
}

// tomlHasBox says whether Codex's config.toml has an [mcp_servers.box] table, as codex mcp add
// writes it.
func tomlHasBox(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := strings.ReplaceAll(strings.TrimSpace(sc.Text()), " ", "")
		if line == "[mcp_servers.box]" || line == `[mcp_servers."box"]` {
			return true
		}
	}
	return false
}
