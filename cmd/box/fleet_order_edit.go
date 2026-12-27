package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
)

// Changing the fleet manager's tier list (#539), from the Connections page in box app and with
// box hosts set --priority. The manager takes it only with the host token: agents hold the
// client token, and the list decides where paid runs go. box setup keeps the host token on the
// laptop that set the manager up, so only there can the list be changed.

const hostTokenMissing = "this laptop has no host token (controller-host-token, which box setup writes where the fleet controller was set up)"

// hostTokenClient is the manager's client with the host token, or nil when this laptop has none.
func (a *App) hostTokenClient() (*controller.Client, error) {
	client, err := a.configuredControllerClient()
	if err != nil || client == nil {
		return nil, err
	}
	cfg, _, err := configuredController()
	if err != nil || cfg == nil {
		return nil, err
	}
	raw, err := os.ReadFile(hostTokenPath(cfg.TokenFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	client.Token = strings.TrimSpace(string(raw))
	return client, nil
}

// orderInfo is the tier list as the Connections page shows it. Why says what keeps it from
// being changed here; empty means it can be.
type orderInfo struct {
	Hosts map[string]int `json:"hosts"`
	By    string         `json:"by,omitempty"`
	At    *time.Time     `json:"at,omitempty"`
	Why   string         `json:"why,omitempty"`
	// Cached is that this is the copy box last read, not the manager's answer: it can be behind.
	Cached bool `json:"cached,omitempty"`
}

func orderOf(p controller.Priorities) *orderInfo {
	if p.Hosts == nil {
		p.Hosts = map[string]int{}
	}
	return &orderInfo{Hosts: p.Hosts, By: p.By, At: p.At}
}

// managerFleet reads the manager's list and which hosts are off. has is false with no manager, or one from before the list
// (#537).
func (a *App) managerFleet(ctx context.Context) (f controller.Fleet, has bool, err error) {
	client, err := a.configuredControllerClient()
	if err != nil || client == nil {
		return f, false, err
	}
	f, err = client.Fleet(ctx)
	var api *controller.APIError
	if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed) {
		return f, false, nil
	}
	return f, err == nil, err
}

// pageOrder is the list and the hosts off for the Connections page, nil when there is none to show. When the
// manager doesn't answer, its own row there says so.
func (a *App) pageOrder(ctx context.Context) (*orderInfo, map[string]controller.HostOff) {
	f, has, err := a.managerFleet(ctx)
	if err != nil || !has {
		return nil, nil
	}
	a.writeFleetOrderCache(fleetOrder{FetchedAt: a.clock().UTC(), Hosts: f.Priorities.Hosts, Off: f.Off, Limits: f.Limits, KeptFiles: f.KeptFiles})
	o := orderOf(f.Priorities)
	if c, err := a.hostTokenClient(); err != nil {
		o.Why = "The order and On/Off can't be changed here: " + firstLine(err.Error())
	} else if c == nil {
		o.Why = "The order and On/Off can't be changed here: " + hostTokenMissing + "."
	}
	return o, f.Off
}

// saveOrder replaces the manager's whole list.
func (a *App) saveOrder(ctx context.Context, hosts map[string]int) (*orderInfo, error) {
	client, err := a.hostTokenClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errors.New(hostTokenMissing)
	}
	p, err := client.PutPriorities(ctx, hosts, notesBy)
	if err != nil {
		return nil, err
	}
	c, _ := a.readFleetOrderCache() // which hosts are off and the limits stay as they were
	a.writeFleetOrderCache(fleetOrder{FetchedAt: a.clock().UTC(), Hosts: p.Hosts, Off: c.Off, Limits: c.Limits})
	return orderOf(p), nil
}

// planPriority is where box hosts set --priority goes: save writes the manager's list, or is nil
// when hosts.json is the place (no manager, one from before the list, or no host token here).
func (a *App) planPriority(ctx context.Context, host fleetHost, n int) (save func() error, err error) {
	f, has, err := a.managerFleet(ctx)
	if err != nil {
		return nil, fmt.Errorf("the fleet controller keeps the order and didn't answer, so nothing was changed: %w", err)
	}
	if !has {
		return nil, nil
	}
	p, id := f.Priorities, notesID(host.Name, host.ControllerID)
	client, err := a.hostTokenClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		if have, ok := p.Hosts[id]; ok {
			fmt.Fprintf(a.Out, "note: the fleet controller's tier list has %s at %d, which wins over hosts.json. It can't be changed from here: %s.\n", host.Name, have, hostTokenMissing)
		}
		return nil, nil
	}
	if n < -controller.MaxPriority || n > controller.MaxPriority {
		return nil, fmt.Errorf("--priority must be from %d to %d in the fleet controller's tier list", -controller.MaxPriority, controller.MaxPriority)
	}
	return func() error {
		hosts := map[string]int{id: n}
		for k, v := range p.Hosts {
			if k != id {
				hosts[k] = v
			}
		}
		if _, err := a.saveOrder(ctx, hosts); err != nil {
			return fmt.Errorf("the fleet controller didn't take %s's priority: %w", host.Name, err)
		}
		fmt.Fprintf(a.Out, "%s: priority %d in the fleet controller's tier list, for every laptop\n", host.Name, n)
		return nil
	}, nil
}
