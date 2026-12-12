package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// hostControlTimeout bounds one page control: boxd gives itself 20 seconds (controlTimeout in
// internal/boxd), so box waits a little longer than that.
const hostControlTimeout = 25 * time.Second

// findHost is the host of that name in hosts.json, or the default host when there is none.
func (a *App) findHost(name string) (fleetHost, error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return fleetHost{}, err
	}
	if len(hosts) == 0 {
		hosts = []fleetHost{{Name: a.Remote, Remote: a.Remote, Project: a.Project, DashboardURL: a.dashboardURL}}
	}
	i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name })
	if i < 0 {
		return fleetHost{}, unknownHost(name, hosts)
	}
	return hosts[i], nil
}

// hostControl posts one of a host's page controls to its boxd (internal/boxd/controls.go), so
// boxd applies and records it as it does for the page, and returns boxd's reply.
func (a *App) hostControl(ctx context.Context, name, path string, body any) ([]byte, error) {
	h, err := a.findHost(name)
	if err != nil {
		return nil, err
	}
	host := a.jobHostApp(h)
	if host.boxdDisabled {
		return nil, fmt.Errorf("%s has no boxd to ask", name)
	}
	req, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, hostControlTimeout)
	defer cancel()
	code, b, err := host.boxdDo(ctx, http.MethodPost, path, "application/json", bytes.NewReader(req))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if code < 200 || code > 299 {
		return nil, errors.New(name + ": " + boxdError(code, b))
	}
	return b, nil
}
