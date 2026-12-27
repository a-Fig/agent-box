package boxd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// ticketRig is a PC whose runs may have tickets in a fleet manager's queue.
type ticketRig struct {
	*queueRig
	box, owner *controller.Client
	down       bool // the manager doesn't answer
}

func newTicketRig(t *testing.T) *ticketRig {
	r := &ticketRig{queueRig: newQueueRig(t, map[string]string{"user.agent-box.mode": "shared", "limits.cpu": "8", "limits.memory": "24GiB", "limits.instances": "8"})}
	m := &controller.MemServer{HostToken: "host-tok", ClientToken: "client-tok", Now: r.c.now}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		m.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.box, r.owner = &controller.Client{URL: srv.URL, Token: "client-tok"}, &controller.Client{URL: srv.URL, Token: "host-tok"}
	r.w.Tickets = r.owner
	return r
}

// off turns the PC off or on for the manager, which holds every run back meanwhile.
func (r *ticketRig) off(off bool) {
	r.t.Helper()
	if _, err := r.owner.SetHostOff(context.Background(), "pc", off, "owner"); err != nil {
		r.t.Fatal(err)
	}
}

// send joins the fleet's line and puts the run in the PC's queue, as box does, and returns its job.
func (r *ticketRig) send(ticket string) string {
	r.t.Helper()
	if _, err := r.box.AddTicket(context.Background(), controller.TicketRequest{Job: ticket, Size: "small", Agent: dash.Agent{Session: ticket}, Hosts: []controller.TicketHost{{ID: "pc"}}}); err != nil {
		r.t.Fatal(err)
	}
	req := small("widget", ticket)
	req.Ticket = ticket
	code, rep, eb := r.enqueue(req, "bundle")
	if code != http.StatusCreated {
		r.t.Fatalf("enqueue: %d %+v", code, eb)
	}
	return rep.Job
}

// check asks the manager for turns, then polls.
func (r *ticketRig) check() {
	r.w.checkTickets(context.Background())
	r.poll()
}

func (r *ticketRig) waiting(job string) (dash.Job, bool) {
	for _, j := range r.w.Queued() {
		if j.Box+"."+j.ID == job {
			return j, true
		}
	}
	return dash.Job{}, false
}

// ticket is where a run stands in the fleet's queue.
func (r *ticketRig) ticket(job string) string {
	r.t.Helper()
	got, err := r.owner.CheckTickets(context.Background(), []string{job})
	if err != nil {
		r.t.Fatal(err)
	}
	return got[0].State
}

// The fleet's queue orders the runs that wait in the PC's (#850): there is room for all of them,
// and none starts before its turn.
func TestQueueTakesTurnsFromTheFleet(t *testing.T) {
	r := newTicketRig(t)
	if !r.w.State().QueueTicket {
		t.Fatal("the PC doesn't say it takes tickets")
	}
	var meta string
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if len(args) >= 5 && args[0] == "file" && strings.HasSuffix(args[4], ".meta") {
				b, err := os.ReadFile(args[3])
				meta = string(b)
				return err
			}
			return nil
		}
	})
	r.off(true)
	a, b := r.send("widget.1"), r.send("widget.2")
	r.poll()
	for i, job := range []string{a, b} {
		j, ok := r.waiting(job)
		if !ok || j.Position != i+1 || j.Why != controller.WhyOff || j.Ticket == "" || j.Holding {
			t.Fatalf("job %d waits as %+v (%v), want place %d because the PC is off", i, j, ok, i+1)
		}
	}
	if _, err := r.owner.FrontTicket(context.Background(), "widget.2", "owner"); err != nil {
		t.Fatal(err)
	}
	r.c.add(5 * time.Second)
	r.check()
	if j, _ := r.waiting(b); j.Position != 1 {
		t.Errorf("the run moved to the front in the fleet's queue is at %d here", j.Position)
	}

	// Only b's turn has come, so the older a waits although it would fit.
	r.off(false)
	r.w.mu.Lock()
	r.w.turns["widget.2"] = turn{TicketAnswer: controller.TicketAnswer{State: controller.TicketReserved, Host: "pc"}, since: r.c.now()}
	r.w.mu.Unlock()
	if got := r.ticket("widget.2"); got != controller.TicketReserved {
		t.Fatalf("the PC is on and b is %s", got)
	}
	r.c.add(5 * time.Second)
	r.poll()
	if _, ok := r.waiting(b); ok {
		t.Fatal("b's turn came and it still waits")
	}
	if _, ok := r.waiting(a); !ok {
		t.Fatal("a started before its turn")
	}
	if got := r.ticket("widget.2"); got != controller.TicketStarted {
		t.Errorf("b runs and its ticket is %s", got)
	}
	if !strings.Contains(meta, `"ticket":"widget.2"`) {
		t.Errorf("the .meta doesn't name the ticket: %s", meta)
	}

	// The run ends, and so does its ticket.
	r.w.mu.Lock()
	j := dash.Job{Key: "k", State: dash.JobDone, Box: "widget-zz", Ticket: "widget.2"}
	r.w.settle("k", &j, j)
	r.w.mu.Unlock()
	r.check()
	if got := r.ticket("widget.2"); got != controller.TicketGone {
		t.Errorf("b ended and its ticket is %s", got)
	}
}

func TestQueueTicketsLeaveWithTheirJobs(t *testing.T) {
	r := newTicketRig(t)
	r.off(true)
	a, b := r.send("widget.1"), r.send("widget.2")
	r.poll()

	// Cancelled on the PC, its ticket goes, even if the manager is down at the time.
	r.down = true
	if !r.w.CancelQueued(a, "owner") {
		t.Fatal("a can't be cancelled")
	}
	r.check()
	r.down = false
	r.check()
	if got := r.ticket("widget.1"); got != controller.TicketGone {
		t.Errorf("a was cancelled and its ticket is %s", got)
	}

	// Taken out of the fleet's queue, it leaves the PC's.
	if _, err := r.box.DropTicket(context.Background(), "widget.2"); err != nil {
		t.Fatal(err)
	}
	r.check()
	if _, ok := r.waiting(b); ok {
		t.Error("b left the fleet's queue and still waits here")
	}
	box, id, _ := strings.Cut(b, ".")
	if j, ok := r.w.JobByID(box, id); ok {
		t.Errorf("b was cancelled and is listed as %s", j.State)
	}

	// One whose 24 hours are up in the fleet's queue is lost, as in the PC's own.
	c := r.send("widget.3")
	r.c.add(dash.QueueMaxAge - time.Minute)
	if _, err := r.box.DropTicket(context.Background(), "widget.3"); err != nil {
		t.Fatal(err)
	}
	r.check()
	box, id, _ = strings.Cut(c, ".")
	if j, _ := r.w.JobByID(box, id); j.State != dash.JobLost {
		t.Errorf("c waited a day and is listed as %q, want lost", j.State)
	}
}

// Nobody asks the manager anything while no ticket waits, and that isn't the manager's silence: a
// run that comes after a quiet while waits for its turn, even if the first question gets no answer.
func TestQueueAfterAQuietWhileStillWaitsItsTurn(t *testing.T) {
	r := newTicketRig(t)
	r.off(true)
	r.c.add(2 * ticketSilence)
	r.check()
	if _, err := r.box.AddTicket(context.Background(), controller.TicketRequest{Job: "widget.1", Size: "small", Agent: dash.Agent{Session: "s"}, Hosts: []controller.TicketHost{{ID: "pc"}}}); err != nil {
		t.Fatal(err)
	}
	r.down = true
	req := small("widget", "widget.1")
	req.Ticket = "widget.1"
	_, rep, _ := r.enqueue(req, "bundle")
	r.down = false
	r.c.add(PollEvery)
	r.poll()
	if _, ok := r.waiting(rep.Job); !ok {
		t.Error("it started before the manager said a word")
	}
}

// A turn this host has no room for goes back, so the manager doesn't keep room for it.
func TestQueueHandsBackATurnWithoutRoom(t *testing.T) {
	r := newTicketRig(t)
	r.f.set(func() { r.f.cfg["limits.memory"] = "1GiB" })
	r.poll()
	a := r.send("widget.1")
	if got := r.ticket("widget.1"); got != controller.TicketReserved {
		t.Fatalf("the manager can't see the room, and the ticket is %s", got)
	}
	r.c.add(turnUnused)
	r.check()
	if j, _ := r.waiting(a); j.Why != dash.RefusedFull {
		t.Errorf("it waits as %+v, want full", j)
	}
	if got := r.ticket("widget.1"); got != controller.TicketWaiting {
		t.Errorf("the PC is full and the ticket is still %s", got)
	}
}

// With the manager silent, the PC runs its queue by itself after a while.
func TestQueueGoesOnWithoutTheManager(t *testing.T) {
	r := newTicketRig(t)
	r.off(true)
	a := r.send("widget.1")
	r.down = true
	r.c.add(ticketSilence)
	r.check()
	if _, ok := r.waiting(a); !ok {
		t.Fatal("it started before its turn")
	}
	r.c.add(5 * time.Second)
	r.check()
	if _, ok := r.waiting(a); ok {
		t.Fatal("the manager is gone and it still waits")
	}
	r.down = false
	r.check()
	if got := r.ticket("widget.1"); got != controller.TicketGone {
		t.Errorf("it started without the manager's word and its ticket is %s", got)
	}
}

// A turn that ran out during setup sends the run back to waiting: another may have its room.
func TestQueueDoesNotStartOnALostTurn(t *testing.T) {
	r := newTicketRig(t)
	a := r.send("widget.1")
	r.off(true)
	r.c.add(2 * time.Minute) // the reservation's minute passes without a check
	r.poll()
	if _, ok := r.waiting(a); !ok {
		t.Fatal("it started although its turn had run out")
	}
	r.check()
	if j, _ := r.waiting(a); j.Why != controller.WhyOff {
		t.Errorf("it waits as %+v, want off", j)
	}
}

// A local holding job blocks a fleet-turn small job until the local holder starts, so fleet turns
// can't starve a local job that earned a hold (#847, #850).
func TestQueueLocalHoldBlocksFleetTurnUntilStarted(t *testing.T) {
	r := newTicketRig(t)
	r.f.set(func() {
		r.f.cfg["user.agent-box.mode"] = "full"
		r.f.cfg["limits.cpu"] = "4"
		in := inst("busy-0", "Running", "small", t0)
		in.Config["limits.cpu"], in.Config["limits.memory"] = "1", "4GiB"
		r.f.ins = []Instance{in}
		r.f.jobs["busy-0"] = []fakeJob{{name: "busy-0.20261124-180000-0001", state: "running", log: "x", meta: string(queueMeta("other"))}}
	})
	r.poll()

	// A local medium job with an earned hold waits for 4 CPUs while 2 CPUs are free.
	med := r.add(sized("med", "a", "medium"))
	r.w.Queue.AddPassed([]string{med.Job}, 4)
	r.poll()
	if j, ok := r.waiting(med.Job); !ok || !j.Holding {
		t.Fatalf("local med = %+v (%v), want holding", j, ok)
	}

	// A small job in the fleet's line gets its fleet turn, but is held back by the local holder.
	fl := r.send("widget.1")
	r.w.mu.Lock()
	r.w.turns["widget.1"] = turn{TicketAnswer: controller.TicketAnswer{State: controller.TicketReserved, Host: "pc"}, since: r.c.now()}
	r.w.mu.Unlock()
	r.poll()
	if j, ok := r.waiting(fl); !ok || j.Why != dash.RefusedFull {
		t.Fatalf("fleet job = %+v (%v), want waiting full behind local holder", j, ok)
	}

	// Once busy-0 ends, the local holder starts first, freeing the hold for the fleet job.
	r.end("busy-0")
	r.poll()
	if _, ok := r.waiting(med.Job); ok {
		t.Fatalf("local med should have started")
	}
}
