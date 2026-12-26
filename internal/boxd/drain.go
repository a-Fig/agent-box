package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// An overflow host's waker shuts the runtime down when it idles (#439). It asks boxd first,
// because only boxd knows what the runtime still holds, and a run must not land while the
// runtime is going down.
//
// A drain succeeds only when nothing is left: no queued job and no box. A box is where a
// running or paused job lives and where an ended one's files wait for box pull, so "no box"
// covers them all. From then on boxd refuses the queue, and mode.DrainingKey on the project
// tells box, which launches straight on Incus, to leave its run unstarted. The key is set
// before the boxes are counted, and box reads it after its box exists and before its job
// starts, so one of the two always sees the other. mode.DrainUntilKey holds the time the drain
// ends, so a drain that no shutdown follows ends by itself.

// drainHold is how long a drain refuses runs. The waker shuts the runtime down within
// seconds of a drain; a boxd that is still running after this long wasn't shut down, and
// takes runs again. box compares the end with the laptop's clock, and a WSL clock can fall
// behind while its machine sleeps, so the hold also has to outlast that lag.
const drainHold = 10 * time.Minute

var errDraining = errors.New("this host is shutting down after idling; a run wakes it again")

// DrainReply is the answer of GET and POST /api/drain.
type DrainReply struct {
	// Left is what the runtime still holds, in words; "" is nothing.
	Left string `json:"left"`
	// Draining says boxd now refuses new runs, until it is shut down or drainHold passes.
	Draining bool `json:"draining"`
}

// Left says what the runtime still holds, "" for nothing. It reads Incus afresh: the poll's
// listing can be seconds old, and a box launched since then must count.
func (w *Watcher) Left(ctx context.Context) (string, error) {
	if n := len(w.Queue.list()); n > 0 {
		return fmt.Sprintf("%d queued job(s)", n), nil
	}
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	uids, err := w.Incus.InstanceUIDs(ctx)
	if err != nil {
		return "", err
	}
	if len(uids) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(uids))
	for name := range uids {
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) > 3 {
		return fmt.Sprintf("%d boxes: %s and %d more", len(names), strings.Join(names[:3], ", "), len(names)-3), nil
	}
	return fmt.Sprintf("%d box(es): %s", len(names), strings.Join(names, ", ")), nil
}

// errNotOverflow refuses a drain on an always-on host: nothing shuts its runtime down.
var errNotOverflow = errors.New("only an overflow host drains: this boxd's config doesn't say role overflow")

// Drain makes boxd refuse new runs if nothing is left, and says what is left if something
// is. The refusal starts first and the count comes second, so a run that arrives meanwhile
// is either refused or counted. One drain runs at a time (drainMu): the keys a drain sets are
// never cleared by another that found something left. One asked for again counts again, and
// its hold starts over.
func (w *Watcher) Drain(ctx context.Context) (left string, err error) {
	if !w.Overflow {
		return "", errNotOverflow
	}
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	until := w.Now().UTC().Add(drainHold).Truncate(time.Second) // DrainUntilKey holds whole seconds
	w.setDrain(until)
	if err = w.setDrainKeys(ctx, "true", until.Format(time.RFC3339)); err == nil {
		left, err = w.Left(ctx)
	}
	if err != nil || left != "" {
		w.setDrain(time.Time{})
		if err := w.ClearDrain(context.WithoutCancel(ctx)); err != nil {
			w.logf("boxd: can't clear %s, so box leaves runs unstarted here until %s: %v", mode.DrainingKey, until.Format(time.RFC3339), err)
		}
		return left, err
	}
	w.logf("boxd: draining: nothing is left, so new runs are refused until the runtime is shut down")
	return "", nil
}

func (w *Watcher) setDrain(until time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.drainUntil = until
}

// Draining says whether boxd is refusing new runs for a shutdown.
func (w *Watcher) Draining() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drainUntil.After(w.Now())
}

// ClearDrain clears both keys. They are in Incus's database, so they outlive the shutdown they
// were set for, and a run can start the runtime again before the drain's end: boxd calls this
// before it serves.
func (w *Watcher) ClearDrain(ctx context.Context) error {
	return w.setDrainKeys(ctx, "", "")
}

// setDrainKeys writes both keys in one update; "" unsets one.
func (w *Watcher) setDrainKeys(ctx context.Context, draining, until string) error {
	return w.setProject(ctx, []string{"project", "set", mode.Project, mode.DrainingKey + "=" + draining, mode.DrainUntilKey + "=" + until})
}

func (s *Server) drainRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/drain", func(w http.ResponseWriter, r *http.Request) {
		left, err := s.W.Left(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, DrainReply{Left: left, Draining: s.W.Draining()})
	})
	mux.Handle("POST /api/drain", control(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		left, err := s.W.Drain(r.Context())
		if errors.Is(err, errNotOverflow) {
			writeError(w, http.StatusConflict, dash.CodeBadRequest, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, DrainReply{Left: left, Draining: left == ""})
	})))
}

// AskDrain is `boxd -idle` and `boxd -drain`: it asks the boxd running on this host what is
// left, and with drain also to refuse new runs if nothing is. The waker runs it inside the
// runtime, where boxd listens, as the host's first owner.
func AskDrain(ctx context.Context, cfg Config, drain bool) (DrainReply, error) {
	var reply DrainReply
	if len(cfg.Owners) == 0 {
		return reply, errors.New("the config names no owner to ask as")
	}
	method, body := http.MethodGet, io.Reader(nil)
	if drain {
		method, body = http.MethodPost, bytes.NewReader([]byte("{}"))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+cfg.Listen+"/api/drain", body)
	if err != nil {
		return reply, err
	}
	req.Header.Set(LoginHeader, cfg.Owners[0])
	if drain {
		req.Header.Set(dash.ControlHeader, "1")
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return reply, err
	}
	if resp.StatusCode != http.StatusOK {
		return reply, fmt.Errorf("boxd answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if err := json.Unmarshal(b, &reply); err != nil {
		return reply, fmt.Errorf("boxd's answer: %w", err)
	}
	return reply, nil
}
