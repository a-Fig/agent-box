package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// Connecting without a line from the host (#757): the guide finds the hosts on the owner's tailnet
// and asks one, the owner approves on its dashboard, and the host answers with the line it would
// have printed. internal/boxd/connect.go is the other side.

// askable is a host that takes requests.
type askable struct {
	id   string // what box calls it, as in its connect line
	name string // its tailnet name, where its dashboard is too
	show string // what to call it here: its id, or its tailnet name when another has the same id
}

const askTries = 10 // looks in a row that may fail, as when the network drops

// findHosts asks every Linux device of the owner's on the tailnet that is up whether it is a host
// that can be asked. A boxd from before #757, and one that doesn't know this login, say no.
func (g *guide) findHosts(ctx context.Context) []askable {
	type node struct {
		DNSName, OS string
		UserID      json.Number
		Online      bool
		Tags        []string
	}
	var st struct {
		BackendState string
		Self         node
		Peer         map[string]node
	}
	// A tagged device has no login, which is what a host goes by.
	if !g.readJSON(ctx, &st, "status", "--json") || st.BackendState != "Running" || len(st.Self.Tags) > 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var got []askable
	for _, p := range st.Peer {
		if !p.Online || p.OS != "linux" || p.UserID != st.Self.UserID && len(p.Tags) == 0 {
			continue
		}
		wg.Go(func() {
			name := strings.TrimSuffix(p.DNSName, ".")
			var h dash.AskHost
			if g.askBoxd(ctx, http.MethodGet, "https://"+name+"/api/connect", nil, &h) == nil && remoteNameRe.MatchString(h.ID) {
				mu.Lock()
				got = append(got, askable{id: h.ID, name: name})
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.SortFunc(got, func(a, b askable) int { return strings.Compare(a.name, b.name) })
	for i, h := range got {
		got[i].show = h.id
		if slices.ContainsFunc(got, func(o askable) bool { return o.id == h.id && o.name != h.name }) {
			got[i].show = h.name
		}
	}
	return got
}

// askBoxd asks a host's boxd for JSON. boxd gives Incus 20 seconds to make a token.
func (g *guide) askBoxd(ctx context.Context, method, url string, body, reply any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b := []byte("{}")
	if body != nil {
		b, _ = json.Marshal(body)
	}
	code, got, err := g.a.boxdRequest(ctx, method, url, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return errors.New(boxdError(code, got))
	}
	return json.Unmarshal(got, reply)
}

// chooseHost offers the hosts found on the tailnet. None chosen means the owner has a line to paste.
func (g *guide) chooseHost(ctx context.Context) (askable, bool, error) {
	hosts := g.findHosts(ctx)
	var names []string
	for _, h := range hosts {
		names = append(names, h.show)
	}
	named := func(s string) (askable, bool) {
		i := slices.IndexFunc(hosts, func(h askable) bool {
			label, _, _ := strings.Cut(h.name, ".")
			return s != "" && (strings.EqualFold(s, h.show) || strings.EqualFold(s, label) || strings.EqualFold(s, h.name))
		})
		if i < 0 {
			return askable{}, false
		}
		return hosts[i], true
	}
	switch {
	case g.connect != "":
		h, ok := named(g.connect)
		if !ok {
			found := "none was found"
			if len(names) > 0 {
				found = "found: " + strings.Join(names, ", ")
			}
			return h, false, fmt.Errorf("no host called %s on your tailnet can be asked (%s). It must be on, with an up-to-date dashboard. Or give the line its setup printed: box setup send --connect '<line>'", g.connect, found)
		}
		return h, true, nil
	case len(hosts) == 0:
		return askable{}, false, nil
	case len(hosts) == 1:
		g.say("\nFound %s on your tailnet. It lets this computer in once you approve that on its dashboard.", names[0])
		yes, err := g.ok(ctx, "Ask it?")
		return hosts[0], yes && err == nil, err
	case g.yes:
		return askable{}, false, fmt.Errorf("more than one host is on your tailnet: %s. Say which: box setup send --yes --connect <name>", strings.Join(names, ", "))
	}
	g.say("\nFound on your tailnet: %s. One lets this computer in once you approve that on its dashboard.", strings.Join(names, ", "))
	for {
		s, err := g.ask(ctx, "Type the name of the one to ask, or press Enter to paste a line instead:")
		if err != nil || s == "" {
			return askable{}, false, err
		}
		if h, ok := named(s); ok {
			return h, true, nil
		}
		g.say("None of them is called %s.", s)
	}
}

// askHost asks h to let this computer in, and waits for the owner. It returns h's connect line.
func (g *guide) askHost(ctx context.Context, h askable) (connectLine, error) {
	host, _ := os.Hostname()
	base := "https://" + h.name
	var asked dash.AskReply
	if err := g.askBoxd(ctx, http.MethodPost, base+"/api/connect", dash.AskBody{Name: hostName(host)}, &asked); err != nil {
		return connectLine{}, fmt.Errorf("couldn't ask %s: %w", h.id, err)
	}
	g.say("\nAsked %s. Approve it on its dashboard, where it has the code %s:\n\n  %s\n\nWaiting for that, up to 10 minutes...", h.id, asked.Code, base)
	failed := 0
	for {
		select {
		case <-ctx.Done():
			return connectLine{}, errStopped
		case <-time.After(g.askEvery):
		}
		var a dash.AskAnswer
		if err := g.askBoxd(ctx, http.MethodPost, base+"/api/connect/"+url.PathEscape(asked.ID), nil, &a); err != nil {
			if ctx.Err() != nil {
				return connectLine{}, errStopped
			}
			if failed++; failed == askTries {
				return connectLine{}, fmt.Errorf("lost %s while waiting: %w", h.id, err)
			}
			continue
		}
		failed = 0
		switch a.State {
		case dash.AskWaiting:
		case dash.AskApproved:
			g.say("Approved.")
			return parseConnect(a.Line)
		case dash.AskRefused:
			return connectLine{}, fmt.Errorf("%s's owner refused it on the dashboard. Nothing was changed there", h.id)
		default:
			return connectLine{}, fmt.Errorf("%s stopped waiting for an answer. To ask again: box setup send --connect %s", h.id, h.show)
		}
	}
}
