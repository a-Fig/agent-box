package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/a-Fig/agent-box/internal/controller"
)

// Which hosts the owner turned off (#567). The fleet manager keeps it beside the tier list, so
// it holds for every laptop, and box reads both with one request before a run (fleet_order.go).
// box starts and queues no new run on a host that is off; jobs already there go on. As with the
// order, the last copy counts when the manager doesn't answer, and with no copy every host is on:
// the cloud pause, which fails closed, is what stops spending.

// hostOff is why box starts nothing on a host the owner turned off, or "" for one that is on.
func (o fleetOrder) hostOff(h fleetHost) string {
	off, ok := o.Off[notesID(h.Name, h.ControllerID)]
	if !ok {
		return ""
	}
	why := "turned off"
	if off.By != "" {
		why += " by " + off.By
	}
	if off.At != nil {
		why += " on " + noteDate(*off.At) + " UTC"
	}
	return why
}

// defaultHostOff is hostOff for a run that goes straight to the default host, without routing.
func (a *App) defaultHostOff(ctx context.Context, configured []fleetHost) string {
	order, ok := a.managerFleetOrder(ctx)
	if !ok {
		return ""
	}
	return order.hostOff(a.defaultFleetHost(configured))
}

// defaultFleetHost is the default host as hosts.json has it, or by its remote's name.
func (a *App) defaultFleetHost(configured []fleetHost) fleetHost {
	for _, h := range configured {
		if h.Kind == "" && h.Remote == a.Remote && h.Project == a.Project {
			return h
		}
	}
	return fleetHost{Name: a.Remote, Remote: a.Remote, Project: a.Project}
}

const (
	noManagerOff  = "--off needs a fleet controller, which keeps it for every laptop (box setup cloudflare or box setup manager)"
	oldManagerOff = "the fleet controller is from before --off: update it (box setup cloudflare --redeploy, or the managing host's boxd)"
)

// planHostOff is box hosts set --off: save tells the manager. It refuses here, before anything is
// changed, when this laptop can't.
func (a *App) planHostOff(host fleetHost, off bool) (save func(context.Context) error, err error) {
	configured, err := a.configuredControllerClient()
	if err != nil {
		return nil, err
	}
	if configured == nil {
		return nil, errors.New(noManagerOff)
	}
	client, err := a.hostTokenClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("%s can't be turned on or off from here: %s", host.Name, hostTokenMissing)
	}
	return func(ctx context.Context) error {
		id := notesID(host.Name, host.ControllerID)
		got, err := client.SetHostOff(ctx, id, off, notesBy)
		var api *controller.APIError
		if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed) {
			return errors.New(oldManagerOff)
		}
		if err != nil {
			return fmt.Errorf("the fleet controller didn't take the change to %s: %w", host.Name, err)
		}
		a.cacheHostOff(id, off, controller.HostOff{By: got.By, At: got.At})
		if off {
			fmt.Fprintf(a.Out, "%s is off: no laptop's box starts or queues a run there. Jobs already there go on. box hosts set %s --off=false turns it on\n", host.Name, quoteArgs([]string{host.Name}))
		} else {
			fmt.Fprintf(a.Out, "%s is on\n", host.Name)
		}
		return nil
	}, nil
}

// cacheHostOff keeps the cached copy in step with a change made here, so a manager that then
// stops answering doesn't bring the old state back.
func (a *App) cacheHostOff(id string, off bool, entry controller.HostOff) {
	c, ok := a.readFleetOrderCache()
	if !ok {
		return
	}
	if c.Off == nil {
		c.Off = map[string]controller.HostOff{}
	}
	if off {
		c.Off[id] = entry
	} else {
		delete(c.Off, id)
	}
	a.writeFleetOrderCache(c)
}
