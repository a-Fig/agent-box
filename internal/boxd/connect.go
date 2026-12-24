package boxd

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Connecting a computer without copying a line from the host (#757). box setup on the new computer
// asks here, over the tailnet. The page shows the request, and once the owner approves it, the
// computer gets the single-use line setup-host.sh prints, made only then.
//
// Owners guards all of this as it does the page, so only the owner's own devices can ask. An
// approval says one of them clicked it: a program running there could too.

const (
	askFor  = 10 * time.Minute // how long an unanswered request stays
	askQuit = 90 * time.Second // or since the computer last looked. It does every 2s, but gives a look 30s
	maxAsks = 5
)

// ask is one computer waiting. id is its own secret: only it can fetch the line.
type ask struct {
	dash.Ask
	id     string
	answer string // dash.AskWaiting until the owner answers
	line   string // made at the first look after an approval, and the same at each one after
	seen   time.Time
}

func (s *Server) connectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/connect", s.canAsk)
	mux.Handle("POST /api/connect", control(http.HandlerFunc(s.askToConnect)))
	mux.Handle("POST /api/connect/{id}", control(http.HandlerFunc(s.askAnswer)))
	mux.Handle("POST /api/asks/{code}", control(http.HandlerFunc(s.answerAsk)))
	mux.HandleFunc("GET /api/clients", s.clients)
	mux.Handle("POST /api/clients/{fingerprint}/remove", control(http.HandlerFunc(s.removeClient)))
}

// canAsk tells box setup that this is a host it can ask. An overflow host isn't one: connecting it
// takes its waker's address too (docs/overflow.md).
func (s *Server) canAsk(w http.ResponseWriter, _ *http.Request) {
	if s.W.Overflow {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "an overflow host is connected by hand")
		return
	}
	writeJSON(w, http.StatusOK, dash.AskHost{ID: s.W.MachineID})
}

var validAskName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)

func (s *Server) askToConnect(w http.ResponseWriter, r *http.Request) {
	var b dash.AskBody
	if !decode(w, r, &b) {
		return
	}
	if s.W.Overflow || !validAskName.MatchString(b.Name) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "asking to connect needs the computer's name, and a host that isn't an overflow one")
		return
	}
	// The name Tailscale knows the device by, which it can't make up, over the one it gave.
	name := b.Name
	if d := s.device(r); validAskName.MatchString(d) {
		name = d
	}
	a, ok := s.W.addAsk(name)
	if !ok {
		writeError(w, http.StatusConflict, dash.CodeConflict, "too many computers are waiting for an answer already")
		return
	}
	writeJSON(w, http.StatusOK, dash.AskReply{ID: a.id, Code: a.Code})
}

// askAnswer is how the computer that asked waits: it looks every 2 seconds.
func (s *Server) askAnswer(w http.ResponseWriter, r *http.Request) {
	a := s.W.lookAsk(r.PathValue("id"))
	reply := dash.AskAnswer{State: a.answer}
	if a.answer == dash.AskApproved {
		s.lineMu.Lock() // one look makes the line
		defer s.lineMu.Unlock()
		if a = s.W.lookAsk(a.id); a.answer == dash.AskApproved && a.line == "" {
			line, err := s.connectLine(r, a.Name)
			if err != nil { // the next look tries again
				s.W.logf("boxd: a connect line for %s: %v", a.Name, err)
				writeError(w, http.StatusBadGateway, dash.CodeIncus, "it was approved, but Incus didn't make its token: "+err.Error())
				return
			}
			a.line = line
			s.W.keepLine(a.id, line)
		}
		reply = dash.AskAnswer{State: a.answer, Line: a.line}
	}
	writeJSON(w, http.StatusOK, reply)
}

func (s *Server) answerAsk(w http.ResponseWriter, r *http.Request) {
	var b dash.AskAnswerBody
	if !decode(w, r, &b) {
		return
	}
	asks, ok := s.W.answerAsk(r.PathValue("code"), b.Approve, s.device(r))
	if !ok {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "That computer isn't asking any more.")
		return
	}
	writeJSON(w, http.StatusOK, asks)
}

// connectLine makes the line box setup send --connect takes, as setup-host.sh's connect_client
// does. The address is the name the computer reached this host by.
func (s *Server) connectLine(r *http.Request, name string) (string, error) {
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	host, _, _ := strings.Cut(r.Host, ":")
	if !validHost.MatchString(host) {
		return "", fmt.Errorf("asked at %q, which isn't a host name", r.Host)
	}
	addr, err := s.W.Incus.CLI(ctx, "", "config", "get", "core.https_address")
	if err != nil {
		return "", err
	}
	port := strings.TrimSpace(string(addr))
	port = port[strings.LastIndex(port, ":")+1:]
	info, err := s.W.Incus.CLI(ctx, "", "info")
	if err != nil {
		return "", err
	}
	print := fingerprintLine.FindSubmatch(info)
	if port == "" || print == nil {
		return "", errors.New("Incus doesn't say its port and certificate")
	}
	// One left from an attempt that got no further would be shown instead of a new one.
	trust := "box-" + name
	s.W.Incus.CLI(ctx, "", "config", "trust", "revoke-token", trust)
	out, err := s.W.Incus.CLI(ctx, "", "config", "trust", "add", trust, "--restricted", "--projects", mode.Project)
	if err != nil {
		return "", err
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		return "", errors.New("Incus printed no token")
	}
	return fmt.Sprintf("echo %s | incus remote add %s https://%s:%s --token %s --project %s", print[1], s.W.MachineID, host, port, lines[len(lines)-1], mode.Project), nil
}

var validHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

var fingerprintLine = regexp.MustCompile(`(?m)^ *certificate_fingerprint: *"?([0-9a-f]{64})`)

// addAsk files a request under a code no other one waiting has.
func (w *Watcher) addAsk(name string) (ask, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dropAsks()
	if len(w.waiting()) >= maxAsks {
		return ask{}, false
	}
	now := w.Now().UTC()
	a := ask{Ask: dash.Ask{Name: name, At: now}, id: rand.Text(), answer: dash.AskWaiting, seen: now}
	for a.Code == "" || slices.ContainsFunc(w.asks, func(b ask) bool { return b.Code == a.Code }) {
		n, _ := rand.Int(rand.Reader, big.NewInt(9000))
		a.Code = fmt.Sprint(1000 + n.Int64())
	}
	w.asks = append(w.asks, a)
	w.emitAsks()
	return a, true
}

// lookAsk is the request with this id, noting that its computer still waits. An answered one stays
// until its computer stops looking, in case the answer didn't reach it; one that isn't there reads
// as gone.
func (w *Watcher) lookAsk(id string) ask {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dropAsks()
	i := slices.IndexFunc(w.asks, func(a ask) bool { return a.id == id })
	if i < 0 {
		return ask{answer: dash.AskGone}
	}
	w.asks[i].seen = w.Now()
	return w.asks[i]
}

func (w *Watcher) keepLine(id, line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i := slices.IndexFunc(w.asks, func(a ask) bool { return a.id == id }); i >= 0 {
		w.asks[i].line, w.asks[i].seen = line, w.Now()
	}
}

func (w *Watcher) answerAsk(code string, approve bool, by string) ([]dash.Ask, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dropAsks()
	i := slices.IndexFunc(w.asks, func(a ask) bool { return a.Code == code && a.answer == dash.AskWaiting })
	if i < 0 {
		return nil, false
	}
	did := "refuse"
	w.asks[i].answer = dash.AskRefused
	if approve {
		did, w.asks[i].answer = "approve", dash.AskApproved
	}
	w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: did + " computer", Target: w.asks[i].Name, By: by}})
	w.emitAsks()
	return w.waiting(), true
}

// dropAsks forgets the requests nobody answered and those whose computer stopped waiting. Called
// with w.mu held.
func (w *Watcher) dropAsks() {
	now, n := w.Now(), len(w.asks)
	w.asks = slices.DeleteFunc(w.asks, func(a ask) bool {
		return a.answer == dash.AskWaiting && now.Sub(a.At) > askFor || now.Sub(a.seen) > askQuit
	})
	if len(w.asks) != n {
		w.emitAsks()
	}
}

// waiting is what the page shows: the requests with no answer yet.
func (w *Watcher) waiting() []dash.Ask {
	out := []dash.Ask{}
	for _, a := range w.asks {
		if a.answer == dash.AskWaiting {
			out = append(out, a.Ask)
		}
	}
	return out
}

func (w *Watcher) emitAsks() { w.emit(dash.Event{Name: dash.EventAsks, Data: w.waiting()}) }

// clients lists the computers trusted for the boxes' project: those whose agents may use this host.
// One trusted for all of Incus is the owner's own business and isn't listed. A line pasted from
// setup-host.sh names the certificate after the host, so whose it is isn't known: it has no name.
func (s *Server) clients(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	got, err := s.trusted(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (s *Server) trusted(ctx context.Context) ([]dash.Client, error) {
	out, err := s.W.Incus.CLI(ctx, "", "config", "trust", "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	var certs []struct {
		Name, Type, Fingerprint string
		Restricted              bool
		Projects                []string
	}
	if err := json.Unmarshal(out, &certs); err != nil {
		return nil, fmt.Errorf("incus config trust list: %w", err)
	}
	got := []dash.Client{}
	for _, c := range certs {
		if c.Type == "client" && c.Restricted && slices.Contains(c.Projects, mode.Project) {
			name := strings.TrimPrefix(c.Name, "box-")
			if name == s.W.MachineID {
				name = ""
			}
			got = append(got, dash.Client{Name: name, Fingerprint: c.Fingerprint})
		}
	}
	slices.SortFunc(got, func(a, b dash.Client) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Fingerprint, b.Fingerprint))
	})
	return got, nil
}

func (s *Server) removeClient(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	got, err := s.trusted(ctx)
	i := slices.IndexFunc(got, func(c dash.Client) bool { return c.Fingerprint == r.PathValue("fingerprint") })
	if err == nil && i < 0 {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "That computer isn't connected any more.")
		return
	}
	if err == nil {
		_, err = s.W.Incus.CLI(ctx, "", "config", "trust", "remove", got[i].Fingerprint)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
		return
	}
	by := s.device(r)
	s.W.mu.Lock()
	s.W.record(record{Type: recControl, At: s.W.Now().UTC(), Control: &controlRec{Action: "remove computer", Target: cmp.Or(got[i].Name, "one added with a pasted line"), By: by}})
	s.W.mu.Unlock()
	writeJSON(w, http.StatusOK, slices.Delete(got, i, i+1))
}
