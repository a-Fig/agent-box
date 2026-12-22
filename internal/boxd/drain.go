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
// starts, so one of the two always sees the other.

// drainHold is how long a drain refuses runs before boxd takes it back. The waker shuts the
// runtime down within seconds of a drain; a boxd that is still running after this long
// wasn't shut down, and goes back to taking runs.
const drainHold = 2 * time.Minute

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
	if w.Queue != nil {
		if n := w.Queue.Len(); n > 0 {
			return fmt.Sprintf("%d queued job(s)", n), nil
		}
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
// is either refused or counted. One drain, or its end, runs at a time (drainMu): the key a
// drain sets is never cleared by an older one's end.
func (w *Watcher) Drain(ctx context.Context) (left string, err error) {
	if !w.Overflow {
		return "", errNotOverflow
	}
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	// A drain asked for again is a new one: it counts again, and its hold starts over, so
	// the earlier one's timer doesn't end it.
	w.mu.Lock()
	if w.drainTimer != nil {
		w.drainTimer.Stop()
		w.drainTimer = nil
	}
	w.draining = true
	w.drains++
	gen := w.drains
	w.mu.Unlock()
	if err = w.setProject(ctx, []string{"project", "set", mode.Project, mode.DrainingKey + "=true"}); err == nil {
		left, err = w.Left(ctx)
	}
	if err != nil || left != "" {
		w.endDrainLocked(context.WithoutCancel(ctx), gen)
		return left, err
	}
	w.logf("boxd: draining: nothing is left, so new runs are refused until the runtime is shut down")
	t := time.AfterFunc(drainHold, func() {
		endCtx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		defer cancel()
		w.endDrain(endCtx, gen)
	})
	w.mu.Lock()
	if w.drains == gen && w.draining {
		w.drainTimer = t
	} else {
		t.Stop()
	}
	w.mu.Unlock()
	return "", nil
}

// Draining says whether boxd is refusing new runs for a shutdown.
func (w *Watcher) Draining() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.draining
}

// endDrain takes drain gen back, unless a later one has replaced it.
func (w *Watcher) endDrain(ctx context.Context, gen int) {
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	w.endDrainLocked(ctx, gen)
}

// endDrainLocked is endDrain with drainMu held.
func (w *Watcher) endDrainLocked(ctx context.Context, gen int) {
	w.mu.Lock()
	if gen != w.drains || !w.draining {
		w.mu.Unlock()
		return
	}
	if w.drainTimer != nil {
		w.drainTimer.Stop()
		w.drainTimer = nil
	}
	w.draining = false
	w.mu.Unlock()
	if err := w.setProject(ctx, []string{"project", "unset", mode.Project, mode.DrainingKey}); err != nil {
		w.logf("boxd: can't clear %s, so box will keep leaving runs unstarted here: %v", mode.DrainingKey, err)
		return
	}
	w.logf("boxd: no longer draining: the runtime wasn't shut down")
}

// ClearStaleDrain clears a drain this boxd didn't make. The key is in Incus's database, so
// it outlives the shutdown it was set for, and the boxd that starts afterwards takes runs.
// boxd calls it before it serves; a poll that still finds the key calls it again.
func (w *Watcher) ClearStaleDrain(ctx context.Context) error {
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	if w.Draining() {
		return nil // the key is this boxd's own
	}
	return w.setProject(ctx, []string{"project", "unset", mode.Project, mode.DrainingKey})
}

// clearStaleDrain has ClearStaleDrain run when a poll finds the key and no drain, one at a
// time. With w.mu held.
func (w *Watcher) clearStaleDrain(proj Project) {
	if proj.Config[mode.DrainingKey] == "" || w.draining || w.clearing {
		return
	}
	w.clearing = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		defer cancel()
		if err := w.ClearStaleDrain(ctx); err != nil {
			w.logf("boxd: can't clear a stale %s: %v", mode.DrainingKey, err)
		}
		w.mu.Lock()
		w.clearing = false
		w.mu.Unlock()
	}()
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

var drainHTTPClient = &http.Client{Timeout: controlTimeout}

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
	resp, err := drainHTTPClient.Do(req)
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
