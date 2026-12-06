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

// exposeWait is how long box expose waits for boxd to give the box its public
// port: boxd looks every few seconds.
const exposeWait = 30 * time.Second

// Expose publishes one port of a box to the tailnet, or stops with port 0
// (docs/ports.md). It only sets the box's key; boxd on the host does the
// rest, so it prints the address once boxd reports it.
func (a *App) Expose(ctx context.Context, name string, port int) error {
	val := ""
	if port != 0 {
		val = strconv.Itoa(port)
	}
	if _, err := a.incusOK(ctx, "config", "set", a.target(name), jobrun.PortKey+"="+val); err != nil {
		return err
	}
	if port == 0 {
		fmt.Fprintf(a.Out, "%s publishes no port now\n", name)
		return nil
	}
	state := a.boxdURL(ctx, "/api/state")
	if state == "" {
		return fmt.Errorf("port %d of %s is marked to publish, but the host's address isn't known here; box ui shows the box", port, name)
	}
	ctx, cancel := context.WithTimeout(ctx, exposeWait)
	defer cancel()
	for {
		if pub := a.publicPort(ctx, state, name, port); pub != 0 {
			u, _ := url.Parse(state)
			fmt.Fprintf(a.Out, "https://%s:%d/ -> port %d of %s (your tailnet login only; box expose %s off closes it)\n", u.Hostname(), pub, port, name, name)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("port %d of %s is marked to publish, but the host hasn't opened it yet (a boxd older than this box, or out of reach); box ui shows the box", port, name)
		case <-time.After(time.Second):
		}
	}
}

// publicPort is the tailnet port boxd reports for the box's published port, or 0.
func (a *App) publicPort(ctx context.Context, state, name string, port int) int {
	code, body, err := a.boxdRequest(ctx, http.MethodGet, state, "", nil)
	var s struct {
		Boxes []dash.Box `json:"boxes"`
	}
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &s) != nil {
		return 0
	}
	for _, b := range s.Boxes {
		if b.Name == name && b.Port == port {
			return b.PublicPort
		}
	}
	return 0
}
