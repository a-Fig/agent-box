package boxd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// A run that waits here but takes its turn in the fleet's queue (#850, docs/queue.md, "Waiting on
// the PC"). Its code is in this queue, so its agent's computer may sleep, and its ticket is in the
// controller's, which says when it goes: boxd asks for its turn as box does for a run that waits on
// a laptop. While the controller doesn't answer, it waits in line here like any other job.

const (
	ticketEvery = 15 * time.Second // box asks as often
	// ticketSilence is how long the controller may be silent before its line stops counting here.
	ticketSilence = 3 * time.Minute
	// turnUnused is how long a turn may wait for a poll that finds room before it is handed back.
	turnUnused = 3 * PollEvery
)

// ticketLine is the part of the controller's client that a waiting ticket needs.
type ticketLine interface {
	CheckTickets(ctx context.Context, jobs []string) ([]controller.TicketAnswer, error)
	StartTicket(ctx context.Context, job, host string, spend *controller.SpendReport) (controller.TicketAnswer, error)
	ReleaseTicket(ctx context.Context, job string, r controller.TicketRelease) (controller.TicketAnswer, error)
	EndTicket(ctx context.Context, job string) error
}

// turn is what the controller last said of a ticket.
type turn struct {
	controller.TicketAnswer
	since     time.Time // when its turn came; zero while it waits
	confirmed bool      // the controller knows it started
}

// FollowTickets asks the controller about the queue's tickets until ctx ends.
func (w *Watcher) FollowTickets(ctx context.Context) {
	t := time.NewTicker(ticketEvery)
	defer t.Stop()
	for {
		w.checkTickets(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkTickets ends the tickets of runs that are over, hands back the turns this host has no room
// for, and asks where the rest stand.
func (w *Watcher) checkTickets(ctx context.Context) {
	if w.Tickets == nil {
		return
	}
	w.mu.Lock()
	w.init()
	now := w.Now().UTC()
	var over, ask []string
	back := map[string]controller.TicketRelease{}
	for ticket := range w.over {
		over = append(over, ticket)
	}
	for _, it := range w.Queue.list() {
		if it.Ticket == "" || w.Queue.scriptRun(it) != nil {
			continue
		}
		if w.Queue.isStarting(it) {
			ask = append(ask, it.Ticket) // a long setup outlasts a reservation nobody renews
			continue
		}
		t, why := w.turns[it.Ticket], w.qview[it.Job].Why
		if now.Before(w.noRoom[it.Job]) {
			why = cmp.Or(why, dash.RefusedFull)
		}
		if !t.since.IsZero() && now.Sub(t.since) >= turnUnused && why != "" {
			back[it.Ticket] = controller.TicketRelease{Host: t.Host, Why: why}
			continue
		}
		ask = append(ask, it.Ticket)
	}
	w.mu.Unlock()

	for _, ticket := range over {
		if err := w.Tickets.EndTicket(ctx, ticket); err != nil {
			w.logf("boxd: queue: ending the ticket %s: %v", ticket, err) // the next check tries again
			continue
		}
		w.mu.Lock()
		delete(w.over, ticket)
		w.mu.Unlock()
	}
	for ticket, r := range back {
		got, err := w.Tickets.ReleaseTicket(ctx, ticket, r)
		w.tookTurns([]controller.TicketAnswer{got}, err)
	}
	if len(ask) > 0 {
		w.tookTurns(w.Tickets.CheckTickets(ctx, ask))
	}
}

// tookTurns keeps what the controller said. A job whose ticket is gone was cancelled in the fleet's
// queue, or waited its 24 hours there, so it leaves this one.
func (w *Watcher) tookTurns(got []controller.TicketAnswer, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.logf("boxd: queue: asking the fleet controller for turns: %v", err)
		return
	}
	now := w.Now().UTC()
	w.turnsAt = now
	byTicket := map[string]controller.TicketAnswer{}
	for _, a := range got {
		byTicket[a.Job] = a
	}
	for _, it := range w.Queue.list() {
		a, ok := byTicket[it.Ticket]
		if !ok || w.Queue.isStarting(it) || w.Queue.scriptRun(it) != nil {
			continue // startTurn finds out whether one being set up still has its turn
		}
		if a.State == controller.TicketGone {
			if now.Sub(it.QueuedAt) > dash.QueueMaxAge-time.Hour { // its ticket is a little older than it
				w.dropQueued(it, it.view, now, "waited over 24 hours")
			} else {
				w.cancelQueued(it, "the fleet's queue")
			}
			continue
		}
		t := turn{TicketAnswer: a}
		if a.State == controller.TicketReserved || a.State == controller.TicketStarted { // started: by a start here that was cut short
			if t.since = w.turns[it.Ticket].since; t.since.IsZero() {
				t.since = now
			}
		}
		w.turns[it.Ticket] = t
	}
}

// inFleetLine says whether the controller decides when it starts. Nobody asks the controller
// anything while no ticket waits, so its silence counts from when the job came. With w.mu held.
func (w *Watcher) inFleetLine(it *queued) bool {
	heard := w.turnsAt
	if it.QueuedAt.After(heard) {
		heard = it.QueuedAt
	}
	return it.Ticket != "" && w.Tickets != nil && w.Now().Sub(heard) <= ticketSilence
}

// fleetPlace is the place and reason of a job in the fleet's line, given what it waits for here.
// With w.mu held.
func (w *Watcher) fleetPlace(it *queued, why string) (int, string) {
	t := w.turns[it.Ticket]
	if t.since.IsZero() {
		return t.Position, cmp.Or(t.Why, why, dash.RefusedFull)
	}
	return 1, why
}

// startTurn tells the controller that it starts now. A turn that ran out sends it back to waiting;
// a controller that doesn't answer doesn't stop it, since the room here is real.
func (w *Watcher) startTurn(ctx context.Context, it *queued) error {
	w.mu.Lock()
	t := w.turns[it.Ticket]
	w.mu.Unlock()
	if it.Ticket == "" || w.Tickets == nil || t.Host == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, fleetTimeout)
	defer cancel()
	_, err := w.Tickets.StartTicket(ctx, it.Ticket, t.Host, nil)
	w.mu.Lock()
	defer w.mu.Unlock()
	var api *controller.APIError
	switch {
	case err == nil:
		t.confirmed = true
		w.turns[it.Ticket] = t
	case errors.As(err, &api) && api.Status == http.StatusConflict:
		delete(w.turns, it.Ticket)
		return fmt.Errorf("%w: its turn in the fleet's queue ran out", errNoRoom)
	default:
		w.logf("boxd: queue: %s starts without the fleet controller's word: %v", it.Job, err)
	}
	return nil
}

// endTicket has the next check tell the controller that ticket's run is over. With w.mu held.
func (w *Watcher) endTicket(ticket string) {
	if ticket != "" && w.Tickets != nil {
		delete(w.turns, ticket)
		w.over[ticket] = true
	}
}
