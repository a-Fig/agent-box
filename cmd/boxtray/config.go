package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// config is boxtray.json: an optional dashboard address, which only a person writes
// (dashboard.go). The mode an older tray kept there is ignored; host.json has the pick.
type config struct {
	DashboardURL string `json:"dashboard_url,omitempty"`
}

// configPath is %APPDATA%\agent-box\boxtray.json on Windows.
func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agent-box", "boxtray.json"), nil
}

// loadDashboardURL returns boxtray.json's dashboard_url, or "" when it has none.
func loadDashboardURL(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var c config
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	return c.DashboardURL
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
	return os.Rename(tmp, path)
}
