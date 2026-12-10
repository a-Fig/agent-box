package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// exposeWait is how long box expose waits for boxd to open or close the
// port: boxd looks every few seconds.
const exposeWait = 30 * time.Second

// Expose publishes one port of a box to the tailnet, or stops with port 0
// (docs/ports.md). It only sets the box's key; boxd on the host does the
// rest, so it waits until boxd says the port answers, or is closed.
func (a *App) Expose(ctx context.Context, name string, port int) error {
	val := ""
	if port != 0 {
		val = strconv.Itoa(port)
	}
	if _, err := a.incusOK(ctx, "config", "set", a.target(name), jobrun.PortKey+"="+val); err != nil {
		return err
	}
	return a.waitForPublication(ctx, name, port)
}

func (a *App) waitForPublication(ctx context.Context, name string, port int) error {
	asked := fmt.Sprintf("port %d of %s is marked to publish", port, name)
	if port == 0 {
		asked = name + " asks for no port now"
	}
	state := a.boxdURL(ctx, "/api/state")
	if state == "" {
		return fmt.Errorf("%s, but the host's address isn't known here; box ui shows the box", asked)
	}
	ctx, cancel := context.WithTimeout(ctx, exposeWait)
	defer cancel()
	for {
		pub, ok := a.publicPort(ctx, state, name, port)
		if ok && port == 0 {
			fmt.Fprintf(a.Out, "%s publishes no port now\n", name)
			return nil
		}
		if ok && pub != 0 {
			u, _ := url.Parse(state)
			fmt.Fprintf(a.Out, "https://%s:%d/ -> port %d of %s (your tailnet login only; box expose %s off closes it)\n", u.Hostname(), pub, port, name, name)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s, but the host hasn't done it yet (a boxd older than this box, or out of reach); box ui shows the box", asked)
		case <-time.After(time.Second):
		}
	}
}

// publicPort is the tailnet port where boxd says the box's port answers now
// (0: not yet). ok is whether boxd's state agrees with what was asked: that
// port, or for 0 no port and nothing left open.
func (a *App) publicPort(ctx context.Context, state, name string, port int) (pub int, ok bool) {
	code, body, err := a.boxdRequest(ctx, http.MethodGet, state, "", nil)
	var s struct {
		Boxes []dash.Box `json:"boxes"`
	}
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &s) != nil {
		return 0, false
	}
	for _, b := range s.Boxes {
		if b.Name == name {
			return b.PublicPort, b.Port == port && (port != 0 || b.PublicPort == 0)
		}
	}
	return 0, false
}
