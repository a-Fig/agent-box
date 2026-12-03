package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// hostState is host.json: the chosen mode where both enforcers can read it
// while WSL is off, and the owner's shutdown setting. Mode and At are the
// same pair as mode.ProjectChosenKey, and the newer At wins. A seeded pick has
// no time here, so any timed one replaces it. Only the active enforcer writes
// them; only a person writes WSLShutdown.
type hostState struct {
	Mode        mode.Mode `json:"mode"` // "" when no pick is saved
	At          time.Time `json:"at"`
	WSLShutdown bool      `json:"wsl_shutdown"`
}

// hostFile reads and writes host.json, in %LOCALAPPDATA%\agent-box. The tray
// and the headless enforcer run as the same Windows user.
type hostFile struct {
	path string
	mu   sync.Mutex // a click and an adopted request may save at once
}

func newHostFile() *hostFile {
	return &hostFile{path: filepath.Join(filepath.Dir(logPath()), "host.json")}
}

// load returns what the file says. A missing or corrupt file has no pick and
// leaves the shutdown off.
func (h *hostFile) load() hostState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.read()
}

func (h *hostFile) read() hostState {
	var s hostState
	b, err := os.ReadFile(h.path)
	if err != nil || json.Unmarshal(b, &s) != nil {
		return hostState{}
	}
	if _, ok := mode.Parse(string(s.Mode)); !ok {
		s.Mode, s.At = "", time.Time{}
	}
	return s
}

// save stores a pick, unless the file already has a newer one.
func (h *hostFile) save(m mode.Mode, at time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.read().At.After(at) {
		return nil
	}
	return saveKeys(h.path, map[string]any{"mode": m, "at": at})
}
