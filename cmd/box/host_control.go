package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// hostControl posts one of a host's page controls to its boxd (internal/boxd/controls.go), so
// boxd applies and records it as it does for the page, and returns boxd's reply. name is a host
// in hosts.json, or the default host when there is none.
func (a *App) hostControl(ctx context.Context, name, path string, body any) ([]byte, error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		hosts = []fleetHost{{Name: a.Remote, Remote: a.Remote, Project: a.Project}}
	}
	i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name })
	if i < 0 {
		return nil, unknownHost(name, hosts)
	}
	host := a.jobHostApp(hosts[i])
	if host.boxdDisabled {
		return nil, fmt.Errorf("%s has no boxd: this applies to a PC or server host", name)
	}
	req, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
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
