package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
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

// exposeTarget is the box box_expose may publish for the worktree at dir: the
// repo's box, or one of its throwaways (<repo box>-<4 hex>, marked throwaway),
// by what the box records (#190):
//   - a box that records an origin (user.box.origin, a repo box's) must record
//     this worktree's, as box run's own reuse check requires;
//   - a pooled throwaway records its repo (user.box.repo-key), which must be this one.
//
// A throwaway launched without a repo key records nothing to check but its name.
// This guards an agent's mistake, not a hostile agent: its cert can set
// user.box.port itself, and whatever is published still answers only to the
// owner (docs/ports.md).
func (a *App) exposeTarget(ctx context.Context, dir, box string) (string, error) {
	if dir == "" {
		return "", errors.New("dir is required: box_expose publishes this worktree's box")
	}
	rp, err := openRepo(ctx, a.R, dir)
	if err != nil {
		return "", err
	}
	if box == "" {
		box = rp.Name
	}
	suffix, prefixed := strings.CutPrefix(box, rp.Name+"-")
	throwaway := prefixed && throwawaySuffix.MatchString(suffix)
	if box != rp.Name && !throwaway {
		return "", fmt.Errorf("%s isn't this repo's box: box_expose publishes %s or one of its throwaways (%s-xxxx)", box, rp.Name, rp.Name)
	}
	get := func(key string) (string, error) {
		v, err := a.incusOK(ctx, "config", "get", a.target(box), key)
		if err != nil {
			return "", fmt.Errorf("%s: %w", box, err)
		}
		return strings.TrimSpace(v), nil
	}
	origin, err := get(jobrun.RepoOriginKey)
	if err != nil {
		return "", err
	}
	if origin != "" && origin != rp.OriginKey {
		return "", fmt.Errorf("%s belongs to another repo with the same name", box)
	}
	if box != rp.Name {
		mark, err := get(throwawayKey)
		if err != nil {
			return "", err
		}
		if mark != "true" {
			return "", fmt.Errorf("%s isn't a throwaway of %s: box_expose publishes this repo's box or its throwaways", box, rp.Name)
		}
		key, err := get(jobrun.ThrowawayRepoKey)
		if err != nil {
			return "", err
		}
		if key != "" && key != throwawayRepoKey(rp.Origin, mode.Sizes[0]) {
			return "", fmt.Errorf("%s is another repo's throwaway", box)
		}
	}
	return box, nil
}

// throwawaySuffix is what box adds to a repo box's name for a throwaway.
var throwawaySuffix = regexp.MustCompile(`^[0-9a-f]{4}$`)
