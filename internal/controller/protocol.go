// Package controller implements the controller-v1 HTTP+JSON protocol
// (docs/controller-protocol.md) for publishing and reading cached host state.
package controller

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

const (
	// ProtocolVersion is the controller-v1 protocol version reported by GET /v1/health.
	ProtocolVersion = 1

	// MaxBodyBytes is the maximum PUT /v1/hosts/{id}/state request body size (256 KiB).
	MaxBodyBytes = 256 * 1024

	// StaleAfter is how old a host's seenAt may be before it counts as stale.
	StaleAfter = 180 * time.Second

	// MaxFinishedJobs is the maximum number of finished jobs kept by TrimState.
	MaxFinishedJobs = 20

	// MaxHostIDLength is the maximum length of a controller host ID.
	MaxHostIDLength = 40

	// MaxResultBodyBytes caps a command result's encoded body (docs/dashboard-cloud.md).
	MaxResultBodyBytes = 16 << 10
)

// HealthResponse is returned by GET /v1/health.
type HealthResponse struct {
	OK       bool `json:"ok"`
	Protocol int  `json:"protocol"`
}

// PutStateRequest is the body for PUT /v1/hosts/{id}/state.
type PutStateRequest struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Seq    int64      `json:"seq"`
	SentAt time.Time  `json:"sentAt"`
	State  dash.State `json:"state"`
}

// HostRecord is one host entry in GET /v1/hosts.
type HostRecord struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	SeenAt time.Time  `json:"seenAt"`
	Stale  bool       `json:"stale"`
	State  dash.State `json:"state"`
}

// HostsResponse is returned by GET /v1/hosts.
type HostsResponse struct {
	Now   time.Time    `json:"now"`
	Hosts []HostRecord `json:"hosts"`
}

// UsageResponse is returned by GET /v1/usage.
type UsageResponse struct {
	Day      string `json:"day"`
	Requests int    `json:"requests"`
	Limit    int    `json:"limit"`
}

// Command is one dashboard control queued for a host
// (GET /v1/hosts/{id}/commands, docs/dashboard-cloud.md). Path is the boxd API
// path as the page sent it, escaped; By is the owner's Access email.
type Command struct {
	ID        string          `json:"id"`
	Method    string          `json:"method"`
	Path      string          `json:"path"`
	Body      json.RawMessage `json:"body,omitempty"`
	By        string          `json:"by"`
	CreatedAt time.Time       `json:"createdAt"`
}

// CommandsResponse is returned by GET /v1/hosts/{id}/commands. PollSec is when
// the host should ask next.
type CommandsResponse struct {
	PollSec  int       `json:"pollSec"`
	Commands []Command `json:"commands"`
}

// CommandResult is the body for POST /v1/hosts/{id}/commands/{cid}/result:
// boxd's status and JSON reply, which the page handles as boxd's own.
type CommandResult struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// CloudPause is the controller's pause on cloud launches (GET and PUT /v1/cloud/pause).
// A PUT sends Paused and By; the controller sets At.
type CloudPause struct {
	Paused bool       `json:"paused"`
	By     string     `json:"by,omitempty"`
	At     *time.Time `json:"at,omitempty"`
}

// Priorities is the fleet's tier list (#537): host ID to priority, higher
// first. A PUT /v1/fleet/priorities sends Hosts and By and replaces the whole
// list; the manager sets At. Never set, it is {"hosts": {}}.
type Priorities struct {
	Hosts map[string]int `json:"hosts"`
	By    string         `json:"by,omitempty"`
	At    *time.Time     `json:"at,omitempty"`
}

// Fleet is returned by GET /v1/fleet: what the manager holds for the whole fleet.
type Fleet struct {
	CloudPause CloudPause `json:"cloudPause"`
	Priorities Priorities `json:"priorities"`
	// Off is the hosts the owner turned off (#567), by ID, left out when there
	// are none. A manager from before #567 never sends it.
	Off map[string]HostOff `json:"off,omitempty"`
	// Limits is what the owner set on cloud hosts' pages (#564), by ID, left out
	// when nothing is. A manager from before limits never sends it.
	Limits map[string]HostLimits `json:"limits,omitempty"`
	// Queue is the runs waiting for a host (#844), in the order they get their turns, left out
	// when none is. A manager from before the queue never sends it.
	Queue []dash.Ticket `json:"queue,omitempty"`
	// Spend is what each cloud host has spent this month and has running (#874), by ID, left out
	// when no box has reported any. A manager from before it never sends it.
	Spend map[string]dash.CloudSpend `json:"spend,omitempty"`
	// KeptFiles says the manager keeps cloud jobs' files (#855). Only the Cloudflare one with an R2
	// bucket does: boxd's never sends it, nor one from before it.
	KeptFiles bool `json:"keptFiles,omitempty"`
}

// KeptRequest is POST /v1/kept/{job}: a cloud job will keep files for this long. KeptUpload answers
// with the address its machine sends the archive to, which needs no token and takes one upload.
type KeptRequest struct {
	KeepSec int64 `json:"keepSec"`
}

type KeptUpload struct {
	// Path is what follows the controller's URL, its signature included.
	Path string `json:"path"`
}

// HostLimits is one cloud host's limits: a PUT /v1/hosts/{id}/limits sends the
// ones to set and By, and the manager answers with all it now holds.
type HostLimits = dash.HostLimits

// HostOff is who turned a host off, and when. box starts no new run on one.
type HostOff struct {
	By string     `json:"by,omitempty"`
	At *time.Time `json:"at,omitempty"`
}

// HostOffChange turns a host off or on: a PUT /v1/hosts/{id}/off sends Off and
// By, and the manager answers with the time it took it.
type HostOffChange struct {
	Off *bool      `json:"off"`
	By  string     `json:"by,omitempty"`
	At  *time.Time `json:"at,omitempty"`
}

// ErrorResponse is the JSON error envelope returned by non-2xx controller responses.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// APIError is returned by Client when the controller responds with a non-2xx status.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("controller HTTP %d (%s): %s", e.Status, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("controller HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("controller HTTP %d", e.Status)
}

// ValidHostID reports whether id matches ^[a-z0-9-]{1,40}$.
func ValidHostID(id string) bool {
	if len(id) < 1 || len(id) > MaxHostIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// SanitizeHostID converts an arbitrary machine ID into a valid ^[a-z0-9-]{1,40}$ ID.
// If no ASCII alphanumeric characters remain, it falls back to "pc".
func SanitizeHostID(raw string) string {
	var b strings.Builder
	prevDash := true // trim leading dashes
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) > MaxHostIDLength {
		out = strings.TrimRight(out[:MaxHostIDLength], "-")
	}
	if out == "" {
		return "pc"
	}
	return out
}

// ValidControllerURL reports whether raw is an https:// URL or a loopback
// http:// URL (for local tests), with a hostname and no credentials, query, or fragment.
func ValidControllerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	default:
		return false
	}
}

// TrimState returns a copy of st with Jobs trimmed to all active jobs
// (running, paused, queued) plus at most the last 20 finished jobs.
func TrimState(st dash.State) dash.State {
	out := st
	out.Machines = slices.Clone(st.Machines)
	out.Boxes = slices.Clone(st.Boxes)
	out.Priorities, out.HostsOff, out.HostLimits, out.FleetQueue = nil, nil, nil, nil // a copy of the controller's own
	out.CloudSpend = nil
	out.Asks = nil // answered on the host's own page only
	if st.Jobs == nil {
		return out
	}

	var active []dash.Job
	var finished []dash.Job
	for _, j := range st.Jobs {
		if j.State == dash.JobDone || j.State == dash.JobLost {
			finished = append(finished, j)
		} else {
			active = append(active, j)
		}
	}

	if len(finished) > MaxFinishedJobs {
		slices.SortStableFunc(finished, func(a, b dash.Job) int {
			ta := jobFinishedTime(a)
			tb := jobFinishedTime(b)
			if !ta.Equal(tb) {
				return tb.Compare(ta)
			}
			return b.StartedAt.Compare(a.StartedAt)
		})
		finished = finished[:MaxFinishedJobs]
	}

	jobs := make([]dash.Job, 0, len(active)+len(finished))
	jobs = append(jobs, active...)
	jobs = append(jobs, finished...)
	out.Jobs = jobs
	return out
}

func jobFinishedTime(j dash.Job) time.Time {
	if j.EndedAt != nil {
		return *j.EndedAt
	}
	return j.StartedAt
}
