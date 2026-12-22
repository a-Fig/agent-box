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
	"strings"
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

type fleetOrderCache struct {
	FetchedAt time.Time      `json:"fetchedAt"`
	Hosts     map[string]int `json:"hosts"`
	// Off is the hosts the owner turned off (#567), by ID (host_off.go).
	Off map[string]controller.HostOff `json:"off,omitempty"`
}

// fleetOrder is the tier list box applies. Cached is zero when the manager
// gave it just now, else when the cached copy was fetched.
type fleetOrder struct {
	Hosts            map[string]int
	Off              map[string]controller.HostOff
	Cached           time.Time
	hasCloudPause    bool   // true only from a live GET /v1/fleet response, never from cache
	cloudPauseReason string // precomputed cloudPauseReason from the live response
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
// Any other failure gives the cached copy, if there is one.
func (a *App) managerFleetOrder(ctx context.Context) (fleetOrder, bool) {
	cfg, token, err := configuredController()
	if err == nil && cfg == nil {
		return fleetOrder{}, false
	}
	if err == nil {
		hc := &http.Client{Timeout: controllerTimeout}
		if a.HTTP != nil {
			hc.Transport = roundTripFunc(a.HTTP)
		}
		client := &controller.Client{URL: cfg.URL, Token: token, HTTP: hc}
		ctx, cancel := context.WithTimeout(ctx, fleetOrderTimeout)
		defer cancel()
		var f controller.Fleet
		f, err = client.Fleet(ctx)
		if err == nil {
			a.writeFleetOrderCache(fleetOrderCache{FetchedAt: a.clock().UTC(), Hosts: f.Priorities.Hosts, Off: f.Off})
			pauseWhy := ""
			if strings.TrimSpace(cfg.PreviousURL) != "" {
				pauseWhy = cloudPauseMoved
			} else if f.CloudPause.Paused {
				pauseWhy = cloudPausedWhy
			}
			return fleetOrder{
				Hosts:            f.Priorities.Hosts,
				Off:              f.Off,
				hasCloudPause:    true,
				cloudPauseReason: pauseWhy,
			}, true
		}
		var api *controller.APIError
		if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed) {
			return fleetOrder{}, false
		}
	}
	c, ok := a.readFleetOrderCache()
	if !ok {
		return fleetOrder{}, false
	}
	return fleetOrder{Hosts: c.Hosts, Off: c.Off, Cached: c.FetchedAt}, true
}

func (a *App) writeFleetOrderCache(c fleetOrderCache) {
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

func (a *App) readFleetOrderCache() (fleetOrderCache, bool) {
	path := a.fleetOrderPath()
	if path == "" {
		return fleetOrderCache{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fleetOrderCache{}, false
	}
	var c fleetOrderCache
	if json.Unmarshal(b, &c) != nil || c.FetchedAt.IsZero() {
		return fleetOrderCache{}, false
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
			if o.Cached.IsZero() {
				return &orderSource{From: "manager"}
			}
			at := o.Cached.UTC()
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
// owner turned off is marked too: it isn't probed, and takes no run.
func (o fleetOrder) apply(targets []fleetHost) []fleetHost {
	for i := range targets {
		targets[i].off = o.hostOff(targets[i])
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
