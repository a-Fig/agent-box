package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

const controllerTimeout = 3 * time.Second

type controllerConfig struct {
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
	// PreviousURL is the manager this one replaced, until box setup carry has copied the
	// cloud pause, tier list, hosts turned off and host notes from it (setup_carry.go).
	PreviousURL string `json:"previous_url,omitempty"`
}

// configuredController reads agent-box/controller.json in the user's config
// directory. Missing config or an empty URL returns nil, "", nil so controller
// integration remains strictly opt-in.
func configuredController() (*controllerConfig, string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, "", nil
	}
	path := filepath.Join(dir, "agent-box", "controller.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}

	var cfg controllerConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, "", fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.TokenFile = strings.TrimSpace(cfg.TokenFile)
	if cfg.URL == "" {
		return nil, "", nil
	}
	if !controller.ValidControllerURL(cfg.URL) {
		return nil, "", fmt.Errorf("%s: url must be https:// or loopback http://", path)
	}
	if cfg.TokenFile == "" {
		return nil, "", fmt.Errorf("%s: token_file is required", path)
	}
	rawTok, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return nil, "", fmt.Errorf("%s: read token_file %s: %w", path, cfg.TokenFile, err)
	}
	token := strings.TrimSpace(string(rawTok))
	if token == "" {
		return nil, "", fmt.Errorf("%s: token_file %s is empty", path, cfg.TokenFile)
	}
	return &cfg, token, nil
}

// hostTokenPath is the controller's host token on this laptop: setup keeps it beside the client
// token, which controller.json's token_file names and which needn't be beside controller.json.
func hostTokenPath(clientTokenFile string) string {
	return filepath.Join(filepath.Dir(clientTokenFile), "controller-host-token")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func (a *App) controllerClient() *controller.Client {
	c, err := a.configuredControllerClient()
	if err != nil {
		if a.Warn != nil || a.Err != nil {
			a.warn(fmt.Sprintf("box: controller config: %v", err))
		}
		return nil
	}
	return c
}

// configuredControllerClient is the controller's client, nil without one, or
// the error that makes controller.json unusable.
func (a *App) configuredControllerClient() (*controller.Client, error) {
	cfg, token, err := configuredController()
	if err != nil || cfg == nil {
		return nil, err
	}
	hc := &http.Client{Timeout: controllerTimeout}
	if a.HTTP != nil {
		hc.Transport = roundTripFunc(a.HTTP)
	}
	return &controller.Client{
		URL:   cfg.URL,
		Token: token,
		HTTP:  hc,
	}, nil
}

const (
	cloudPauseTimeout = 2 * time.Second
	cloudPausedWhy    = "cloud paused from the dashboard"
	cloudPauseUnknown = "can't confirm cloud launches aren't paused"
	cloudPauseMoved   = "the fleet manager moved and its cloud pause wasn't carried over: run box setup carry"
)

// cloudPauseReason reads the pause on cloud launches (docs/dashboard-cloud.md):
// why cloud hosts can't start, or "" when they may. The controller keeps it.
// A pause that can't be read within 2 s counts as set, since the pause is about
// money. So does a manager that replaced another whose pause hasn't been
// carried over: it can't say whether one was set. Without a controller each
// boxd keeps its own (boxdCloudPause), and the hosts named in silent aren't asked.
func (a *App) cloudPauseReason(ctx context.Context, silent ...string) string {
	if cfg, _, err := configuredController(); err == nil && cfg != nil && strings.TrimSpace(cfg.PreviousURL) != "" {
		return cloudPauseMoved
	}
	client, err := a.configuredControllerClient()
	if err != nil {
		return cloudPauseUnknown
	}
	if client == nil {
		return a.boxdCloudPause(ctx, silent)
	}
	ctx, cancel := context.WithTimeout(ctx, cloudPauseTimeout)
	defer cancel()
	p, err := client.CloudPause(ctx)
	switch {
	case err != nil:
		return cloudPauseUnknown
	case p.Paused:
		return cloudPausedWhy
	}
	return ""
}

// boxdCloudPause asks every configured boxd host at once whether its page has cloud launches
// paused, whichever hosts the run may use, except those named in silent. One that can't be reached
// says nothing: the PC is often off, and cloud runs are for then. A slow one gets as long as its
// probe does (#535).
func (a *App) boxdCloudPause(ctx context.Context, silent []string) string {
	hosts, err := a.configuredHosts()
	if err != nil {
		return cloudPauseUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
	defer cancel()
	var paused atomic.Bool
	var wg sync.WaitGroup
	for _, h := range hosts {
		if !isBoxdHost(h) || slices.Contains(silent, h.Name) {
			continue
		}
		wg.Go(func() {
			if st, ok := a.wakeState(ctx, h); ok && st.Asleep() {
				return
			}
			if state, ok := a.jobHostApp(h).readFleetBoxdState(ctx, h.DashboardURL); ok && state.CloudPaused {
				paused.Store(true)
			}
		})
	}
	wg.Wait()
	if paused.Load() {
		return cloudPausedWhy
	}
	return ""
}

func (a *App) enrichControllerStatus(ctx context.Context, hosts []fleetHost, rows []fleetHostStatus, current *StatusReport, selected int, listOnly bool) {
	client := a.controllerClient()
	if client == nil {
		return
	}

	anyUnreachable := !listOnly && current != nil && !current.Reachable
	// The controller caches Incus hosts' states only, so a cloud host that doesn't answer is no
	// reason to ask it.
	for _, row := range rows {
		if !row.Reachable && row.Kind == "" {
			anyUnreachable = true
			break
		}
	}
	if !anyUnreachable {
		return
	}

	cctx, cancel := context.WithTimeout(ctx, controllerTimeout)
	defer cancel()

	hostsResp, err := client.Hosts(cctx)
	if err != nil {
		return
	}

	now := time.Now().UTC()
	if a.Now != nil {
		now = a.Now().UTC()
	}
	if !hostsResp.Now.IsZero() {
		now = hostsResp.Now.UTC()
	}
	for i := range rows {
		if rows[i].Reachable || rows[i].Kind != "" || i >= len(hosts) {
			continue
		}
		if rec, ok := matchControllerHost(hostsResp.Hosts, hosts[i].Name, hosts[i].ControllerID); ok {
			seen := rec.SeenAt.UTC()
			st := rec.State
			rows[i].LastSeen = &seen
			rows[i].LastState = &st
			rows[i].LastStateStale = rec.Stale
			rows[i].now = now
		}
	}
	if !listOnly && current != nil && !current.Reachable {
		hostName, controllerID := a.Remote, ""
		if selected >= 0 && selected < len(hosts) {
			hostName = hosts[selected].Name
			controllerID = hosts[selected].ControllerID
		}
		if rec, ok := matchControllerHost(hostsResp.Hosts, hostName, controllerID); ok {
			seen := rec.SeenAt.UTC()
			st := rec.State
			current.LastSeen = &seen
			current.LastState = &st
			current.LastStateStale = rec.Stale
			current.now = now
		}
	}
}

func matchControllerHost(records []controller.HostRecord, hostName, controllerID string) (controller.HostRecord, bool) {
	if controllerID != "" {
		for _, rec := range records {
			if rec.ID == controllerID {
				return rec, true
			}
		}
		return controller.HostRecord{}, false
	}
	for _, rec := range records {
		if rec.ID == hostName {
			return rec, true
		}
	}
	sanitized := controller.SanitizeHostID(hostName)
	for _, rec := range records {
		if rec.ID == sanitized || rec.Name == hostName {
			return rec, true
		}
	}
	return controller.HostRecord{}, false
}

func formatControllerCachedSummary(seen time.Time, stale bool, st dash.State, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ago := formatControllerAgo(seen, now)
	staleTag := ""
	if stale {
		staleTag = " (stale)"
	}

	modeLabel := "unknown mode"
	if len(st.Machines) > 0 {
		switch st.Machines[0].Mode {
		case dash.ModeShared:
			modeLabel = "Shared"
		case dash.ModeFull:
			modeLabel = "Full"
		case dash.ModeMyPC:
			modeLabel = "My PC"
		}
	}

	boxWord := "boxes"
	if len(st.Boxes) == 1 {
		boxWord = "box"
	}

	running := 0
	queued := 0
	for _, j := range st.Jobs {
		if strings.HasPrefix(j.Machine, dash.CloudMachine) {
			continue // a cloud host's, which this host only lists
		}
		switch j.State {
		case dash.JobRunning:
			running++
		case dash.JobQueued:
			queued++
		}
	}

	summary := fmt.Sprintf("%s · %d %s · %d running", modeLabel, len(st.Boxes), boxWord, running)
	if queued > 0 {
		summary += fmt.Sprintf(" · %d queued", queued)
	}
	return fmt.Sprintf("unreachable, last seen %s%s: %s", ago, staleTag, summary)
}

func formatControllerAgo(seen, now time.Time) string {
	d := now.Sub(seen)
	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func formatControllerUsage(u controller.UsageResponse) string {
	if u.Limit > 0 {
		return fmt.Sprintf("controller: %d of %d requests today", u.Requests, u.Limit)
	}
	return fmt.Sprintf("controller: %d requests today", u.Requests)
}
