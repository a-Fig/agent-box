package boxd

import (
	"context"
	"net/http"
	"strings"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
)

// A host's update channel and Go back to stable (#329), as in Murmur's Settings: boxd writes the
// project keys (update.ChannelKey, update.HoldKey) from the page, and the tray's updater and
// update-boxd.sh read them at each hourly check. Only the tray writes the mode key; these are
// boxd's, as the host's name is.

func (s *Server) setUpdates(w http.ResponseWriter, r *http.Request) {
	var b dash.UpdatesBody
	if !decode(w, r, &b) {
		return
	}
	if !update.ValidChannel(b.Channel) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "updates are off, stable or nightly")
		return
	}
	m, err := s.W.SetUpdates(r.Context(), b.Channel, s.device(r))
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) backToStable(w http.ResponseWriter, r *http.Request) {
	var b struct{}
	if !decode(w, r, &b) {
		return
	}
	m, err := s.W.BackToStable(r.Context(), s.device(r))
	if ce, ok := err.(*controlError); ok {
		writeError(w, ce.status, ce.code, ce.msg)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// SetUpdates writes the host's channel, stable as unset, and announces the machine with it. It
// leaves a hold alone: a held nightly stays held on the nightly channel until a newer one is out.
func (w *Watcher) SetUpdates(ctx context.Context, channel, by string) (dash.Machine, error) {
	args := []string{"project", "set", mode.Project, update.ChannelKey + "=" + channel}
	if channel == update.ChannelStable {
		args = []string{"project", "unset", mode.Project, update.ChannelKey}
	}
	if err := w.setProject(ctx, args); err != nil {
		return dash.Machine{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.projWrites++ // a poll that read the project before this write skips its machine update (#298)
	w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: "updates " + channel, Target: w.MachineID, By: by}})
	hold := ""
	if w.machine.Updates != nil {
		hold = w.machine.Updates.Hold
	}
	w.machine.Updates = &dash.UpdateSetting{Channel: channel, Hold: hold}
	w.emit(dash.Event{Name: dash.EventMachine, Data: w.machine})
	return w.machine, nil
}

// BackToStable holds the newest nightly that boxd or the tray runs, so each part running it (or an
// older one) installs the latest stable release at its next hourly check, older or not, and the
// nightly channel takes no nightly again until a newer one is out (Murmur's murmur.updateSkip).
func (w *Watcher) BackToStable(ctx context.Context, by string) (dash.Machine, error) {
	w.mu.Lock()
	m := w.machine
	w.mu.Unlock()
	hold := BackFrom(m)
	switch {
	case hold == "":
		return m, &controlError{http.StatusConflict, dash.CodeBadRequest, "neither boxd nor the tray runs a nightly it can go back from"}
	case m.Updates != nil && m.Updates.Channel == update.ChannelOff:
		return m, &controlError{http.StatusConflict, dash.CodeBadRequest, "updates are off on this host, so nothing would install"}
	case m.Updates != nil && update.ValidTag(m.Updates.Hold) && !update.After(hold, m.Updates.Hold):
		// A lower hold would let the held nightly back in (a second tab, or a stale page).
		return m, &controlError{http.StatusConflict, dash.CodeBadRequest, "already going back from " + m.Updates.Hold}
	}
	if err := w.setProject(ctx, []string{"project", "set", mode.Project, update.HoldKey + "=" + hold}); err != nil {
		return dash.Machine{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.projWrites++ // a poll that read the project before this write skips its machine update (#298)
	w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: "back to stable from " + hold, Target: w.MachineID, By: by}})
	u := dash.UpdateSetting{Channel: update.ChannelStable}
	if w.machine.Updates != nil {
		u = *w.machine.Updates
	}
	u.Hold = hold
	w.machine.Updates = &u
	w.emit(dash.Event{Name: dash.EventMachine, Data: w.machine})
	return w.machine, nil
}

// BackFrom is the nightly Go back to stable would hold on m: the newer of the nightlies boxd and
// the tray run, or "" when neither runs one. A build from before #329 (no Channels) knows no hold
// and follows stable only, so it can't go back and isn't counted.
func BackFrom(m dash.Machine) string {
	hold := ""
	for _, v := range []*dash.Version{m.Boxd, m.Tray} {
		if v != nil && v.Channels && update.Nightly(v.Tag) && update.After(v.Tag, hold) {
			hold = v.Tag
		}
	}
	return hold
}

// updateSetting is the host's choice as the project's config holds it.
func updateSetting(cfg map[string]string) *dash.UpdateSetting {
	hold := strings.TrimSpace(cfg[update.HoldKey])
	if !update.ValidTag(hold) {
		hold = ""
	}
	return &dash.UpdateSetting{Channel: update.Channel(cfg[update.ChannelKey]), Hold: hold}
}

func (w *Watcher) setProject(ctx context.Context, args []string) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	// The tray writes the project's keys every few seconds (jobrun.RetryETag).
	return jobrun.RetryETag(ctx, func() error {
		_, err := w.Incus.CLI(ctx, "", args...)
		return err
	})
}
