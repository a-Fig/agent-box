package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
)

// The fleet manager's tier list (#537, #538) orders the fleet: for a host it
// names, its number replaces hosts.json's priority and the one the host's boxd
// reports. box reads it each time it routes a run and in box status, and keeps
// the last copy it read in its state directory for when the manager doesn't
// answer. Unlike the cloud pause, order never fails closed: with no list and no
// copy, box orders hosts as it did before there was a list.

const (
	fleetOrderFile    = "fleet-order.json"
	fleetOrderTimeout = 2 * time.Second // as cloudPauseTimeout: it is read before each routed run
)

// fleetOrder is the tier list box applies, and the file its last copy is kept in. FetchedAt is
// zero when the manager gave the list just now, else when the cached copy was fetched.
type fleetOrder struct {
	FetchedAt time.Time      `json:"fetchedAt"`
	Hosts     map[string]int `json:"hosts"`
	// Off is the hosts the owner turned off (#567), by ID (host_off.go).
	Off map[string]controller.HostOff `json:"off,omitempty"`
	// Limits is the limits set on cloud hosts' pages (#564), by ID (host_limits.go). The file
	// leaves them out: an old cap must not be used.
	Limits map[string]controller.HostLimits `json:"-"`
	// KeptFiles says the manager keeps cloud jobs' files (#855).
	KeptFiles bool `json:"keptFiles,omitempty"`
	// Waiting is how many runs wait in the fleet's queue.
	Waiting int `json:"-"`
	// unread says there is a manager and it didn't answer, so a cloud host's limits aren't known.
	unread bool
	// unreadWhy is the error that made it unread.
	unreadWhy error
}

// orderSource says where a fleet's order came from, when the manager's tier
// list set it (box status and box_status).
type orderSource struct {
	From string     `json:"from"`           // "manager", or "cache" when the manager didn't answer
	AsOf *time.Time `json:"asOf,omitempty"` // when the cached copy was fetched
}

func (a *App) fleetOrderPath() string {
	if a.StateDir == "" {
		return ""
	}
	return filepath.Join(a.StateDir, fleetOrderFile)
}

// managerFleetOrder reads the tier list from GET /v1/fleet. ok is false with
// no manager configured (no request is made) and with a manager from before
// #537 (404 or 405), whose missing list is no reason to use an old copy.
// Any other failure gives the cached copy, if there is one, marked unread either way.
func (a *App) managerFleetOrder(ctx context.Context) (fleetOrder, bool) {
	client, err := a.configuredControllerClient()
	if err == nil && client == nil {
		return fleetOrder{}, false
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, fleetOrderTimeout)
		defer cancel()
		var f controller.Fleet
		f, err = client.Fleet(ctx)
		if err == nil {
			a.writeFleetOrderCache(fleetOrder{FetchedAt: a.clock().UTC(), Hosts: f.Priorities.Hosts, Off: f.Off, Limits: f.Limits, KeptFiles: f.KeptFiles})
			return fleetOrder{Hosts: f.Priorities.Hosts, Off: f.Off, Limits: f.Limits, KeptFiles: f.KeptFiles, Waiting: len(f.Queue)}, true
		}
		var api *controller.APIError
		if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed) {
			return fleetOrder{}, false
		}
	}
	c, ok := a.readFleetOrderCache()
	c.unread, c.unreadWhy = true, err
	return c, ok
}

func (a *App) writeFleetOrderCache(c fleetOrder) {
	path := a.fleetOrderPath()
	if path == "" {
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		writeFile(path, b) // a cache: a failed write only means no copy next time
	}
}

func (a *App) readFleetOrderCache() (fleetOrder, bool) {
	path := a.fleetOrderPath()
	if path == "" {
		return fleetOrder{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fleetOrder{}, false
	}
	var c fleetOrder
	if json.Unmarshal(b, &c) != nil || c.FetchedAt.IsZero() {
		return fleetOrder{}, false
	}
	return c, true
}

// priority is the list's number for a host, keyed as host notes are.
func (o fleetOrder) priority(h fleetHost) (int, bool) {
	p, ok := o.Hosts[notesID(h.Name, h.ControllerID)]
	return p, ok
}

// source is how box status names where the order came from: nil when the
// list names none of hosts, so it changed nothing.
func (o fleetOrder) source(hosts []fleetHost) *orderSource {
	for _, h := range hosts {
		if _, ok := o.priority(h); ok {
			if o.FetchedAt.IsZero() {
				return &orderSource{From: "manager"}
			}
			at := o.FetchedAt.UTC()
			return &orderSource{From: "cache", AsOf: &at}
		}
	}
	return nil
}

// startFleetOrder reads the list in the background; the function it returns
// waits for it.
func (a *App) startFleetOrder(ctx context.Context) func() (fleetOrder, bool) {
	var order fleetOrder
	var ok bool
	done := make(chan struct{})
	go func() { order, ok = a.managerFleetOrder(ctx); close(done) }()
	return func() (fleetOrder, bool) { <-done; return order, ok }
}

// apply gives each target the list's number, when the list names it, and
// marks it so that its boxd's own priority doesn't replace it. A host the
// owner turned off is marked too: it isn't probed, and takes no run. A cloud host gets its limits, or
// takes no run when they couldn't be read.
func (o fleetOrder) apply(targets []fleetHost) []fleetHost {
	for i := range targets {
		targets[i].off = o.hostOff(targets[i])
		if targets[i].limitsUnread = o.unread && targets[i].Kind != ""; !o.unread {
			targets[i].limits = o.hostLimits(targets[i])
		}
		if p, ok := o.priority(targets[i]); ok {
			targets[i].Priority, targets[i].managerPriority = p, true
		}
	}
	return targets
}

// writeOrder is box status's line on where the fleet's order came from.
func writeOrder(w io.Writer, o *orderSource) {
	switch {
	case o == nil:
	case o.From == "cache" && o.AsOf != nil:
		fmt.Fprintf(w, "order: the fleet manager's tier list as of %s UTC; the manager didn't answer\n", noteDate(*o.AsOf))
	default:
		fmt.Fprintln(w, "order: the fleet manager's tier list")
	}
}
