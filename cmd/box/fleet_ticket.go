package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// The fleet's queue (#844). The fleet manager keeps one line for every host (internal/controller,
// queue.go), and each run asks it first, even with room free. What it gets is a ticket: the
// manager knows a run's size, agent and allowed hosts, never its code, command or env. Those stay
// here until the ticket is given a host, and box then sends them there.
//
// A run given a host at once starts as any other. One that has to wait is snapshotted, and
// whoever follows it, its watcher or a waiting box run, asks every ticketPoll where it stands. On
// its turn that follower starts it. The job's own ID names its host, so the ticket's record then
// points to it (Moved), and box_job, box_cancel and box_pull take either ID.
//
// A run whose follower doesn't ask, because the laptop sleeps, misses its turn and keeps its place.
// With no manager, or one that doesn't answer, a run goes out as it did before the queue.
//
// The files, beside push.go's:
//
//	<job>.ticket     a waiting run: its own ID. A started job: the ticket it had, until it ends
//	<job>.plan       a waiting run as box was asked for it, env values included, until it leaves
//	<job>.waiting    when its follower last looked, so that one check asks for every such run
//	<job>.moving     a lease held while it starts
//	<job>.starting   the job it is becoming, from the manager's yes until its record is written
//	queue.answers    the last check's answers

const (
	// ticketPoll is how often a device asks after its waiting runs, all in one request.
	ticketPoll = 15 * time.Second
	// ticketFresh is how long after its follower's last look a run is still asked after.
	ticketFresh = time.Minute
	// ticketRenew keeps a reservation, which lasts controller.TicketTTL, while a run is set up.
	ticketRenew = 20 * time.Second
	// startLease covers a waiting run's start, which can wake a host and uploads the snapshot. One
	// left by a process that died ends then.
	startLease = 10 * time.Minute
	// capRetry is how long the line leaves out a cloud host that reached its monthly cap or is
	// paused: unlike a busy one, it isn't free again in minutes.
	capRetry = 15 * time.Minute
)

const answersFile = "queue.answers"

// ticketRun is a run's ticket while box sends it to the host it was given.
type ticketRun struct {
	client *controller.Client
	job    string // the ticket's ID, <repo's box>.<ref>
	host   string // the host it has now, by the manager's ID
	// started is the job it became, once the manager said yes to the start.
	started string
	stop    func() // ends renew
}

// queuePlan is <job>.plan. The snapshot stays in the worktree's repo as a commit that no ref
// names; git keeps such commits for two weeks.
type queuePlan struct {
	Opts      RunOpts              `json:"opts"`
	Repo      repo                 `json:"repo"`
	Info      jobMeta              `json:"info"`
	Commit    string               `json:"commit"`
	Base      string               `json:"base,omitempty"`
	Source    *dash.SourceRevision `json:"source,omitempty"`
	AttemptID string               `json:"attemptId,omitempty"`
}

// startingJob is <job>.starting.
type startingJob struct {
	Job  string     `json:"job"`
	Host *fleetHost `json:"host"`
	New  bool       `json:"new"`
}

// askFleet asks the manager for the run's turn, and takes the run from there. asked is false when
// there is no manager or its queue doesn't answer: the caller then sends the run out without one.
func (a *App) askFleet(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, prepared *fleetRun) (r JobResult, asked bool, err error) {
	if a.StateDir == "" {
		return r, false, nil
	}
	client, err := a.configuredControllerClient()
	if err != nil || client == nil {
		return r, false, nil // what reads the manager for its order and pause says what is wrong
	}
	t := &ticketRun{client: client, job: prepared.repo.Name + "." + prepared.ref}
	ans, err := client.AddTicket(ctx, ticketRequest(t.job, o, sz, targets, prepared.info))
	if ctx.Err() != nil {
		a.dropTicket(ctx, t.job)
		return JobResult{Code: 1}, true, ctx.Err()
	}
	if err != nil {
		if apiStatus(err) == 0 { // it may have the ticket, and only its answer was lost
			go a.dropTicket(ctx, t.job)
		}
		if s := apiStatus(err); s != http.StatusNotFound && s != http.StatusMethodNotAllowed { // else it is from before #844
			a.warn("box: the fleet's queue didn't answer (" + firstLine(err.Error()) + "), so this run doesn't wait its turn there")
		}
		return r, false, nil
	}
	prepared.ticket = t
	r, err = a.runTicket(ctx, o, sz, targets, prepared, ans)
	return r, true, err
}

func apiStatus(err error) int {
	var api *controller.APIError
	if errors.As(err, &api) {
		return api.Status
	}
	return 0
}

func ticketRequest(job string, o RunOpts, sz mode.Size, targets []fleetHost, info jobMeta) controller.TicketRequest {
	short := shortName
	t := controller.TicketRequest{Job: job, Size: sz.Name, SizeSet: o.Size != "", GPU: sz.GPU, Reuse: !o.New && !sz.GPU,
		TimeoutSec: int(o.Timeout / time.Second), NoWait: !o.Queue,
		Agent: dash.Agent{Client: short(info.Agent.Client), Session: short(info.Agent.Display), Host: short(info.Agent.Host)}}
	for _, h := range targets {
		t.Hosts = append(t.Hosts, controller.TicketHost{ID: notesID(h.Name, h.ControllerID), Priority: h.Priority, Cloud: h.Kind != "", Overflow: h.overflow()})
	}
	return t
}

// runTicket does what the manager's answers say, until the run has started, waits in line, or has
// no host left. A host that turns it away hands the ticket back, which brings the next answer.
func (a *App) runTicket(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, prepared *fleetRun, ans controller.TicketAnswer) (r JobResult, err error) {
	t := prepared.ticket
	waits := false
	defer func() {
		switch {
		case t.started != "" && r.Job == "": // the host refused the start in a way no other host is tried for
			a.endTicket(t.started)
			a.unstart(t)
		case t.started == "" && !waits:
			a.dropTicket(ctx, t.job)
		}
	}()
	last := &fleetRefusal{}
	var tried []fleetCandidate
	for ans.State == controller.TicketReserved {
		t.host = ans.Host
		release := controller.TicketRelease{Host: ans.Host, Why: controller.WhyUnfit, Unfit: true}
		i := slices.IndexFunc(targets, func(h fleetHost) bool { return notesID(h.Name, h.ControllerID) == ans.Host })
		lost := false
		if i >= 0 { // else hosts.json lost it while the run waited
			t.renew(ctx)
			once := o
			once.Queue = false // the line is the manager's
			res, refused, err := a.routeRun(ctx, once, sz, targets[i:i+1], prepared)
			t.stop()
			if refused == nil {
				return res, err
			}
			if ctx.Err() != nil {
				return JobResult{Code: 1}, ctx.Err()
			}
			a.unstart(t)
			lost, last, release = refused.lost, refused, refused.release(ans.Host)
			if refused.pick.Invalid {
				return a.refuseRun(ctx, o, sz, prepared.info, refused)
			}
			tried = append(slices.DeleteFunc(tried, func(c fleetCandidate) bool { return c.Host.Name == targets[i].Name }), refused.candidates...)
		}
		if lost {
			ans, err = t.check(ctx)
		} else {
			ans, err = t.client.ReleaseTicket(ctx, t.job, release)
		}
		if err != nil { // the manager still has the ticket, and its place
			ans = controller.TicketAnswer{State: controller.TicketWaiting, Why: controller.WhyOffline}
		}
	}
	// A GPU run doesn't wait out My PC, which can last hours.
	mypc := sz.GPU && ans.Why == refusedMyPC && !slices.ContainsFunc(targets, func(h fleetHost) bool { return h.Kind != "" })
	if ans.State == controller.TicketWaiting && o.Queue && !mypc {
		r, err = a.waitInLine(ctx, o, sz, targets, prepared, ans)
		waits = err == nil
		return r, err
	}
	if last.setupErr != nil || ctx.Err() != nil {
		return last.failedSetup, errors.Join(last.setupErr, ctx.Err())
	}
	if ans.State == controller.TicketGone && ans.Why == "" {
		fmt.Fprintf(a.Err, "box: this run was taken off the fleet's queue; nothing started\n")
		return JobResult{State: statePaused, Code: exitPaused}, nil
	}
	// The manager gives one word for why. The hosts give the reason, and what would fit.
	req := fleetPickRequest(o, sz, prepared.repo)
	req.Queue = false
	rest := slices.DeleteFunc(slices.Clone(targets), func(h fleetHost) bool {
		return slices.ContainsFunc(tried, func(c fleetCandidate) bool { return c.Host.Name == h.Name })
	})
	cands, _ := a.probeFleetTiers(ctx, tried, rest, req, prepared.info.Repo, &prepared.cloudPaused)
	a.holdCloudPause(cands, &prepared.cloudPaused)
	last.candidates, last.pick = cands, pickFleetHost(cands, req)
	if last.pick.Action != pickRefuse {
		if o.trace != nil {
			o.trace.setup.FailPhase, o.trace.setup.Why = "route", ans.Why
		}
		fmt.Fprintf(a.Err, "box: refused: other runs in the fleet's queue have the room there is (%s); nothing started\n", waitText(ans.Why))
		return JobResult{State: statePaused, Code: exitPaused}, nil
	}
	return a.refuseRun(ctx, o, sz, prepared.info, last)
}

// check asks where this one ticket stands.
func (t *ticketRun) check(ctx context.Context) (controller.TicketAnswer, error) {
	answers, err := t.client.CheckTickets(ctx, []string{t.job})
	if err != nil || len(answers) == 0 {
		return controller.TicketAnswer{}, errors.Join(err, errors.New("no answer"))
	}
	return answers[0], nil
}

// renew keeps the ticket's reservation until t.stop.
func (t *ticketRun) renew(ctx context.Context) {
	ctx, t.stop = context.WithCancel(ctx)
	go func() {
		tick := time.NewTicker(ticketRenew)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				t.check(ctx)
			}
		}
	}()
}

// confirmStart asks the manager, just before the job starts, whether the run still has the host:
// nil means start it. Without an answer it starts too, since nobody else can have this ticket, and
// the host checks its own room.
//
// spend is for a cloud host whose month the manager counts. The manager checks its cap and jobs at
// once and counts the job, so there only its yes starts one.
func (a *App) confirmStart(ctx context.Context, t *ticketRun, pub jobID, host *fleetHost, throwaway bool, spend *controller.SpendReport) *turnAwayInfo {
	if t == nil {
		if spend != nil {
			return notCounted(errors.New("its queue didn't take the run"))
		}
		return nil
	}
	lost := &turnAwayInfo{msg: "its turn passed before it could start; nothing started", lost: true}
	if a.notifiedBy(t.job) == "cancel" {
		return lost
	}
	_, err := t.client.StartTicket(ctx, t.job, t.host, spend)
	if ctx.Err() == nil && apiStatus(err) == http.StatusConflict {
		return lost
	}
	if spend != nil {
		if no := notCounted(err); no != nil {
			return no
		}
	}
	t.stop()
	t.started = pub.ID
	writeFile(a.statePath(pub.ID, ".ticket"), []byte(t.job))
	if a.isTicket(t.job) {
		writeJSON(a.statePath(t.job, ".starting"), startingJob{Job: pub.ID, Host: host, New: throwaway})
	}
	return nil
}

// unstart takes back confirmStart's files for a job its host turned away after all.
func (a *App) unstart(t *ticketRun) {
	if t.started != "" {
		os.Remove(a.statePath(t.started, ".ticket"))
		os.Remove(a.statePath(t.job, ".starting"))
		t.started = ""
	}
}

// release is what the manager is told of a host that didn't take the run.
func (f *fleetRefusal) release(host string) controller.TicketRelease {
	r := controller.TicketRelease{Host: host, Why: f.pick.Why}
	switch {
	case f.setupErr != nil: // it would fail there again
		r.Why, r.Unfit = "setup", true
	case f.pick.Unfit:
		r.Why, r.Unfit = controller.WhyUnfit, true
	case r.Why != "" || len(f.candidates) == 0:
	case f.candidates[0].Host.off != "":
		r.Why = controller.WhyOff
	case !f.candidates[0].Reachable || f.candidates[0].Error != "" || f.candidates[0].broken:
		r.Why = controller.WhyOffline
	case strings.HasPrefix(f.candidates[0].Unavailable, "cloud paused"):
		r.Why, r.RetrySec = controller.WhyPaused, int(capRetry/time.Second)
	case strings.Contains(f.pick.Reason, "monthly cap") || f.candidates[0].startRefusal != nil && f.candidates[0].startRefusal.capped:
		r.Why, r.RetrySec = controller.WhyCap, int(capRetry/time.Second)
	}
	if r.Why == "" {
		r.Why = controller.WhyBusy
	}
	return r
}

// waitInLine keeps what the run's start needs, and gives its place. A run that already waited
// just stays.
func (a *App) waitInLine(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, prepared *fleetRun, ans controller.TicketAnswer) (JobResult, error) {
	job := prepared.ticket.job
	r := JobResult{Job: job, Box: prepared.repo.Name, State: stateQueued, Code: exitPaused, Position: ans.Position, Why: ans.Why}
	if a.isTicket(job) {
		return r, nil
	}
	if err := a.snapshotRun(ctx, prepared); err != nil {
		if o.trace != nil {
			o.trace.setup.FailPhase = "snapshot"
		}
		return JobResult{Code: 1}, err
	}
	if o.trace != nil {
		o.trace.setup.SnapshotMs = prepared.snap.took.Milliseconds()
		o.trace.setup.BoxMode = "queued"
		o.trace.setup.Why = ans.Why
		if st, err := os.Stat(prepared.snap.bundle); err == nil {
			o.trace.setup.BundleBytes = st.Size()
		}
	}
	if len(targets) == 1 {
		if r, sent, err := a.waitOnHost(ctx, o, sz, targets[0], prepared); sent {
			return r, err
		}
	}
	r.Source = prepared.snap.source
	plan := queuePlan{Opts: o, Repo: prepared.repo, Info: prepared.info, Commit: prepared.snap.commit, Base: prepared.snap.base, Source: prepared.snap.source, AttemptID: o.attemptID}
	err := os.MkdirAll(a.StateDir, 0o755)
	if err == nil {
		err = writeJSON(a.statePath(job, ".plan"), plan)
	}
	if err == nil {
		err = writeFile(a.statePath(job, ".ticket"), []byte(job))
	}
	if err != nil {
		return JobResult{Code: 1}, fmt.Errorf("keeping the run while it waits: %w", err)
	}
	if o.trace != nil {
		o.trace.markSetupDone(time.Now())
	}
	where := "in the fleet's queue"
	if ans.Position > 0 {
		where = place(ans.Position) + " " + where
	}
	fmt.Fprintf(a.Err, "box: queued job %s, %s (%s); its code stays here until a host has room\n", job, where, waitText(ans.Why))
	return r, nil
}

// waitOnHost has the run wait in the queue of h, the only host it may use, so it starts there
// though this computer sleeps (#850). Its ticket goes along, and h's boxd asks for its turn from
// then on. sent is false when h can't have it, and the run then waits here.
func (a *App) waitOnHost(ctx context.Context, o RunOpts, sz mode.Size, h fleetHost, prepared *fleetRun) (r JobResult, sent bool, err error) {
	if h.Kind != "" || h.overflow() {
		return r, false, nil
	}
	hostApp := a.jobHostApp(h)
	stateCtx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
	st, ok := hostApp.readFleetBoxdState(stateCtx, h.DashboardURL)
	cancel()
	if !ok || !st.QueueTicket {
		return r, false, nil
	}
	cand := a.probeFleetCandidates(ctx, []fleetHost{h}, fleetPickRequest(o, sz, prepared.repo), prepared.info.Repo)[0]
	if !cand.BoxdAvailable {
		return r, false, nil
	}
	why := ""
	if cand.Mode == string(mode.MyPC) {
		why = refusedMyPC
	}
	q := fleetQueueRun(o, *prepared, prepared.repo.Name, sz, &h, cand, why)
	q.ticket = prepared.ticket.job
	prepared.ticket.renew(ctx) // a large snapshot can take minutes to send
	r, msg, failure := hostApp.enqueue(ctx, q)
	prepared.ticket.stop()
	switch {
	case msg == "":
		return r, true, nil
	case failure == queueRejected:
		return r, false, nil
	case failure == queueInvalid:
		return JobResult{Host: h.Name, Code: 1}, true, fmt.Errorf("%s: %s", h.Name, msg)
	}
	return JobResult{Host: h.Name, Code: 1}, true, fmt.Errorf("%s: queue submission could not be confirmed: %s. Check box jobs for the job before retrying", h.Name, msg)
}

// isTicket says whether job is a run that waits, or waited, in the fleet's queue.
func (a *App) isTicket(job string) bool {
	return a.StateDir != "" && a.ticketOf(job) == job
}

func (a *App) ticketOf(job string) string {
	b, _ := os.ReadFile(a.statePath(job, ".ticket"))
	return strings.TrimSpace(string(b))
}

// endTicket tells the manager that job ended, so that its agent's next run gets its turn and a
// cloud host's room is known free. It only makes that sooner: the ticket ends by itself at the
// job's time limit.
func (a *App) endTicket(job string) {
	if a.StateDir == "" {
		return
	}
	if t := a.ticketOf(job); t != "" && t != job && os.Remove(a.statePath(job, ".ticket")) == nil {
		a.dropTicket(context.Background(), t)
	}
}

// dropTicket takes a ticket off the manager's queue, whatever ends ctx. The answer's State is
// where it stood.
func (a *App) dropTicket(ctx context.Context, job string) (controller.TicketAnswer, error) {
	client, err := a.configuredControllerClient()
	if err != nil || client == nil {
		return controller.TicketAnswer{}, errors.Join(err, errors.New("no fleet manager is set up here"))
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return client.DropTicket(ctx, job)
}

// leaveLine forgets what a waiting run's start needed.
func (a *App) leaveLine(job string) {
	for _, ext := range []string{".plan", ".waiting", ".starting"} {
		os.Remove(a.statePath(job, ext))
	}
}

var errUnasked = errors.New("another of this device's runs is asking")

// lineAnswers is queue.answers.
type lineAnswers struct {
	At      time.Time                 `json:"at"`
	Tickets []controller.TicketAnswer `json:"tickets"`
}

// askTicket is where job stands, from the last check any run here made or, when that is
// ticketPoll old, from a new one for all of them.
func (a *App) askTicket(ctx context.Context, job string) (controller.TicketAnswer, error) {
	path := filepath.Join(a.StateDir, answersFile)
	writeFile(a.statePath(job, ".waiting"), []byte(a.Now().UTC().Format(time.RFC3339)))
	saved := func() (ans controller.TicketAnswer, ok bool) {
		var last lineAnswers
		if readJSON(path, &last) != nil || a.Now().Sub(last.At) >= a.watchWait(ticketPoll) {
			return ans, false
		}
		i := slices.IndexFunc(last.Tickets, func(t controller.TicketAnswer) bool { return t.Job == job })
		if i < 0 {
			return ans, false
		}
		return last.Tickets[i], true
	}
	if ans, ok := saved(); ok {
		return ans, nil
	}
	token, err := a.acquireLease(ctx, "queue", ".check", ticketPoll)
	if err != nil {
		return controller.TicketAnswer{}, errUnasked
	}
	defer a.releaseLease("queue", ".check", token)
	if ans, ok := saved(); ok {
		return ans, nil
	}
	client, err := a.configuredControllerClient()
	if err != nil || client == nil {
		return controller.TicketAnswer{}, errors.Join(err, errors.New("no fleet manager is set up here"))
	}
	jobs := []string{job}
	ents, _ := os.ReadDir(a.StateDir)
	for _, e := range ents {
		other, ok := strings.CutSuffix(e.Name(), ".waiting")
		if !ok || other == job || len(jobs) == 100 {
			continue
		}
		b, _ := os.ReadFile(a.statePath(other, ".waiting"))
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err == nil && a.Now().Sub(at) < ticketFresh {
			jobs = append(jobs, other)
		}
	}
	answers, err := client.CheckTickets(ctx, jobs)
	if err != nil || len(answers) == 0 {
		return controller.TicketAnswer{}, errors.Join(err, errors.New("no answer"))
	}
	if b, err := json.Marshal(lineAnswers{At: a.Now().UTC(), Tickets: answers}); err == nil {
		writeFile(path, b)
	}
	return answers[0], nil
}

// waitTicket follows a run through the fleet's queue, and starts it on its turn if this follower is
// the one that does. ok is false when it started (out.moved is its job), was cancelled under a
// watcher, or ctx ended.
func (a *App) waitTicket(ctx context.Context, rec jobRecord, id jobID, watching bool) (out queueOutcome, ok bool) {
	job := rec.Job
	joined := jobStart(id.Bare)
	out.source = rec.Source
	dropped := func(why string) (queueOutcome, bool) {
		a.leaveLine(job)
		out.end = &jobEnd{Code: exitPaused, Lost: true, Dropped: true, Tail: why, Took: int64(a.Now().Sub(joined) / time.Second), Source: rec.Source}
		return out, true
	}
	for ctx.Err() == nil {
		if out.moved, _ = a.startedAs(job); out.moved != "" {
			return out, false
		}
		if who := a.notifiedBy(job); who != "" && (watching || who == "cancel") {
			a.leaveLine(job)
			out.cancelled = !watching
			return out, !watching
		}
		if a.leaseHeld(job, ".moving") {
			a.sleep(ctx, time.Second)
			continue
		}
		ans, err := a.askTicket(ctx, job)
		waited := a.Now().Sub(joined)
		switch {
		case err != nil:
			if waited > dash.QueueMaxAge+time.Hour {
				return dropped("")
			}
		case ans.State == controller.TicketReserved && a.starts(job, watching):
			end := a.startTurn(ctx, rec, id, ans)
			if end != nil {
				return dropped(end.Error())
			}
			os.Remove(filepath.Join(a.StateDir, answersFile)) // it is from before the start
			if a.movedTo(job) != "" {
				continue
			}
		case ans.State == controller.TicketStarted:
			if a.leaseHeld(job, ".moving") {
				continue
			}
			next, err := a.startedAs(job)
			if err != nil {
				return dropped(err.Error())
			}
			if next == "" {
				return dropped("box was stopped as it started; box jobs lists it if it runs")
			}
			continue
		case ans.State == controller.TicketGone:
			switch {
			case a.movedTo(job) != "" || a.notifiedBy(job) == "cancel" || a.leaseHeld(job, ".moving"):
				continue
			case waited >= dash.QueueMaxAge:
				return dropped("")
			}
			return dropped("it was taken off the fleet's queue")
		case ans.State == controller.TicketWaiting:
			if rec.Thread != "" && waited >= dash.QueueNudge {
				a.tellOnce(ctx, rec, ".nudged", nudgeMessage(rec, waited, ans.Why))
			}
		}
		a.sleep(ctx, ticketPoll)
	}
	return out, false
}

// starts says whether this follower is the one that starts job: its watcher, or without a live one
// the box run or box job that waits for it.
func (a *App) starts(job string, watching bool) bool {
	if watching {
		return true
	}
	rec, err := a.readWatchRecord(job)
	return err == nil && (rec.Thread == "" || !a.leaseHeld(job, ".watch"))
}

// startTurn starts a waiting run on the host it was given. It either has moved to its job, still
// waits because no host took it, or can never start, which the error says.
func (a *App) startTurn(ctx context.Context, rec jobRecord, id jobID, ans controller.TicketAnswer) error {
	home := a
	if a.home != nil {
		home = a.home
	}
	h := *home
	h.Out, h.Err = io.Discard, io.Discard
	h.Warn = func(string) {}
	h.KeepEnded = endedKeep // the agent reads the job's log and files after it ends
	h.NoReattach = true
	home = &h

	lease, err := home.acquireLease(ctx, rec.Job, ".moving", startLease)
	if err != nil {
		return nil // another follower starts it
	}
	defer home.releaseLease(rec.Job, ".moving", lease)
	// Another follower may have started or cancelled it since this one asked, or been cut off as it
	// started it; the next look at it says which.
	if home.movedTo(rec.Job) != "" || home.notifiedBy(rec.Job) == "cancel" || home.exists(rec.Job, ".starting") {
		return nil
	}
	// Stopping the follower doesn't stop a start: half of one would leave a box with no job.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startLease)
	defer cancel()

	gone := func(err error) error {
		home.dropTicket(ctx, rec.Job)
		return err
	}
	var plan queuePlan
	if err := readJSON(home.statePath(rec.Job, ".plan"), &plan); err != nil {
		return gone(fmt.Errorf("its run can't be read back: %w", err))
	}
	o := plan.Opts
	sz, err := lookupSize(o.Size)
	if err != nil {
		return gone(err)
	}
	configured, err := home.configuredHosts()
	if err != nil {
		return gone(err)
	}
	targets, _, err := home.runTargets(o, configured)
	if err != nil {
		return gone(err)
	}
	list, _ := home.startFleetOrder(ctx)()
	if targets, err = o.applyList(list, targets); err != nil {
		if list.unread {
			return nil // it can answer the next time
		}
		return gone(err)
	}
	client, err := home.configuredControllerClient()
	if err != nil || client == nil {
		return nil // hosts of the fleet can come back
	}
	_, ref, _ := strings.Cut(id.Bare, ".")
	run := fleetRun{repo: plan.Repo, info: plan.Info, ref: ref, ticket: &ticketRun{client: client, job: rec.Job}}
	run.info.envKey = envKey(o.Env)
	if run.snap, err = plan.bundle(ctx, home.R, ref); err != nil {
		return gone(fmt.Errorf("its snapshot can't be read from %s any more: %w", plan.Repo.Top, err))
	}
	defer os.RemoveAll(filepath.Dir(run.snap.bundle))

	o.Queue, o.Wait = true, time.Second
	attemptID := plan.AttemptID
	if attemptID == "" {
		attemptID = rec.AttemptID
	}
	var trace *runTrace
	if attemptID != "" {
		trace = newRunTrace(attemptID, time.Now())
		trace.setup.QueuedStart = true
		trace.setup.Repo = plan.Repo.Name
		trace.setup.Size, trace.setup.GPU = sz.Name, sz.GPU
		trace.setup.Kind = dash.Classify(displayCommand(o.Cmd), sz.GPU)
		o.attemptID = attemptID
		o.trace = trace
	}
	r, err := home.runTicket(ctx, o, sz, targets, &run, ans)
	switch {
	case run.ticket.started != "":
		st := startingJob{Job: run.ticket.started, Host: r.fleetHost, New: r.throwaway}
		readJSON(home.statePath(rec.Job, ".starting"), &st) // the same, whatever the run came to
		if trace != nil {
			trace.job = st.Job
			startedRes := r
			startedRes.Job = st.Job
			if st.Host != nil {
				startedRes.fleetHost = st.Host
				startedRes.Host = st.Host.Name
			}
			home.finishRunTrace(trace, o, startedRes, nil)
		}
		if err := home.recordStart(rec.Job, st, r.Source); err != nil {
			return fmt.Errorf("it started as job %s, and following it failed: %w", st.Job, err)
		}
		return nil
	case err == nil && r.State == stateQueued:
		return nil
	case err == nil:
		err = errors.New("no host can take it")
	}
	return fmt.Errorf("it couldn't start: %w", err)
}

// recordStart writes the started job's record, for the same thread, and points the waiting run's
// at it.
func (a *App) recordStart(ticket string, st startingJob, source *dash.SourceRevision) error {
	rec, err := a.readWatchRecord(ticket)
	if err != nil {
		return err
	}
	next := rec
	next.Moved = "" // set when another process records this start too
	next.Job, next.MovedFrom, next.Host, next.Queued, next.New = st.Job, ticket, st.Host, false, st.New
	if source != nil {
		next.Source = source
	}
	if err := writeJSON(a.statePath(st.Job, ".json"), next); err != nil {
		return err
	}
	if b, err := os.ReadFile(a.statePath(ticket, ".superseded")); err == nil { // a later run of the command tells its end
		writeFile(a.statePath(st.Job, ".superseded"), b)
	}
	rec.Moved = st.Job
	if err := writeJSON(a.statePath(ticket, ".json"), rec); err != nil {
		return err
	}
	a.markNotified(ticket, "moved")
	a.leaveLine(ticket)
	return nil
}

// bundle is the plan's snapshot again, bundled as ref.
func (plan queuePlan) bundle(ctx context.Context, r Runner, ref string) (worktreeSnapshot, error) {
	tmp, err := os.MkdirTemp("", "box-")
	if err != nil {
		return worktreeSnapshot{}, err
	}
	bundle, err := bundleCommit(ctx, r, plan.Repo.Top, tmp, ref, plan.Commit)
	if err != nil {
		os.RemoveAll(tmp)
		return worktreeSnapshot{}, err
	}
	return worktreeSnapshot{bundle: bundle, top: plan.Repo.Top, id: ref, commit: plan.Commit, base: plan.Base, source: plan.Source}, nil
}

// movedTo is the job that a waiting run became when it started, or "".
func (a *App) movedTo(job string) string {
	if a.StateDir == "" {
		return ""
	}
	rec, err := a.readWatchRecord(job)
	if err != nil {
		return ""
	}
	return rec.Moved
}

// startedAs is movedTo, and first finishes the record of a start that was cut off between
// confirmStart and recordStart.
func (a *App) startedAs(job string) (string, error) {
	var st startingJob
	if a.StateDir == "" || a.movedTo(job) != "" || a.leaseHeld(job, ".moving") || readJSON(a.statePath(job, ".starting"), &st) != nil {
		return a.movedTo(job), nil
	}
	if err := a.recordStart(job, st, nil); err != nil {
		return "", fmt.Errorf("it started as job %s, and following it failed: %w", st.Job, err)
	}
	return st.Job, nil
}

// awaitStart waits while another process starts job: until then nothing has it.
func (a *App) awaitStart(ctx context.Context, job string) {
	for a.StateDir != "" && a.leaseHeld(job, ".moving") && a.sleep(ctx, time.Second) {
	}
}

// attached says whether the box_run call that started job is still open to give its end. The call
// of a run that waited holds the lease of the ID it started with.
func (a *App) attached(job string) bool {
	if a.leaseHeld(job, ".attached") {
		return true
	}
	rec, err := a.readWatchRecord(job)
	return err == nil && rec.MovedFrom != "" && a.leaseHeld(rec.MovedFrom, ".attached")
}

// ticketPlace is where a waiting run stands, from the fleet's own list: reading it, unlike a
// follower's check, takes no turn.
func (a *App) ticketPlace(ctx context.Context, job string) (t dash.Ticket, found bool, err error) {
	f, _, err := a.managerFleet(ctx)
	if err != nil {
		return t, false, err
	}
	i := slices.IndexFunc(f.Queue, func(t dash.Ticket) bool { return t.Job == job })
	if i < 0 {
		return t, false, nil
	}
	return f.Queue[i], true, nil
}

// cancelTicket takes a run off the fleet's queue. started is the job to cancel instead when it has
// started. With no answer from the manager it is cancelled all the same: only this device starts
// it, and the ticket is dropped when it is a day old.
func (a *App) cancelTicket(ctx context.Context, job string) (started string) {
	if ans, err := a.dropTicket(ctx, job); err != nil || ans.State == controller.TicketStarted || a.exists(job, ".starting") {
		a.awaitStart(ctx, job)
	}
	if next, _ := a.startedAs(job); next != "" {
		return next
	}
	a.markNotified(job, "cancel")
	a.leaveLine(job)
	return ""
}

// ticketEnd is why a run of the fleet's queue has no job to show.
func (a *App) ticketEnd(ctx context.Context, job string) error {
	var end jobEnd
	switch {
	case readJSON(a.statePath(job, ".ended"), &end) == nil:
		return fmt.Errorf("job %s left the queue without running: %s", job, droppedWhy(end))
	case a.notifiedBy(job) == "cancel":
		return fmt.Errorf("job %s was cancelled before it started", job)
	}
	if _, _, err := a.ticketPlace(ctx, job); err != nil {
		return fmt.Errorf("job %s hadn't started when last seen here, and the fleet manager doesn't answer: %w", job, err)
	}
	return fmt.Errorf("job %s hasn't started; ask again in a moment", job)
}

// front moves a waiting run to the front of the fleet's queue. It takes the host token, which
// agents don't hold.
func (a *App) front(ctx context.Context, job string) error {
	client, err := a.hostTokenClient()
	if err != nil {
		return err
	}
	if client == nil {
		return errors.New(hostTokenMissing)
	}
	if l, err := a.lookupJob(job); err == nil && l.id.hostTag != "" && l.cloud == nil { // it may wait on its host
		if j, found, err := l.app.queuedJob(ctx, l.id.Bare); err == nil && found && j.Ticket != "" {
			job = j.Ticket
		}
	}
	ans, err := client.FrontTicket(ctx, job, notesBy)
	if apiStatus(err) == http.StatusNotFound {
		return fmt.Errorf("job %s isn't waiting in the fleet's queue; box jobs lists what is", job)
	}
	if err == nil {
		fmt.Fprintf(a.Out, "job %s is %s\n", job, place(ans.Position))
	}
	return err
}
