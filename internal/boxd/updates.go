package boxd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/update"
)

// updateCheckTimeout caps one GitHub release lookup below the page's 15s fetch
// timeout so boxd answers with a clear 502 error before the browser gives up.
const updateCheckTimeout = 10 * time.Second

// ReleaseLookup finds the latest releases. update.Client implements it;
// tests pass a fake so go test never calls GitHub.
type ReleaseLookup interface {
	Latest(ctx context.Context) (update.Release, error)
	// Newest is the nightly channel's release (#329).
	Newest(ctx context.Context) (update.Release, error)
}

// UpdateChecker queries the release channels on demand and caches the last
// successful result in memory. Checking is strictly read-only and leaves running builds alone.
type UpdateChecker struct {
	Lookup ReleaseLookup
	Now    func() time.Time // defaults to time.Now

	mu   sync.Mutex
	info dash.UpdateInfo
}

func (c *UpdateChecker) check(ctx context.Context, notify func(dash.UpdateInfo)) (dash.UpdateInfo, error) {
	lookup, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()

	var info dash.UpdateInfo
	rel, err := c.Lookup.Latest(lookup)
	switch {
	case errors.Is(err, update.ErrNoStable):
	case err != nil:
		return info, err
	case !update.StableTag(rel.Tag):
		return info, fmt.Errorf("latest release %q is not a stable release tag", rel.Tag)
	default:
		info.Latest = rel.Tag
	}
	// The nightly channel's release too, for a host on it (#329). Its failure leaves it unsaid.
	if rel, err := c.Lookup.Newest(lookup); err == nil && update.After(rel.Tag, info.Latest) {
		info.Nightly = rel.Tag
	}
	if err := ctx.Err(); err != nil {
		return dash.UpdateInfo{}, err // the page went, which may be all that failed Newest
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	info.CheckedAt = c.now().UTC()
	c.info = info
	notify(info)
	return info, nil
}

func (c *UpdateChecker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (s *Server) state() dash.State {
	if s.Updates == nil {
		return s.W.State()
	}
	s.Updates.mu.Lock()
	defer s.Updates.mu.Unlock()
	st := s.W.State()
	info := s.Updates.info
	st.Updates = &info
	return st
}

func (s *Server) subscribe() (dash.State, <-chan dash.Event, func()) {
	if s.Updates == nil {
		return s.W.Subscribe()
	}
	// Use the same lock order as publishing so no update event predates the snapshot.
	s.Updates.mu.Lock()
	defer s.Updates.mu.Unlock()
	st, ch, cancel := s.W.Subscribe()
	info := s.Updates.info
	st.Updates = &info
	return st, ch, cancel
}

func (s *Server) emitUpdates(info dash.UpdateInfo) {
	s.W.mu.Lock()
	s.W.emit(dash.Event{Name: dash.EventUpdates, Data: info})
	s.W.mu.Unlock()
}

func (s *Server) checkUpdates(w http.ResponseWriter, r *http.Request) {
	if s.Updates == nil || s.Updates.Lookup == nil {
		writeError(w, http.StatusBadGateway, dash.CodeUpdateCheck, "Update checks are unavailable on this server.")
		return
	}
	info, err := s.Updates.check(r.Context(), s.emitUpdates)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		log.Printf("check for updates: %v", err)
		writeError(w, http.StatusBadGateway, dash.CodeUpdateCheck, dash.UpdateCheckFailed)
		return
	}
	writeJSON(w, http.StatusOK, info)
}
