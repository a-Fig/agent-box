package boxd

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// How long a host keeps its history (#337), set from the page and kept in the project as the update
// channel is. Nothing is pruned until a poll has read it: boxd's default would delete what a longer
// setting keeps.

// historyDaysKey is the project key that holds the days; unset is dash.DefaultHistoryDays.
const historyDaysKey = "user.agent-box.history-days"

// historyDays reads the setting. A value the page can't have written keeps the most, so a typo
// never deletes anything.
func historyDays(cfg map[string]string) int {
	v := cfg[historyDaysKey]
	if v == "" {
		return dash.DefaultHistoryDays
	}
	if n, err := strconv.Atoi(v); err == nil && slices.Contains(dash.HistoryDays, n) {
		return n
	}
	return slices.Max(dash.HistoryDays)
}

func (s *Server) setHistoryDays(w http.ResponseWriter, r *http.Request) {
	var b dash.HistoryDaysBody
	if !decode(w, r, &b) {
		return
	}
	if !slices.Contains(dash.HistoryDays, b.Days) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, fmt.Sprintf("days is one of %v", dash.HistoryDays))
		return
	}
	m, err := s.W.SetHistoryDays(r.Context(), b.Days, s.device(r))
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// SetHistoryDays writes how long the host keeps its history and announces the machine with it. Run
// prunes after its next poll.
func (w *Watcher) SetHistoryDays(ctx context.Context, days int, by string) (dash.Machine, error) {
	args := []string{"project", "set", mode.Project, historyDaysKey + "=" + strconv.Itoa(days)}
	if days == dash.DefaultHistoryDays {
		args = []string{"project", "unset", mode.Project, historyDaysKey}
	}
	if err := w.setProject(ctx, args); err != nil {
		return dash.Machine{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.projWrites++ // a poll that read the project before this write skips its machine update (#298)
	w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: fmt.Sprintf("keep history %d days", days), Target: w.MachineID, By: by}})
	w.machine.HistoryDays = days
	w.emit(dash.Event{Name: dash.EventMachine, Data: w.machine})
	return w.machine, nil
}

// SetDays says how many days of history to keep. The first call lets Prune run.
func (h *History) SetDays(days int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.days != days {
		h.days, h.pruneDue = days, true
	}
}

// takePruneDue says whether the days changed since it last said so.
func (h *History) takePruneDue() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	due := h.pruneDue
	h.pruneDue = false
	return due
}

// expiredAt says whether the UTC day of t is before cutoff (now - (days+1)*24h).
func expiredAt(cutoff, t time.Time) bool {
	return t.UTC().Truncate(24 * time.Hour).Before(cutoff)
}

// expired says whether the day t is on is past what is kept. With h.mu held.
func (h *History) expired(t time.Time) bool {
	if h.days <= 0 {
		return false
	}
	return expiredAt(h.now().UTC().Add(-time.Duration(h.days+1)*24*time.Hour), t)
}

// Expired says whether a job that started at t is past what is kept. A long-lived box still has
// its old jobs' files, and without this a scan would put them back after a prune.
func (h *History) Expired(t time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.expired(t)
}
