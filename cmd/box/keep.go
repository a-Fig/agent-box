package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// How long a run's kept files last (#855): what the run asked for (--keep-for), else keep_for in
// hosts.json, else jobrun.KeepDefault. box works it out for every host, so one setting covers the
// PC's jobs and the cloud's.

// parseKeepFor reads a keep time: days ("7d"), or a Go duration ("48h").
func parseKeepFor(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(min(max(n, 0), 1000)) * 24 * time.Hour // a huge number of days would wrap
	}
	if err != nil || d < time.Minute || d > jobrun.KeptFor {
		return 0, fmt.Errorf(`%q: give a time like "48h" or "7d", at most 7 days`, s)
	}
	return d, nil
}

// runKeepFor is how long this run's kept files last; 0 for a run that keeps none.
func runKeepFor(o RunOpts) (time.Duration, error) {
	switch {
	case len(o.Keep) == 0 && o.KeepFor != 0:
		return 0, errors.New("a keep time needs a path to keep")
	case len(o.Keep) == 0:
		return 0, nil
	case o.KeepFor != 0:
		return o.KeepFor, nil
	}
	return keepSetting()
}

// keepSetting is hosts.json's keep_for, or the default without one.
func keepSetting() (time.Duration, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return jobrun.KeepDefault, nil
	}
	p := filepath.Join(dir, "agent-box", "hosts.json")
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return jobrun.KeepDefault, nil
	}
	if err != nil {
		return 0, err
	}
	var f struct {
		KeepFor string `json:"keep_for"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return 0, fmt.Errorf("parse %s: %w", p, err)
	}
	if f.KeepFor == "" {
		return jobrun.KeepDefault, nil
	}
	d, err := parseKeepFor(f.KeepFor)
	if err != nil {
		return 0, fmt.Errorf("keep_for in %s: %w", p, err)
	}
	return d, nil
}
