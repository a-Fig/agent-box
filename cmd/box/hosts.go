package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a-Fig/agent-box/internal/controller"

	"github.com/a-Fig/agent-box/internal/mode"
)

const (
	hostKindModal     = "modal"
	cloudModeFunction = "function"
	cloudModeSandbox  = "sandbox"
)

type fleetHost struct {
	Name         string `json:"name"`
	Remote       string `json:"remote"`
	Project      string `json:"project"`
	DashboardURL string `json:"dashboard_url"`
	Priority     int    `json:"priority,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	TokenFile    string `json:"token_file,omitempty"`
	Mode         string `json:"mode,omitempty"`
	ControllerID string `json:"controller_id,omitempty"`
	// Role is "" (always-on, like the PC) or roleOverflow: a host its owner lent for
	// overflow, which never takes a queued run and, with no priority set, comes after
	// always-on hosts and before cloud ones (overflowPriority). Priority orders hosts (#439).
	Role string `json:"role,omitempty"`
	// Wake is the base URL of an overflow host's waker (internal/wake): the small daemon that
	// answers for the host while its runtime is off. Empty means the host has none.
	Wake string `json:"wake,omitempty"`
	// SSH is what ssh calls a host that is reached through it (ssh_host.go).
	SSH string `json:"ssh,omitempty"`
	// managerPriority says Priority came from the fleet manager's tier list (fleet_order.go),
	// so the host's boxd doesn't replace it and it is tiered by its number.
	managerPriority bool
	// off is why box starts nothing here, when the owner turned the host off on the fleet
	// manager (host_off.go).
	off string
}

// roleOverflow is the role of a host its owner set aside for overflow (#439).
const roleOverflow = "overflow"

// roleAlwaysOn is the default role spelled out, as --role and the page name it.
const roleAlwaysOn = "always-on"

// overflowPriority and cloudPriority are an overflow host's and a cloud host's priority when
// hosts.json sets none. The list is absolute (Tyler, 2026-12-10), and by default a free
// overflow host comes before metered cloud: always-on hosts (0), then overflow (-1), then cloud
// (-2). An explicit priority always wins. box setup modal wrote -1 before this, so an older
// Modal entry ties with an overflow host, and betterStart gives the tie to the overflow host.
const (
	overflowPriority = -1
	cloudPriority    = -2
)

// overflow says whether the host's owner lent it for overflow: it takes no queued runs.
func (h fleetHost) overflow() bool { return h.Role == roleOverflow }

type rawFleetHost struct {
	Name         string `json:"name"`
	Remote       string `json:"remote"`
	Project      string `json:"project"`
	DashboardURL string `json:"dashboard_url"`
	Priority     *int   `json:"priority,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	TokenFile    string `json:"token_file,omitempty"`
	Mode         string `json:"mode,omitempty"`
	ControllerID string `json:"controller_id,omitempty"`
	Role         string `json:"role,omitempty"`
	Wake         string `json:"wake,omitempty"`
	SSH          string `json:"ssh,omitempty"`
}

// configuredHosts reads agent-box/hosts.json in the user's config directory.
// An absent config directory, file, or host list leaves single-host defaults.
func (a *App) configuredHosts() ([]fleetHost, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, nil
	}
	configDir := filepath.Join(dir, "agent-box")
	return a.readHosts(filepath.Join(configDir, "hosts.json"), configDir)
}

// defaultHost takes the first Incus host in hosts.json as the default one when none there is the
// usual remote, pc: a host set up under its own name (#582). A hosts.json that can't be read
// is reported by the commands that need it.
func (a *App) defaultHost() {
	hosts, _ := a.configuredHosts()
	hosts = slices.DeleteFunc(hosts, func(h fleetHost) bool { return h.Kind != "" })
	if len(hosts) == 0 || slices.ContainsFunc(hosts, func(h fleetHost) bool { return h.Remote == a.Remote }) {
		return
	}
	a.Remote, a.Project = hosts[0].Remote, hosts[0].Project
}

// readHosts reads and checks the hosts.json at path; a relative token_file is in configDir.
func (a *App) readHosts(path, configDir string) ([]fleetHost, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var config struct {
		Hosts []rawFleetHost `json:"hosts"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	hosts := make([]fleetHost, len(config.Hosts))
	names := make(map[string]bool, len(config.Hosts))
	priorities := make(map[string]int, len(config.Hosts))
	for i, raw := range config.Hosts {
		host := fleetHost{
			Name:         strings.TrimSpace(raw.Name),
			Remote:       strings.TrimSpace(raw.Remote),
			Project:      strings.TrimSpace(raw.Project),
			DashboardURL: raw.DashboardURL,
			Kind:         strings.TrimSpace(raw.Kind),
			Endpoint:     strings.TrimSpace(raw.Endpoint),
			TokenFile:    strings.TrimSpace(raw.TokenFile),
			Mode:         strings.TrimSpace(raw.Mode),
			ControllerID: strings.TrimSpace(raw.ControllerID),
			Role:         strings.TrimSpace(raw.Role),
			Wake:         strings.TrimSpace(raw.Wake),
			SSH:          strings.TrimSpace(raw.SSH),
		}
		if host.Role == roleAlwaysOn {
			host.Role = "" // the default, as --role always-on writes it
		}
		if host.Role != "" && (host.Role != roleOverflow || host.Kind != "") {
			return nil, fmt.Errorf("%s: host %d role must be %q, on a PC, or left out (always-on)", path, i+1, roleOverflow)
		}
		if host.Wake != "" && (!host.overflow() || !validCloudEndpoint(host.Wake)) {
			return nil, fmt.Errorf("%s: host %d wake must be an absolute https:// URL (or http:// on loopback) without credentials, query, or fragment, on an overflow host", path, i+1)
		}
		if host.SSH != "" && (host.Kind != "" || !sshName.MatchString(host.SSH)) {
			return nil, fmt.Errorf("%s: host %d ssh must be what the ssh command calls it, on a host with an incus remote", path, i+1)
		}
		if host.Kind == "" {
			if host.Name == "" || host.Remote == "" {
				return nil, fmt.Errorf("%s: host %d requires a name and remote", path, i+1)
			}
			if host.Project == "" {
				host.Project = a.Project
			}
			// A waker shuts its runtime down when boxd says it holds nothing, and boxd
			// counts the boxes of its own project only (#439).
			if host.Wake != "" && host.Project != mode.Project {
				return nil, fmt.Errorf("%s: host %d has a waker, so its project must be %q, not %q: its idle shutdown counts only that project's boxes", path, i+1, mode.Project, host.Project)
			}
			if raw.Priority != nil {
				host.Priority = *raw.Priority
			} else if host.Role == roleOverflow {
				host.Priority = overflowPriority
			}
		} else {
			if host.Name == "" {
				return nil, fmt.Errorf("%s: host %d requires a name", path, i+1)
			}
			_, sandboxed := sandboxKindOf(host.Kind)
			if host.Kind != hostKindModal && !sandboxed {
				return nil, fmt.Errorf("%s: host %d unknown kind %q", path, i+1, host.Kind)
			}
			if host.Remote != "" || host.Project != "" {
				return nil, fmt.Errorf("%s: host %d cloud host cannot set remote or project", path, i+1)
			}
			if !validCloudEndpoint(host.Endpoint) {
				return nil, fmt.Errorf("%s: host %d endpoint must be an absolute https:// URL (or http:// on loopback) without credentials, query, or fragment", path, i+1)
			}
			if host.TokenFile == "" {
				return nil, fmt.Errorf("%s: host %d cloud host requires token_file", path, i+1)
			}
			if !filepath.IsAbs(host.TokenFile) {
				host.TokenFile = filepath.Join(configDir, host.TokenFile)
			}
			if sandboxed && host.Mode == "" {
				host.Mode = cloudModeSandbox
			} else if sandboxed && host.Mode != cloudModeSandbox {
				return nil, fmt.Errorf("%s: host %d mode must be %q on a %s host", path, i+1, cloudModeSandbox, host.Kind)
			} else if host.Mode == "" {
				host.Mode = cloudModeFunction
			} else if host.Mode != cloudModeFunction && host.Mode != cloudModeSandbox {
				return nil, fmt.Errorf("%s: host %d cloud mode must be %q or %q", path, i+1, cloudModeFunction, cloudModeSandbox)
			}
			if raw.Priority != nil {
				host.Priority = *raw.Priority
			} else {
				// Cost-safety default: metered cloud never beats owned hardware, an overflow host
				// included, unless configured.
				host.Priority = cloudPriority
			}
		}
		if host.ControllerID != "" && !controller.ValidHostID(host.ControllerID) {
			return nil, fmt.Errorf("%s: host %d controller_id %q must match ^[a-z0-9-]{1,40}$", path, i+1, host.ControllerID)
		}
		if names[host.Name] {
			return nil, fmt.Errorf("%s: duplicate host name %q", path, host.Name)
		}
		names[host.Name] = true
		if host.DashboardURL != "" && !validDashboardURL(host.DashboardURL) {
			return nil, fmt.Errorf("%s: host %d dashboard_url must be an absolute HTTP(S) URL without credentials, query, or fragment", path, i+1)
		}
		key := "incus:" + host.Remote + "\x00" + host.Project
		targetDesc := host.Remote + "/" + host.Project
		if host.Kind != "" {
			ep := strings.TrimRight(host.Endpoint, "/")
			key = "cloud:" + host.Kind + "\x00" + ep
			targetDesc = ep
			// Two Modal entries with one endpoint are one runner. A service has the same endpoint for
			// every account, and job IDs tell hosts apart by it.
			if _, ok := sandboxKindOf(host.Kind); ok {
				if _, dup := priorities[key]; dup {
					return nil, fmt.Errorf("%s: host %d is a second %s host at %s; box can use one", path, i+1, host.Kind, ep)
				}
			}
		}
		if prev, ok := priorities[key]; ok && prev != host.Priority {
			return nil, fmt.Errorf("%s: conflicting priorities for %s (%d and %d)", path, targetDesc, prev, host.Priority)
		}
		priorities[key] = host.Priority
		hosts[i] = host
	}
	return hosts, nil
}

func validDashboardURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(raw, "#")
}

func validCloudEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
	}
	return false
}
