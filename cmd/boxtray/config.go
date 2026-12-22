package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// config is the tray's persisted settings: the mode Tyler picked, which the tray writes, and an
// optional dashboard address, which only a person writes (dashboard.go).
type config struct {
	Mode         mode.Mode `json:"mode"`
	DashboardURL string    `json:"dashboard_url,omitempty"`
}

// configPath is %APPDATA%\agent-box\boxtray.json on Windows.
func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agent-box", "boxtray.json"), nil
}

type cachedConfig struct {
	path  string
	mtime time.Time
	size  int64
	valid bool
	cfg   config
}

var cfgCache struct {
	mu    sync.Mutex
	entry cachedConfig
}

func loadConfig(path string) (config, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return config{}, false
	}
	cfgCache.mu.Lock()
	if cfgCache.entry.valid && cfgCache.entry.path == path &&
		cfgCache.entry.size == fi.Size() && cfgCache.entry.mtime.Equal(fi.ModTime()) {
		c := cfgCache.entry.cfg
		cfgCache.mu.Unlock()
		return c, true
	}
	cfgCache.mu.Unlock()

	b, err := os.ReadFile(path)
	if err != nil {
		return config{}, false
	}
	var c config
	if json.Unmarshal(b, &c) != nil {
		return config{}, false
	}
	cfgCache.mu.Lock()
	cfgCache.entry = cachedConfig{path: path, mtime: fi.ModTime(), size: fi.Size(), valid: true, cfg: c}
	cfgCache.mu.Unlock()
	return c, true
}

func invalidateConfigCache(path string) {
	cfgCache.mu.Lock()
	if cfgCache.entry.path == path {
		cfgCache.entry.valid = false
	}
	cfgCache.mu.Unlock()
}

// loadMode returns the saved mode. A missing, corrupt or unknown value gives
// My PC, the safe choice on a gaming machine.
func loadMode(path string) mode.Mode {
	c, ok := loadConfig(path)
	if !ok {
		return mode.MyPC
	}
	if m, ok := mode.Parse(string(c.Mode)); ok {
		return m
	}
	return mode.MyPC
}

// loadDashboardURL returns boxtray.json's dashboard_url, or "" when it has none.
func loadDashboardURL(path string) string {
	c, ok := loadConfig(path)
	if !ok {
		return ""
	}
	return c.DashboardURL
}

var saveMu sync.Mutex // a click and an adopted request may save at once

// saveMode writes the mode to boxtray.json. host.json has the pick the
// enforcers act on; this copy is for a release from before it.
func saveMode(path string, m mode.Mode) error {
	saveMu.Lock()
	defer saveMu.Unlock()
	return saveKeys(path, map[string]any{"mode": m})
}

// saveKeys writes keys to a JSON file atomically, keeping every other key it
// has. The caller holds the file's lock.
func saveKeys(path string, set map[string]any) error {
	keys := map[string]json.RawMessage{}
	if b, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(b, &keys) != nil {
			keys = map[string]json.RawMessage{} // a corrupt file is replaced, as before
		}
	}
	for k, v := range set {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		keys[k] = b
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	invalidateConfigCache(path)
	return nil
}
