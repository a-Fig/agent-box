package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

// A tailnet with two hosts, a Windows laptop, a server that is off and a friend's shared one.
const askTailnet = `{"BackendState":"Running","Self":{"DNSName":"new.example.ts.net.","UserID":7,"OS":"linux"},"Peer":{
	"a":{"DNSName":"agent-box.example.ts.net.","UserID":7,"OS":"linux","Online":true},
	"b":{"DNSName":"server.example.ts.net.","UserID":9,"OS":"linux","Online":true,"Tags":["tag:server"]},
	"c":{"DNSName":"laptop.example.ts.net.","UserID":7,"OS":"windows","Online":true},
	"d":{"DNSName":"off.example.ts.net.","UserID":7,"OS":"linux"},
	"e":{"DNSName":"friend.example.ts.net.","UserID":8,"OS":"linux","Online":true}}}`

// tailnetHosts plays the boxd of each host that can be asked: its tailnet name to its ID.
type tailnetHosts struct {
	t       *testing.T
	ids     map[string]string
	answers []dash.AskAnswer // one for each look
	asked   []string
}

func (h *tailnetHosts) do(r *http.Request) (*http.Response, error) {
	id, ok := h.ids[r.URL.Host]
	code, reply := 404, any(dash.ErrorBody{Error: "no such endpoint"})
	switch {
	case r.URL.Host != "agent-box.example.ts.net" && r.URL.Host != "server.example.ts.net":
		h.t.Errorf("asked %s", r.URL)
	case !ok:
	case r.Method == "GET" && r.URL.Path == "/api/connect":
		code, reply = 200, dash.AskHost{ID: id}
	case r.Method == "POST" && r.URL.Path == "/api/connect":
		h.asked = append(h.asked, r.URL.Host)
		code, reply = 200, dash.AskReply{ID: "secret", Code: "4821"}
	case r.Method == "POST" && r.URL.Path == "/api/connect/secret":
		code, reply = 200, h.answers[0]
		h.answers = h.answers[1:]
	}
	b, _ := json.Marshal(reply)
	return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func newAsk(t *testing.T, answers string, ids map[string]string, states ...dash.AskAnswer) (*guide, *hostWorld, *bytes.Buffer, *tailnetHosts) {
	g, w, out := newHost(t, answers)
	h := &tailnetHosts{t: t, ids: ids, answers: states}
	w.tailnet, w.serve, g.a.HTTP = askTailnet, "{}", h.do
	return g, w, out, h
}

var (
	oneHost  = map[string]string{"agent-box.example.ts.net": "pc"}
	samePC   = map[string]string{"agent-box.example.ts.net": "pc", "server.example.ts.net": "pc"}
	twoHosts = map[string]string{"agent-box.example.ts.net": "pc", "server.example.ts.net": "server"}
	waiting  = dash.AskAnswer{State: dash.AskWaiting}
	approved = dash.AskAnswer{State: dash.AskApproved, Line: testConnect}
)

func TestGuideAsksTheHost(t *testing.T) {
	g, w, out, h := newAsk(t, "y\ny\n", oneHost, waiting, waiting, approved)
	if err := g.run(context.Background(), "send"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(h.asked) != 1 || len(w.added) != 1 || w.fprs[0] != testFpr || !w.agents.has("claude") {
		t.Errorf("asked %q, added %+v", h.asked, w.added)
	}
	mustContain(t, out.String(), "Found pc on your tailnet.", "Asked pc.", "the code 4821:\n\n  https://agent-box.example.ts.net\n", "Approved.", "Connected to pc.", "It worked: the job ran on pc")
	if strings.Contains(out.String(), "tok-secret") || strings.Contains(out.String(), "secret") {
		t.Errorf("a secret was printed:\n%s", out)
	}
}

func TestGuideAskEnds(t *testing.T) {
	for state, want := range map[string]string{dash.AskRefused: "owner refused it", dash.AskGone: "To ask again: box setup send"} {
		g, w, _, _ := newAsk(t, "", oneHost, waiting, dash.AskAnswer{State: state})
		g.in, g.yes = nil, true
		if err := g.run(context.Background(), "send"); err == nil || !strings.Contains(err.Error(), want) || len(w.added) != 0 || w.agents.has("claude") {
			t.Errorf("%s: %v, added %+v", state, err, w.added)
		}
	}
}

func TestGuideChoosesTheHost(t *testing.T) {
	for name, c := range map[string]struct {
		ids              map[string]string
		answers, connect string
		yes              bool
		asked, want      string // want is in the error, or in the output when a host was asked
	}{
		"by its name":               {ids: twoHosts, answers: "nope\npc\ny\n", asked: "agent-box.example.ts.net", want: "None of them is called nope."},
		"--connect with a name":     {ids: twoHosts, connect: "server", yes: true, asked: "server.example.ts.net", want: "Asked server."},
		"--connect, another name":   {ids: oneHost, connect: "attic", yes: true, want: "no host called attic on your tailnet can be asked (found: pc)"},
		"two, and nobody to choose": {ids: twoHosts, yes: true, want: "box setup send --yes --connect <name>"},
		"two with one name":         {ids: samePC, connect: "server.example.ts.net", yes: true, asked: "server.example.ts.net", want: "Asked pc."},
		"two with one name, by it":  {ids: samePC, connect: "pc", yes: true, want: "(found: agent-box.example.ts.net, server.example.ts.net)"},
		"none, and nobody":          {yes: true, want: "none on a tailnet can be asked"},
		"a line instead":            {ids: oneHost, answers: "n\n\n", want: "no host was added"},
	} {
		t.Run(name, func(t *testing.T) {
			g, _, out, h := newAsk(t, c.answers, c.ids, approved)
			g.connect, g.yes = c.connect, c.yes
			if c.yes {
				g.in = nil
			}
			err := g.run(context.Background(), "send")
			got := out.String()
			if err != nil {
				got = err.Error()
			}
			if strings.Join(h.asked, " ") != c.asked || (err == nil) != (c.asked != "") || !strings.Contains(got, c.want) {
				t.Errorf("asked %q, error %v\n%s", h.asked, err, out)
			}
		})
	}
}

// The incus client may have the host already: then there is nothing to ask.
func TestGuideKeepsARemoteItHas(t *testing.T) {
	g, w, out, h := newAsk(t, "y\ny\n", map[string]string{"server.example.ts.net": "server"})
	w.remotes["server"] = "https://server.example.ts.net:8443"
	if err := g.run(context.Background(), "send"); err != nil || len(h.asked) != 0 || len(w.added) != 0 {
		t.Fatalf("%v, asked %q\n%s", err, h.asked, out)
	}
	mustContain(t, out.String(), "server is already connected")

	// Another host has its name here: that is said before the owner is asked.
	g, w, _, h = newAsk(t, "y\n", map[string]string{"server.example.ts.net": "server"})
	w.remotes["server"] = "https://elsewhere.example.ts.net:8443"
	if err := g.run(context.Background(), "send"); err == nil || len(h.asked) != 0 || !strings.Contains(err.Error(), "already has another host called server") {
		t.Errorf("%v, asked %q", err, h.asked)
	}
}
