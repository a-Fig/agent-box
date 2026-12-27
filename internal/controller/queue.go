package controller

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
)

// The fleet's one queue (#844, docs/queue.md). box sends a ticket for each run before it starts
// it, and keeps the code on its own computer. The manager picks which ticket goes next and to
// which host, reserves that host for it, and box then starts the run there itself. The Worker
// (controller/src/queue.js) does the same; both are tested against
// docs/protocol/controller-v1/queue-scenario.json.
//
// Nothing runs between requests: each one that asks for a place works the whole line out again.
// The host's own check at launch settles what the manager can't see, and box then hands the
// ticket back.
const (
	// TicketTTL is how long a reservation lasts unless box asks again, and how long after its
	// computer last asked a ticket still takes turns: one asleep misses its turn and keeps its place.
	TicketTTL = 60 * time.Second

	maxTickets       = 200
	maxTicketHosts   = 16
	maxCheckJobs     = 100
	maxTicketBytes   = 8192
	maxCheckBytes    = 32768
	defaultRetry     = 2 * time.Minute
	maxRetry         = time.Hour
	startedSlack     = 10 * time.Minute // past its timeout, a started ticket nobody ended is dropped
	bootSettle       = 10 * time.Second // a host's state this long after a start shows the run's box
	boxClockSlack    = 5 * time.Second  // between a host's clock and the manager's
	markLasts        = 5 * time.Second  // a host's state this long after it refused a run is news
	maxTicketAgent   = 100
	maxTicketTimeout = 7 * 24 * 3600
)

// What a ticket's State is.
const (
	TicketWaiting  = "waiting"
	TicketReserved = "reserved" // Host is kept for it until Until
	TicketStarted  = "started"  // box said it started there; it no longer waits
	TicketGone     = "gone"     // the manager has no such ticket
)

// Why a ticket waits, besides dash's Refused causes.
const (
	WhyOff     = "off"     // the owner turned the host off
	WhyPaused  = "paused"  // cloud launches are paused
	WhyCap     = "cap"     // the cloud host's month reached its cap
	WhyBusy    = "busy"    // the cloud host runs all the jobs it may at once
	WhyOffline = "offline" // the host hasn't reported, or box couldn't reach it
	WhyUnfit   = "unfit"   // no host in the ticket can take such a run
	// WhyQueueWait is a run that hasn't waited as long as the owner set for the host (QueueWaitSec).
	WhyQueueWait = "queue-wait"
)

// TicketHost is a host the run may go to: Priority counts unless the tier list names the host.
type TicketHost struct {
	ID       string `json:"id"`
	Priority int    `json:"priority,omitempty"`
	Cloud    bool   `json:"cloud,omitempty"`
	Overflow bool   `json:"overflow,omitempty"` // it sleeps when idle, so silence is no reason to skip it
}

// TicketRequest is POST /v1/queue's body. It carries no code, command or environment.
type TicketRequest struct {
	Job  string `json:"job"` // <repo's box>.<id>, the same ID on every host
	Size string `json:"size"`
	// SizeSet is whether the run asked for Size, so the repo's own box of another size won't do.
	SizeSet    bool `json:"sizeSet,omitempty"`
	GPU        bool `json:"gpu,omitempty"`
	Reuse      bool `json:"reuse,omitempty"` // it may run in the repo's own box, which needs no room
	TimeoutSec int  `json:"timeoutSec,omitempty"`
	// NoWait is a run that can't wait: with no host for it now, the ticket isn't kept.
	NoWait bool         `json:"noWait,omitempty"`
	Agent  dash.Agent   `json:"agent"`
	Hosts  []TicketHost `json:"hosts"`
}

// TicketAnswer is where a ticket stands. Position counts from 1 among those that take turns now.
type TicketAnswer struct {
	Job      string     `json:"job"`
	State    string     `json:"state"`
	Host     string     `json:"host,omitempty"`
	Until    *time.Time `json:"until,omitempty"`
	Position int        `json:"position,omitempty"`
	Why      string     `json:"why,omitempty"`
	At       *time.Time `json:"at,omitempty"` // when it joined the line
}

// TicketAnswers is POST /v1/queue/check's reply, one for each job asked about, in that order.
type TicketAnswers struct {
	Tickets []TicketAnswer `json:"tickets"`
}

// TicketRelease is POST /v1/queue/{job}/release's body: Host didn't take the run, because of Why.
type TicketRelease struct {
	Host string `json:"host"`
	Why  string `json:"why"`
	// Unfit is a run Host can never take: it leaves the ticket's hosts. Otherwise no ticket is sent
	// there for RetrySec, two minutes if 0, unless the host reports or a run there ends first.
	Unfit    bool `json:"unfit,omitempty"`
	RetrySec int  `json:"retrySec,omitempty"`
}

// ticket is a TicketRequest and where it stands, as QueueFile and the Worker's table keep it.
type ticket struct {
	TicketRequest
	At    time.Time  `json:"at"`
	State string     `json:"state"`
	Host  string     `json:"host,omitempty"`
	Since *time.Time `json:"since,omitempty"` // when it was reserved
	Until *time.Time `json:"until,omitempty"` // when the reservation ends, or a started one is dropped
	// StartedAt is when box confirmed the start.
	StartedAt *time.Time `json:"startedAt,omitempty"`
	Front     *time.Time `json:"front,omitempty"` // when the owner moved it to the front
	FrontBy   string     `json:"frontBy,omitempty"`
	// NoReuse is the hosts that refused it although the repo's own box is there: a new one's room counts.
	NoReuse []string `json:"noReuse,omitempty"`
	// Passed is how many CPUs of smaller runs have passed this ticket while it waited for room on
	// each user-managed host (#847). Once a host's count reaches the ticket's own CPUs, it holds
	// that host's next room.
	Passed map[string]int `json:"passed,omitempty"`
	// PassedJobs and PassedCPU record the waiting tickets credited when this reservation was made,
	// so a release, cancel or expiry undoes the credit; /start commits and clears them.
	PassedJobs []string `json:"passedJobs,omitempty"`
	PassedCPU  int      `json:"passedCPU,omitempty"`
	// Spend is what the run costs, once it started on a cloud host (#874).
	Spend *ticketCost `json:"spend,omitempty"`
}

func (t *ticket) repo() string { return t.Job[:strings.IndexByte(t.Job, '.')] }

// session is who takes turns: the agent's session, else its computer.
func (t *ticket) session() string {
	if t.Agent.Session != "" {
		return t.Agent.Session
	}
	return "@" + t.Agent.Host
}

func (t *ticket) wait() {
	t.State, t.Host, t.Since, t.Until, t.StartedAt, t.Spend = TicketWaiting, "", nil, nil, nil, nil
}

// hostMark is a host that refused a run: no other is sent there until until, and for defaultRetry
// after that only one at a time where the manager can't see the room, so that the first in line
// gets it.
type hostMark struct {
	at, until time.Time
	why       string
	from      int // the least sizeRank it turns away: 0 is every run
}

// sizeRank is a size's place among box's sizes, smallest first, or -1 for one this manager doesn't
// know.
func sizeRank(size string) int {
	return slices.Index([]string{"mini", "small", "medium", "large"}, size)
}

// covers is whether the refusal says anything of t: one for room on an overflow host leaves out the
// smaller runs (#910).
func (m hostMark) covers(t *ticket) bool {
	r := sizeRank(t.Size)
	return r < 0 || r >= m.from
}

// hostRoom is what the scheduler needs of a host's last state.
type hostRoom struct {
	seen       time.Time
	mode       string
	free, most *dash.Space // nil from a boxd that doesn't report them: box finds out
	sizes      map[string]dash.SizeSpec
	boxes      []dash.Box
	holding    bool // the host's own queue gives its next room to a job of its own
}

func roomOf(st dash.State, seen time.Time) hostRoom {
	r := hostRoom{seen: seen, boxes: st.Boxes, sizes: map[string]dash.SizeSpec{}}
	if len(st.Machines) > 0 {
		m := st.Machines[0]
		r.mode, r.free, r.most = m.Mode, m.Free, m.MostFree
		for _, s := range m.Config.Sizes {
			r.sizes[s.Name] = s
		}
	}
	r.holding = slices.ContainsFunc(st.Jobs, func(j dash.Job) bool { return j.State == dash.JobQueued && j.Holding })
	return r
}

// need is what a new box for t takes on this host.
func (r hostRoom) need(t *ticket) (dash.Space, bool) {
	s, ok := r.sizes[t.Size]
	n := dash.Space{CPU: s.CPUs, Memory: s.Memory, Instances: 1, Disk: s.Disk}
	if t.GPU || s.GPU {
		n.GPU = 1
	}
	return n, ok
}

func plus(a, b dash.Space) dash.Space {
	return dash.Space{CPU: a.CPU + b.CPU, Memory: a.Memory + b.Memory, Instances: a.Instances + b.Instances, Disk: a.Disk + b.Disk, GPU: a.GPU + b.GPU}
}

// fits is whether taken fits in s, where a negative figure is no limit.
func fits(s, taken dash.Space) bool {
	in := func(have, want int64) bool { return have < 0 || want <= have }
	return in(int64(s.CPU), int64(taken.CPU)) && in(s.Memory, taken.Memory) && in(int64(s.Instances), int64(taken.Instances)) &&
		in(s.Disk, taken.Disk) && in(int64(s.GPU), int64(taken.GPU))
}

// ownBox is the repo's own box on this host, when t can run in it.
func (r hostRoom) ownBox(t *ticket, host string) (dash.Box, bool) {
	for _, b := range r.boxes {
		if t.Reuse && !slices.Contains(t.NoReuse, host) && b.Name == t.repo() && !b.Throwaway && (!t.SizeSet || b.Size == t.Size) {
			return b, true
		}
	}
	return dash.Box{}, false
}

// smaller reports whether a takes strictly less CPU or memory than b, and no more of either.
func smaller(a, b dash.Space) bool {
	return a.CPU > 0 && a.CPU <= b.CPU && a.Memory <= b.Memory && (a.CPU < b.CPU || a.Memory < b.Memory)
}

// line is one working out of the queue: what each waiting ticket gets now.
type line struct {
	now     time.Time
	tickets []*ticket // in the order they joined
	live    func(*ticket) bool
	prio    map[string]int
	off     map[string]HostOff
	limits  map[string]HostLimits
	paused  bool
	rooms   map[string]hostRoom
	marks   map[string]hostMark
	refuses func(id string) string // why a cloud host takes no new job (#874)

	leased  map[string]dash.Space
	held    map[string]bool
	sent    map[string]bool // by markKey: a run is on its way there
	vPassed map[*ticket]map[string]int
}

// place is a waiting ticket's turn: the host it gets now, or why it gets none.
type place struct {
	t         *ticket
	host      string
	why       string
	passed    []*ticket // waiting tickets on host this new-box placement passed
	passedCPU int
}

// lease counts a run whose box the host's last state doesn't show yet: one reserved, or started
// just before.
func (l *line) lease(t *ticket, used map[string]bool) {
	r, ok := l.rooms[t.Host]
	if !ok {
		return
	}
	if _, own := r.ownBox(t, t.Host); own {
		return
	}
	if t.StartedAt != nil && !r.seen.Before(t.StartedAt.Add(bootSettle)) {
		return
	}
	for _, b := range r.boxes {
		if key := t.Host + "/" + b.Name; !used[key] && (b.Name == t.repo() || strings.HasPrefix(b.Name, t.repo()+"-")) &&
			t.Since != nil && !b.CreatedAt.Before(t.Since.Add(-boxClockSlack)) {
			used[key] = true
			return
		}
	}
	n, _ := r.need(t)
	l.leased[t.Host] = plus(l.leased[t.Host], n)
}

func markKey(host string, gpu bool) string {
	if gpu {
		return host + "/gpu"
	}
	return host
}

// try is why host can't take t now, or "" when it can. mayHold is whether only room is missing
// there, and enough of it comes free by itself. A host t hasn't waited long enough for holds no room
// for it either.
func (l *line) try(t *ticket, h TicketHost) (why string, mayHold bool) {
	why, mayHold = l.check(t, h)
	if (why == "" || mayHold) && l.now.Before(t.At.Add(l.queueWait(t, h))) {
		return cmp.Or(why, WhyQueueWait), false
	}
	return why, mayHold
}

// queueWait is how long t waits in line before h may take it: what the owner set for h, less the
// least set for any host that can run t, so a run never waits for a host that isn't coming. One that
// is only full counts as able to run it. A run that can't wait goes at once.
func (l *line) queueWait(t *ticket, h TicketHost) time.Duration {
	set := func(h TicketHost) int {
		if s := l.limits[h.ID].QueueWaitSec; s != nil {
			return *s
		}
		return 0
	}
	own := set(h)
	if own == 0 || t.NoWait {
		return 0
	}
	least := own
	for _, o := range t.Hosts {
		if set(o) < least && l.canRun(t, o) {
			least = set(o)
		}
	}
	return time.Duration(own-least) * time.Second
}

// canRun is whether h could run t now or once other runs there end.
func (l *line) canRun(t *ticket, h TicketHost) bool {
	switch why, _ := l.check(t, h); why {
	case WhyOff, WhyPaused, WhyCap, WhyOffline, dash.RefusedMyPC:
		return false
	}
	r, known := l.rooms[h.ID]
	if h.Cloud || !known || r.most == nil {
		return true
	}
	if _, own := r.ownBox(t, h.ID); own {
		return true
	}
	n, ok := r.need(t)
	return !ok || fits(*r.most, n)
}

// check is try before the queue wait.
func (l *line) check(t *ticket, h TicketHost) (why string, mayHold bool) {
	if _, off := l.off[h.ID]; off {
		return WhyOff, false
	}
	if h.Cloud && l.paused {
		return WhyPaused, false
	}
	if h.Cloud {
		if why := l.refuses(h.ID); why != "" {
			return why, false
		}
	}
	m, marked := l.marks[markKey(h.ID, t.GPU)]
	marked = marked && m.covers(t)
	if marked && l.now.Before(m.until) {
		return m.why, false
	}
	r, known := l.rooms[h.ID]
	stale := l.now.Sub(r.seen) > StaleAfter
	switch {
	case h.Cloud, !known, stale && h.Overflow:
		if marked && l.now.Sub(m.until) < defaultRetry && l.sent[markKey(h.ID, t.GPU)] {
			return m.why, false
		}
		return "", false // box asks the host itself, and hands the ticket back if it can't
	case stale:
		return WhyOffline, false
	case r.mode == dash.ModeMyPC:
		return dash.RefusedMyPC, false
	}
	if b, ok := r.ownBox(t, h.ID); ok {
		if b.State == dash.BoxFrozen {
			return dash.RefusedMyPC, false
		}
		return "", false
	}
	n, ok := r.need(t)
	if r.free == nil || !ok {
		if l.held[h.ID] || r.holding {
			return dash.RefusedFull, false
		}
		return "", false
	}
	after := plus(l.leased[h.ID], n)
	if n.GPU > 0 && r.free.GPU >= 0 && after.GPU > r.free.GPU {
		return dash.RefusedGPUBusy, false
	}
	if l.held[h.ID] || r.holding || !fits(*r.free, after) {
		// A GPU run beside another GPU box may wait hours for it, so it holds nothing (#745).
		gpuTaken := n.GPU > 0 && slices.ContainsFunc(r.boxes, func(b dash.Box) bool { return b.GPU && b.State != dash.BoxStopped })
		return dash.RefusedFull, !gpuTaken && r.most != nil && fits(*r.most, n)
	}
	return "", false
}

// hosts is t's hosts, best first.
func (l *line) hosts(t *ticket) []TicketHost {
	hs := slices.Clone(t.Hosts)
	for i := range hs {
		if p, ok := l.prio[hs[i].ID]; ok {
			hs[i].Priority = p
		}
	}
	slices.SortStableFunc(hs, func(a, b TicketHost) int { return b.Priority - a.Priority })
	return hs
}

// passedOn is how many CPUs of smaller runs have passed t on host, including placements earlier
// in this plan.
func (l *line) passedOn(t *ticket, host string) int {
	return t.Passed[host] + l.vPassed[t][host]
}

// earnedHold reports whether t has reached its 1x-CPU pass budget on user-managed host h and
// room alone can start it there (or it already fits for a new box).
func (l *line) earnedHold(t *ticket, h TicketHost) bool {
	if h.Cloud || l.passedOn(t, h.ID) == 0 {
		return false
	}
	r, ok := l.rooms[h.ID]
	if !ok {
		return false
	}
	if _, own := r.ownBox(t, h.ID); own {
		return false
	}
	n, ok := r.need(t)
	if !ok || n.CPU <= 0 || l.passedOn(t, h.ID) < n.CPU {
		return false
	}
	why, mayHold := l.try(t, h)
	return why == "" || (why == dash.RefusedFull && mayHold)
}

// plan gives the waiting tickets their turns, in order: those the owner moved to the front, the
// last moved first, then those that have been passed by at least their own CPUs on a user-managed
// host, then the oldest of the session with the fewest runs. One of the first two kinds that finds
// no room holds the next room of its best eligible user-managed host: no other run gets a new box
// there.
func (l *line) plan() []place {
	l.leased, l.held, l.sent = map[string]dash.Space{}, map[string]bool{}, map[string]bool{}
	l.vPassed = map[*ticket]map[string]int{}
	holdingTickets := map[*ticket]bool{}
	joinIdx := make(map[*ticket]int, len(l.tickets))
	running, used := map[string]int{}, map[string]bool{}
	var wait []*ticket
	for i, t := range l.tickets {
		joinIdx[t] = i
		switch {
		case t.State != TicketWaiting:
			running[t.session()]++
			l.lease(t, used)
			if t.State == TicketReserved {
				l.sent[markKey(t.Host, t.GPU)] = true
			}
		case l.live(t):
			wait = append(wait, t)
		}
	}
	var out []place
	var unplaced []*ticket
	for len(wait) > 0 {
		best := 0
		for i := range wait {
			if l.before(wait[i], wait[best], running) {
				best = i
			}
		}
		t := wait[best]
		wait = slices.Delete(wait, best, best+1)
		rk := l.rank(t)
		p := place{t: t}
		holds := ""
		for _, h := range l.hosts(t) {
			why, mayHold := l.try(t, h)
			if why == "" {
				p.host, p.why = h.ID, ""
				break
			}
			// A host held back only by its queue wait would take the run, so that wait is the reason.
			if p.why == "" || p.why == WhyOff || why == WhyQueueWait {
				p.why = why
			}
			if mayHold && !l.held[h.ID] && !holdingTickets[t] && holds == "" {
				if rk == 0 {
					holds = h.ID
				} else if rk == 1 {
					if r, ok := l.rooms[h.ID]; ok {
						if n, ok := r.need(t); ok && n.CPU > 0 && l.passedOn(t, h.ID) >= n.CPU {
							holds = h.ID
						}
					}
				}
			}
		}
		if p.host != "" {
			running[t.session()]++
			l.sent[markKey(p.host, t.GPU)] = true
			if r, ok := l.rooms[p.host]; ok {
				if _, own := r.ownBox(t, p.host); !own {
					n, ok := r.need(t)
					l.leased[p.host] = plus(l.leased[p.host], n)
					if ok && n.CPU > 0 {
						// Credit older live waiting tickets (wherever they sort in fair order)
						// that need strictly more and are blocked only by room on p.host, at most
						// one waiting ticket per session so a backlog can't override fairness.
						cands := make([]*ticket, 0, len(unplaced)+len(wait))
						for _, w := range unplaced {
							if joinIdx[w] < joinIdx[t] {
								cands = append(cands, w)
							}
						}
						for _, w := range wait {
							if joinIdx[w] < joinIdx[t] {
								cands = append(cands, w)
							}
						}
						slices.SortFunc(cands, func(a, b *ticket) int { return joinIdx[a] - joinIdx[b] })
						creditedSession := map[string]bool{}
						for _, w := range cands {
							hi := slices.IndexFunc(w.Hosts, func(h TicketHost) bool { return h.ID == p.host && !h.Cloud })
							if hi < 0 {
								continue
							}
							if _, wOwn := r.ownBox(w, p.host); wOwn {
								continue
							}
							wn, wok := r.need(w)
							if !wok || !smaller(n, wn) {
								continue
							}
							wwhy, wMayHold := l.try(w, w.Hosts[hi])
							if wwhy != dash.RefusedFull || !wMayHold {
								continue
							}
							sess := w.session()
							if creditedSession[sess] {
								continue
							}
							creditedSession[sess] = true
							if l.passedOn(w, p.host) >= wn.CPU {
								continue
							}
							p.passed = append(p.passed, w)
							p.passedCPU = n.CPU
							if l.vPassed[w] == nil {
								l.vPassed[w] = map[string]int{}
							}
							l.vPassed[w][p.host] += n.CPU
							if l.passedOn(w, p.host) >= wn.CPU && !l.held[p.host] && !holdingTickets[w] {
								l.held[p.host] = true
								holdingTickets[w] = true
							}
						}
					}
				}
			}
		} else {
			if holds != "" {
				l.held[holds] = true
				holdingTickets[t] = true
			}
			unplaced = append(unplaced, t)
		}
		out = append(out, p)
	}
	return out
}

func (l *line) rank(t *ticket) int {
	if t.Front != nil {
		return 0
	}
	if len(t.Passed) > 0 || len(l.vPassed[t]) > 0 {
		for _, h := range t.Hosts {
			if l.earnedHold(t, h) {
				return 1
			}
		}
	}
	return 2
}

// before is whether a goes before b, which joined the line earlier or is a.
func (l *line) before(a, b *ticket, running map[string]int) bool {
	ra, rb := l.rank(a), l.rank(b)
	switch {
	case ra != rb:
		return ra < rb
	case ra == 0:
		return a.Front.After(*b.Front)
	case ra == 2:
		return running[a.session()] < running[b.session()]
	}
	return false
}

// revertPassedLocked undoes the tentative pass credits recorded when t reserved t.Host.
func (s *MemServer) revertPassedLocked(t *ticket) {
	if t.Host != "" && t.PassedCPU > 0 && len(t.PassedJobs) > 0 {
		for _, job := range t.PassedJobs {
			w := s.ticketLocked(job)
			if w == nil || w.Passed == nil {
				continue
			}
			w.Passed[t.Host] -= t.PassedCPU
			if w.Passed[t.Host] <= 0 {
				delete(w.Passed, t.Host)
				if len(w.Passed) == 0 {
					w.Passed = nil
				}
			}
		}
	}
	t.PassedJobs, t.PassedCPU = nil, 0
}

// The manager's side.

func (s *MemServer) loadQueueLocked(now time.Time) error {
	if !s.queueLoaded {
		var q []*ticket
		if err := readSaved(s.QueueFile, &q); err != nil {
			return err
		}
		s.queue, s.queueLoaded, s.queueSince = q, true, now
		s.asked, s.marks = map[string]time.Time{}, map[string]hostMark{}
	}
	if !s.spendLoaded {
		var spend map[string]*hostSpend
		if err := readSaved(s.SpendFile, &spend); err != nil {
			s.queueLoaded = false
			return err
		}
		s.spend, s.spendLoaded = spend, true
	}
	// Reservations that ran out, started runs nobody ended, and tickets a day old.
	for _, t := range s.queue {
		if t.State == TicketReserved && !now.Before(*t.Until) {
			s.revertPassedLocked(t)
			t.wait()
		}
		// Its laptop went away: the job counts for as long as it could have run.
		if t.State == TicketStarted && !now.Before(*t.Until) && t.Spend != nil {
			s.oweLocked(t, *t.Until, now)
		}
	}
	s.queue = slices.DeleteFunc(s.queue, func(t *ticket) bool {
		return t.State == TicketStarted && !now.Before(*t.Until) || t.State == TicketWaiting && now.Sub(t.At) >= dash.QueueMaxAge
	})
	return nil
}

// saveQueueLocked saves the cloud hosts' months first: between the two writes an ended job is
// counted twice, never not at all.
func (s *MemServer) saveQueueLocked() error {
	if s.SpendFile != "" && len(s.spend) > 0 {
		if err := writeFileAtomic(s.SpendFile, s.spend); err != nil {
			return err
		}
	}
	if s.QueueFile == "" {
		return nil
	}
	return writeFileAtomic(s.QueueFile, s.queue)
}

func (s *MemServer) ticketLocked(job string) *ticket {
	for _, t := range s.queue {
		if t.Job == job {
			return t
		}
	}
	return nil
}

// planLocked works the line out from what the manager holds.
func (s *MemServer) planLocked(now time.Time) ([]place, error) {
	if err := errors.Join(s.loadPauseLocked(), s.loadPrioritiesLocked(), s.loadOffLocked(), s.loadLimitsLocked()); err != nil {
		return nil, err
	}
	refuses := map[string]string{}
	l := line{refuses: func(id string) string {
		if _, ok := refuses[id]; !ok {
			refuses[id] = ""
			if e := s.spend[id]; e != nil && now.Sub(e.At) < spendFresh {
				refuses[id], _ = s.refusesLocked(id, now)
			}
		}
		return refuses[id]
	}, now: now, tickets: s.queue, prio: s.priorities.Hosts, off: s.off, limits: s.limits, paused: s.pause.Paused, marks: s.marks, rooms: s.rooms, live: func(t *ticket) bool {
		asked, ok := s.asked[t.Job]
		if !ok {
			asked = s.queueSince // since a restart nobody has had time to ask
		}
		return now.Sub(asked) <= TicketTTL
	}}
	return l.plan(), nil
}

// answerLocked gives the asked jobs their turns and says where each stands.
func (s *MemServer) answerLocked(now time.Time, jobs ...string) ([]TicketAnswer, error) {
	for _, job := range jobs {
		s.asked[job] = now
	}
	plan, err := s.planLocked(now)
	if err != nil {
		return nil, err
	}
	out := make([]TicketAnswer, 0, len(jobs))
	until := now.Add(TicketTTL)
	for _, job := range jobs {
		t := s.ticketLocked(job)
		if t == nil {
			delete(s.asked, job)
			out = append(out, TicketAnswer{Job: job, State: TicketGone})
			continue
		}
		at := t.At
		a := TicketAnswer{Job: job, State: t.State, Host: t.Host, At: &at}
		switch t.State {
		case TicketReserved:
			t.Until = &until
			a.Until = t.Until
		case TicketWaiting:
			i := slices.IndexFunc(plan, func(p place) bool { return p.t == t })
			if plan[i].host != "" {
				since := now
				t.State, t.Host, t.Since, t.Until = TicketReserved, plan[i].host, &since, &until
				if plan[i].passedCPU > 0 && len(plan[i].passed) > 0 {
					t.PassedCPU = plan[i].passedCPU
					t.PassedJobs = make([]string, 0, len(plan[i].passed))
					for _, w := range plan[i].passed {
						if w.Passed == nil {
							w.Passed = map[string]int{}
						}
						w.Passed[t.Host] += t.PassedCPU
						t.PassedJobs = append(t.PassedJobs, w.Job)
					}
				}
				a.State, a.Host, a.Until = t.State, t.Host, t.Until
				break
			}
			a.Position, a.Why = i+1, plan[i].why
			if t.NoWait {
				s.dropLocked(job)
			}
		}
		out = append(out, a)
	}
	return out, s.saveQueueLocked()
}

func (s *MemServer) dropLocked(job string) {
	s.queue = slices.DeleteFunc(s.queue, func(t *ticket) bool { return t.Job == job })
	delete(s.asked, job)
}

// endMarksLocked lets runs go to host again.
func (s *MemServer) endMarksLocked(host string, now time.Time) {
	for _, gpu := range []bool{false, true} {
		if m, ok := s.marks[markKey(host, gpu)]; ok && now.Before(m.until) {
			m.until = now
			s.marks[markKey(host, gpu)] = m
		}
	}
}

// sawHostLocked takes in a host's state.
func (s *MemServer) sawHostLocked(id string, st dash.State, now time.Time) {
	if s.rooms == nil {
		s.rooms = map[string]hostRoom{}
	}
	s.rooms[id] = roomOf(st, now)
	for _, gpu := range []bool{false, true} {
		if m, ok := s.marks[markKey(id, gpu)]; ok && now.Sub(m.at) >= markLasts {
			delete(s.marks, markKey(id, gpu))
		}
	}
}

// queueViewLocked is the line as pages and box list it: those that take turns in that order, then
// those whose computer doesn't answer. A started ticket isn't in it.
func (s *MemServer) queueViewLocked(now time.Time) ([]dash.Ticket, error) {
	if err := s.loadQueueLocked(now); err != nil {
		return nil, err
	}
	plan, err := s.planLocked(now)
	if err != nil {
		return nil, err
	}
	var out []dash.Ticket
	view := func(t *ticket) dash.Ticket {
		v := dash.Ticket{Job: t.Job, At: t.At, Size: t.Size, GPU: t.GPU, Agent: t.Agent, State: t.State, Host: t.Host, Front: t.Front != nil}
		for _, h := range t.Hosts {
			v.Hosts = append(v.Hosts, h.ID)
		}
		return v
	}
	for _, t := range s.queue {
		if t.State == TicketReserved {
			out = append(out, view(t))
		}
	}
	placed := map[*ticket]bool{}
	for i, p := range plan {
		v := view(p.t)
		v.Position, v.Why = i+1, p.why
		out, placed[p.t] = append(out, v), true
	}
	for _, t := range s.queue {
		if t.State == TicketWaiting && !placed[t] {
			v := view(t)
			v.Asleep = true
			out = append(out, v)
		}
	}
	return out, nil
}

var (
	ticketJobRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}\.[0-9a-zA-Z-]{1,64}$`)
	ticketNameRe = regexp.MustCompile(`^[a-z][a-z-]{0,15}$`)
)

// checkTicket returns the message for a 400, or "".
func checkTicket(r *TicketRequest) string {
	if !ticketJobRe.MatchString(r.Job) {
		return "job must be <box>.<id>."
	}
	if !ticketNameRe.MatchString(r.Size) {
		return "size must be a box size."
	}
	if r.TimeoutSec < 0 || r.TimeoutSec > maxTicketTimeout {
		return "timeoutSec must be from 0 to a week."
	}
	for _, v := range []string{r.Agent.Client, r.Agent.Session, r.Agent.Host} {
		if utf8.RuneCountInString(v) > maxTicketAgent {
			return "agent's client, session and host are at most 100 characters each."
		}
	}
	r.Agent.Worktree = "" // a path on someone's computer is nobody's business here
	if len(r.Hosts) == 0 || len(r.Hosts) > maxTicketHosts {
		return "hosts must name from 1 to 16 hosts."
	}
	for i, h := range r.Hosts {
		if !ValidHostID(h.ID) || h.Priority < -MaxPriority || h.Priority > MaxPriority {
			return "each host needs a valid id and priority."
		}
		if slices.ContainsFunc(r.Hosts[:i], func(o TicketHost) bool { return o.ID == h.ID }) {
			return "hosts must name each host once."
		}
	}
	return ""
}

// queueRoute splits /v1/queue/{job}[/action].
func queueRoute(path string) (job, action string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/v1/queue/")
	if !ok {
		return "", "", false
	}
	job, action, _ = strings.Cut(rest, "/")
	return job, action, ticketJobRe.MatchString(job) && (action == "" || action == "start" || action == "release" || action == "front")
}

const queueUnread = "Can't read or save the queue, so nothing changed."

// serveQueue answers /v1/queue and what is under it; false when the path and method aren't one of its.
func (s *MemServer) serveQueue(w http.ResponseWriter, r *http.Request, now time.Time) bool {
	job, action, ok := queueRoute(r.URL.Path)
	add, check := r.URL.Path == "/v1/queue", r.URL.Path == "/v1/queue/check"
	remove := ok && action == "" && r.Method == http.MethodDelete
	if !add && !check && !ok || !remove && (r.Method != http.MethodPost || ok && action == "") {
		return false
	}
	switch {
	case remove, check, action == "start", action == "release":
		// box for the runs on its own computer, or a PC's boxd for those in its own queue (#850); a
		// host's page cancels anyone's.
		if !s.authorizeAny(w, r) {
			return true
		}
	case action == "front": // who goes first is the owner's to say, and agents hold the client token
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return true
		}
	default:
		if !s.authorize(w, r, s.ClientToken, s.HostToken) {
			return true
		}
	}
	limit := int64(maxTicketBytes)
	if check {
		limit = maxCheckBytes
	}
	var body []byte
	if !remove {
		var ok bool
		if body, ok = readLimited(w, r, limit); !ok {
			return true
		}
	}
	bad := func(msg string) bool {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(err error) bool {
		if err != nil {
			s.queueLoaded, s.spendLoaded = false, false // what is saved is what counts
			writeError(w, http.StatusInternalServerError, "internal", queueUnread)
		}
		return err != nil
	}
	if fail(s.loadQueueLocked(now)) {
		return true
	}
	one := func(job string) bool {
		a, err := s.answerLocked(now, job)
		if !fail(err) {
			writeJSON(w, http.StatusOK, a[0])
		}
		return true
	}
	t := s.ticketLocked(job)
	switch {
	case add:
		var req TicketRequest
		if json.Unmarshal(body, &req) != nil {
			return bad("Malformed JSON body.")
		}
		if msg := checkTicket(&req); msg != "" {
			return bad(msg)
		}
		if s.ticketLocked(req.Job) == nil {
			if len(s.queue) >= maxTickets {
				writeError(w, http.StatusServiceUnavailable, "queue_full", "The queue is full.")
				return true
			}
			s.queue = append(s.queue, &ticket{TicketRequest: req, At: now, State: TicketWaiting})
		}
		return one(req.Job)
	case check:
		var req struct {
			Jobs []string `json:"jobs"`
		}
		if json.Unmarshal(body, &req) != nil || len(req.Jobs) == 0 || len(req.Jobs) > maxCheckJobs {
			return bad("The body needs jobs, a list of 1 to 100 job IDs.")
		}
		a, err := s.answerLocked(now, req.Jobs...)
		if !fail(err) {
			writeJSON(w, http.StatusOK, TicketAnswers{Tickets: a})
		}
		return true
	case remove:
		a := TicketAnswer{Job: job, State: TicketGone}
		if t != nil {
			tok, _ := parseBearer(r.Header.Get("Authorization"))
			if t.State == TicketStarted && constantEqual(tok, s.HostToken) && r.URL.Query().Get("ended") != "1" {
				writeError(w, http.StatusConflict, "started", "It started already, so cancel the job on its host.")
				return true
			}
			a.State, a.Host = t.State, t.Host
			if t.State == TicketReserved {
				s.revertPassedLocked(t)
			}
			s.endMarksLocked(t.Host, now) // a run that ended leaves room there
			if t.State == TicketStarted && t.Spend != nil {
				s.oweLocked(t, now, now)
			}
			s.dropLocked(job)
			if fail(s.saveQueueLocked()) {
				return true
			}
		}
		writeJSON(w, http.StatusOK, a)
	case action == "front":
		var req struct {
			By string `json:"by"`
		}
		if json.Unmarshal(body, &req) != nil || utf8.RuneCountInString(req.By) > MaxPrioritiesBy {
			return bad("The body needs a string by of at most 100 characters.")
		}
		if t == nil || t.State != TicketWaiting {
			writeError(w, http.StatusNotFound, "not_queued", "No such job is waiting.")
			return true
		}
		at := now
		t.Front, t.FrontBy = &at, strings.TrimSpace(req.By)
		if !fail(s.saveQueueLocked()) {
			writeJSON(w, http.StatusOK, TicketAnswer{Job: job, State: t.State, Position: 1})
		}
	case action == "start":
		var req struct {
			Host  string       `json:"host"`
			Spend *SpendReport `json:"spend"`
		}
		if json.Unmarshal(body, &req) != nil || !ValidHostID(req.Host) {
			return bad("The body needs the host it starts on.")
		}
		if t == nil || t.Host != req.Host {
			writeError(w, http.StatusConflict, "not_reserved", "The reservation ran out, so another run may have that room.")
			return true
		}
		if t.State == TicketReserved {
			at, until := now, now.Add(dash.QueueMaxAge)
			if t.TimeoutSec > 0 {
				until = now.Add(time.Duration(t.TimeoutSec)*time.Second + startedSlack)
			}
			if slices.ContainsFunc(t.Hosts, func(h TicketHost) bool { return h.ID == t.Host && h.Cloud }) {
				if fail(s.loadLimitsLocked()) {
					return true
				}
				if status, code, msg := s.startCloudLocked(t, req.Spend, now); status == http.StatusConflict {
					s.revertPassedLocked(t)
					t.wait()
					if !fail(s.saveQueueLocked()) {
						writeError(w, status, code, msg)
					}
					return true
				} else if status != 0 {
					writeError(w, status, code, msg)
					return true
				}
				until = now.Add(time.Duration(t.Spend.MaxSec) * time.Second)
			}
			t.State, t.StartedAt, t.Until = TicketStarted, &at, &until
			t.PassedJobs, t.PassedCPU = nil, 0 // commit the pass credits
			if fail(s.saveQueueLocked()) {
				return true
			}
		}
		at := t.At
		writeJSON(w, http.StatusOK, TicketAnswer{Job: job, State: t.State, Host: t.Host, At: &at})
	case action == "release":
		var req TicketRelease
		if json.Unmarshal(body, &req) != nil || !ValidHostID(req.Host) || !ticketNameRe.MatchString(req.Why) || req.RetrySec < 0 {
			return bad("The body needs host, why and, optionally, unfit and retrySec.")
		}
		if t == nil {
			writeJSON(w, http.StatusOK, TicketAnswer{Job: job, State: TicketGone})
			return true
		}
		if t.Host == req.Host || t.State == TicketWaiting {
			s.revertPassedLocked(t)
			t.wait()
			if req.Unfit {
				t.Hosts = slices.DeleteFunc(t.Hosts, func(h TicketHost) bool { return h.ID == req.Host })
				if len(t.Hosts) == 0 {
					s.dropLocked(job)
					if !fail(s.saveQueueLocked()) {
						writeJSON(w, http.StatusOK, TicketAnswer{Job: job, State: TicketGone, Why: WhyUnfit})
					}
					return true
				}
			} else {
				retry := min(time.Duration(req.RetrySec)*time.Second, maxRetry)
				if retry == 0 {
					retry = defaultRetry
				}
				m := hostMark{at: now, until: now.Add(retry), why: req.Why}
				if req.Why == WhyBusy && slices.ContainsFunc(t.Hosts, func(h TicketHost) bool { return h.ID == req.Host && h.Overflow }) {
					m.from = max(sizeRank(t.Size), 0)
				}
				// A larger run already on its way there says nothing new of a smaller one refused before.
				if old, ok := s.marks[markKey(req.Host, t.GPU)]; ok && now.Before(old.until) {
					m.from = min(m.from, old.from)
				}
				s.marks[markKey(req.Host, t.GPU)] = m
				if !slices.Contains(t.NoReuse, req.Host) {
					t.NoReuse = append(t.NoReuse, req.Host)
				}
			}
		}
		return one(job)
	}
	return true
}
