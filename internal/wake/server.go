package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// Reader is the waker's hold on its own machine: what it reads of it, and the runtime it
// starts and stops. Up and Machine never start the runtime. The calls may run at once.
type Reader interface {
	// Up says whether the runtime is running now.
	Up(ctx context.Context) (bool, error)
	// Machine reads the whole machine's load.
	Machine(ctx context.Context) (Machine, error)
	// Ready says whether the runtime takes runs: Incus and boxd answer. Asking can start
	// a runtime that is off, so only a start asks, of the runtime it is starting.
	Ready(ctx context.Context) (bool, error)
	// Start starts this host's runtime, and nothing else on the machine. It returns once
	// the runtime is on its way, not once it is ready. Starting one that is up does nothing.
	Start(ctx context.Context) error
	// Stop shuts this host's runtime down, and nothing else on the machine.
	Stop(ctx context.Context) error
	// Idle asks the runtime whether it holds nothing: no job, queued or running, and no
	// box. holds says what it holds when it does. Like Ready it is asked inside the
	// runtime, so only of one that is up.
	Idle(ctx context.Context) (idle bool, holds string, err error)
	// Drain is Idle, and when the runtime holds nothing it refuses new runs from then on,
	// so none lands while it is shut down.
	Drain(ctx context.Context) (drained bool, holds string, err error)
	// Limit caps what all boxes together may be launched with, on a runtime that is up.
	Limit(ctx context.Context, cpus int, memory int64) error
}

// LoginHeader is the header `tailscale serve` sets to the caller's tailnet login, as for
// boxd (internal/boxd): it strips any copy the client sent. A program on the machine that
// connects to the waker itself can send it too, which is what Server.ViaServe is for.
const LoginHeader = "Tailscale-User-Login"

// stateFor is how long one reading answers every caller: a burst of box commands costs the
// machine one reading.
const stateFor = 5 * time.Second

// refusedLogEvery is how often the log is told of a request ViaServe couldn't judge.
const refusedLogEvery = time.Minute

// readTimeout bounds one reading of the machine.
const readTimeout = 10 * time.Second

// StartTimeout is how long a start may take before the waker calls it failed. A cold WSL
// start took 20 s to a box's first output on the PC (#370); three minutes leaves room for
// a slow disk and a machine in use.
const StartTimeout = 3 * time.Minute

// startPoll is how often a start looks whether the runtime is ready yet.
const startPoll = 2 * time.Second

// stopTimeout bounds shutting down a runtime: one whose start failed, or an idle one.
const stopTimeout = 30 * time.Second

// IdleAfter is how long a runtime holds nothing before the waker shuts it down. A run that
// has just woken it gets its box well inside this.
const IdleAfter = 2 * time.Minute

// ExitHolds is the exit code of `boxd -idle` and `boxd -drain` when the runtime holds
// something: how a waker's Reader tells that answer from a boxd that couldn't be asked.
const ExitHolds = 3

// droppedFor is how long the state says why a start that waited out a shutdown never came:
// long enough for the caller that waited, and gone before it reads as the host's standing.
const droppedFor = time.Minute

// idlePoll is how often the waker asks a runtime that is up whether it holds anything.
const idlePoll = 30 * time.Second

// idleAskTimeout bounds one such question, and the drain before a shutdown: boxd's own
// limit for a drain is 40 s, and `boxd -drain` gives up at 50.
const idleAskTimeout = time.Minute

// Server is the waker's HTTP side: GET /v1/state and POST /v1/start, for the owners only.
// It listens on loopback, and `tailscale serve` puts it on the tailnet and says who is
// asking.
type Server struct {
	// Owners are the tailnet logins allowed in. Empty lets nobody in.
	Owners []string
	// ViaServe says whether `tailscale serve` made the connection from peer to local (the
	// waker's own end). The login header is believed only then: every program on the
	// machine reaches loopback and can send the header itself. An error means it couldn't
	// tell, and the request is refused. Nil refuses every request.
	ViaServe func(peer, local netip.AddrPort) (bool, error)
	Read     Reader
	Now      func() time.Time // nil is time.Now
	// Logf, when set, is told why a reading failed, and how each start went.
	Logf func(format string, args ...any)
	// StartTimeout and Sleep are for tests: zero and nil are StartTimeout and a timer.
	StartTimeout time.Duration
	Sleep        func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	last    State     // the last good reading, kept for its Since
	lastErr error     // why the latest reading failed, or nil
	at      time.Time // when the latest reading ended; zero before the first

	starting   bool      // a start is under way: every caller waits on that one
	startSince time.Time // when it began
	failed     string    // why the last start failed; cleared by the next start or a runtime that is up
	failedAt   time.Time // when it failed
	unstopped  bool      // that start's runtime couldn't be shut down, and may still be up

	ours      bool      // this waker started the runtime that is up: the only one it shuts down
	idleSince time.Time // since when the runtime has held nothing; zero while it holds something
	stopping  bool      // an idle shutdown is under way
	stopSince time.Time // when it began
	wantStart bool      // a start was asked for during it, and follows it
	wantSize  mode.Size // the size that start's run asked for; the largest, when several asked
	dropped   string    // why the start that was to follow the last shutdown didn't; cleared by the next start
	droppedAt time.Time // when; the state says why for droppedFor
	budget    Budget    // what the machine had for boxes when the start under way began

	refusedMu sync.Mutex
	refusedAt time.Time // when a request ViaServe couldn't judge was last logged
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Handler serves the waker's API.
func (s *Server) Handler() http.Handler {
	allowed := map[string]bool{}
	for _, o := range s.Owners {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" {
			allowed[o] = true
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) {
		st, err := s.state(r.Context())
		if err != nil {
			// box reads anything but 200 as a waker that didn't answer, and asks the
			// host's runtime itself.
			http.Error(w, "can't read the runtime's state: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("POST /v1/start", func(w http.ResponseWriter, r *http.Request) {
		// A page in a browser on one of the owner's devices reaches the waker through
		// serve with the owner's login. It can't add this header without asking first,
		// and the waker answers no such question.
		if r.Header.Get(StartHeader) != "1" {
			http.Error(w, "a start needs the header "+StartHeader+": 1", http.StatusForbidden)
			return
		}
		// The run's size: a client from before sizes asks for none, and is taken as the
		// default, which is what it would launch.
		size, ok := mode.LookupSize(r.URL.Query().Get("size"))
		if !ok {
			size, _ = mode.LookupSize(mode.DefaultSize)
		}
		st, err := s.start(r.Context(), size)
		var busy *BusyError
		if errors.As(err, &busy) {
			http.Error(w, busy.Why, http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "can't start the runtime: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if st.Runtime != Ready {
			w.WriteHeader(http.StatusAccepted)
		}
		json.NewEncoder(w).Encode(st)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !peer.Addr().Unmap().IsLoopback() || !s.viaServe(peer, r) {
			http.Error(w, "the waker answers only through tailscale serve", http.StatusForbidden)
			return
		}
		if login := strings.ToLower(strings.TrimSpace(r.Header.Get(LoginHeader))); login == "" || !allowed[login] {
			http.Error(w, "this tailnet login may not use the waker", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// viaServe asks ViaServe about r's connection, and logs when it couldn't tell.
func (s *Server) viaServe(peer netip.AddrPort, r *http.Request) bool {
	if s.ViaServe == nil {
		return false
	}
	var local netip.AddrPort
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		local, _ = netip.ParseAddrPort(a.String())
	}
	ok, err := s.ViaServe(peer, local)
	if err != nil {
		// A program on the machine can bring this about as often as it likes, and the
		// log has no end, so it is told once a minute at most.
		s.refusedMu.Lock()
		now := s.now()
		tell := s.refusedAt.IsZero() || now.Sub(s.refusedAt) >= refusedLogEvery
		if tell {
			s.refusedAt = now
		}
		s.refusedMu.Unlock()
		if tell {
			s.logf("boxwake: refused a request: can't tell whether tailscale serve made it: %v", err)
		}
	}
	return ok && err == nil
}

// state is the runtime's state. One reading, good or failed, answers every caller for
// stateFor after it ends. Since is when this waker first saw the runtime in its present
// state, so it starts over when the waker restarts. While a start is under way the answer
// is that start, and nothing is read.
func (s *Server) state(ctx context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting {
		return s.startingState(), nil
	}
	if s.stopping {
		return s.stoppingState(), nil
	}
	if !s.at.IsZero() && s.now().Sub(s.at) < stateFor {
		return s.last, s.lastErr
	}
	// A caller who gave up while waiting its turn starts no reading: with a slow wsl.exe,
	// abandoned requests would otherwise each run one, back to back.
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	return s.readLocked(ctx)
}

func (s *Server) startingState() State {
	return State{Runtime: Starting, Since: s.startSince, Reason: "a start is under way"}
}

func (s *Server) stoppingState() State {
	return State{Runtime: Stopping, Since: s.stopSince, Reason: "an idle shutdown is under way"}
}

// readLocked reads the machine and keeps the answer for stateFor. Once started, the reading
// is every caller's, so the one who started it giving up (box waits 2 seconds) doesn't stop
// it.
func (s *Server) readLocked(ctx context.Context) (State, error) {
	now := s.now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	up, err := s.Read.Up(ctx)
	if err != nil {
		s.logf("boxwake: can't read the runtime's state: %v", err)
		s.lastErr, s.at = err, s.now()
		return State{}, err
	}
	// A runtime that is up is taken as ready. Whether its services answer could only be
	// asked inside it, and asking a runtime that has just stopped would start it: looking
	// must never do that. A start asks, once, before it calls the runtime ready; after
	// that box's own probe of the host is what finds a broken one.
	st := State{Runtime: Off, Since: now.UTC()}
	if !up {
		s.unstopped, s.ours = false, false
	}
	switch {
	case up && !s.unstopped:
		st.Runtime, s.failed = Ready, ""
	case s.failed != "":
		// A failed start stays the answer until the next start, or until the runtime is up.
		// Since is that failure's time, so box's pause after it counts from the latest one.
		st.Runtime, st.Reason, st.Since = Failed, s.failed, s.failedAt
	case !up && now.Sub(s.droppedAt) < droppedFor:
		st.Reason = s.dropped // for the caller who waited through the shutdown
	}
	if up {
		s.dropped = ""
	}
	if s.last.Runtime == st.Runtime && st.Runtime != Failed {
		st.Since = s.last.Since
	}
	// The load is extra: a machine that can't be read still says whether its runtime is up.
	if m, err := s.Read.Machine(ctx); err == nil {
		st.Machine = &m
	} else {
		s.logf("boxwake: no machine reading: %v", err)
	}
	s.last, s.lastErr, s.at = st, nil, s.now()
	return st, nil
}

// start begins starting the runtime and says where it stands: ready already, or starting.
// It doesn't wait: a caller reads /v1/state until that says ready or failed. A start that
// is under way is every caller's, so two callers cause one start. Only a runtime that is
// off is started, so the one a failed start shuts down is one that start brought up, never
// one its owner already had running. And only on a machine with room for a box of size now,
// by a reading taken for this start: box's own reading may be old by the time it asks.
func (s *Server) start(ctx context.Context, size mode.Size) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting {
		return s.startingState(), nil
	}
	if s.stopping {
		// The shutdown isn't called off: the runtime already refuses runs. The start
		// follows it, and the caller reads the state until that says ready. The machine
		// is read for it now, and again once the runtime is down.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
		m, err := s.Read.Machine(rctx)
		cancel()
		if err != nil {
			return State{}, &BusyError{Why: "the machine's free memory and CPU can't be read"}
		}
		if why := m.Fits(size); why != "" {
			return State{}, &BusyError{Why: why}
		}
		// Several runs may ask during one shutdown: the largest is the one checked after it.
		if held, _ := mode.ParseBytes(s.wantSize.Memory); !s.wantStart || need(size) > held {
			s.wantSize = size
		}
		s.wantStart = true
		return s.stoppingState(), nil
	}
	// A fresh look, whatever the last reading said: the caller is about to act on it.
	st, err := s.readLocked(ctx)
	if err != nil || st.Runtime == Ready {
		return st, err
	}
	// (A runtime a failed start couldn't shut down reads as failed while up: starting it
	// again is right, and a second failure tries the shutdown again.)
	// The reading can outlast the caller's patience. A caller who has gone gets no start:
	// it went elsewhere, and nobody would use the runtime.
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	// A machine that can't be read is one whose room nobody knows: it starts nothing.
	if st.Machine == nil {
		return State{}, &BusyError{Why: "the machine's free memory and CPU can't be read"}
	}
	if why := st.Machine.Fits(size); why != "" {
		s.logf("boxwake: no start: %s", why)
		return State{}, &BusyError{Why: why}
	}
	s.starting, s.startSince, s.failed, s.dropped = true, s.now().UTC(), "", ""
	s.budget = st.Machine.Budget()
	go s.runStart()
	return s.startingState(), nil
}

// need is a size's memory in bytes.
func need(sz mode.Size) int64 {
	n, _ := mode.ParseBytes(sz.Memory)
	return n
}

func (s *Server) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runStart is the one start under way. It ends with the runtime ready, or with the reason
// it isn't and the runtime shut down again: a start that failed leaves nothing running on
// the owner's machine.
func (s *Server) runStart() {
	timeout := s.StartTimeout
	if timeout <= 0 {
		timeout = StartTimeout
	}
	began := s.now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := s.Read.Start(ctx)
	unstopped := false
	waiting := "the runtime isn't running"
	for err == nil {
		up, uerr := s.Read.Up(ctx)
		switch {
		case uerr != nil:
			waiting = "the runtime's state can't be read: " + uerr.Error()
		case !up:
			waiting = "the runtime isn't running"
		default:
			ready, rerr := s.Read.Ready(ctx)
			if ready && rerr == nil {
				waiting = ""
			} else if waiting = "the runtime is up, and its services aren't all active"; rerr != nil {
				waiting += ": " + rerr.Error()
			}
		}
		if waiting == "" {
			break
		}
		if s.sleep(ctx, startPoll) != nil {
			err = fmt.Errorf("not ready after %s: %s", timeout, waiting)
		}
	}
	// The boxes' caps follow what the machine had free when this start began, so runs that
	// arrive while it is up fill that and no more. Incus refuses a cap below what the host's
	// stopped repo boxes already hold; the caps then stay as the last start left them, and
	// the run that asked still fits, since the start checked its size.
	s.mu.Lock()
	budget := s.budget
	s.mu.Unlock()
	if cpus, memory := budget.Caps(); err == nil && cpus > 0 {
		// Its own time: a runtime that turned ready late has used up the start's.
		lctx, lcancel := context.WithTimeout(context.Background(), readTimeout)
		lerr := s.Read.Limit(lctx, cpus, memory)
		lcancel()
		if lerr != nil {
			s.logf("boxwake: the boxes' caps couldn't be set to %d CPUs (limits.cpu) and %s, and stay as they were: %v", cpus, mode.FormatBytes(memory), lerr)
		} else {
			s.logf("boxwake: boxes capped at %d CPUs (limits.cpu) and %s for this start", cpus, mode.FormatBytes(memory))
		}
	}
	if err != nil {
		stopCtx, stop := context.WithTimeout(context.Background(), stopTimeout)
		serr := s.Read.Stop(stopCtx)
		stop()
		if serr != nil {
			// The runtime that just failed may still be up. It stays failed, not ready,
			// until it is seen off or a start succeeds.
			s.logf("boxwake: shutting down the runtime after its start failed: %v", serr)
			err = fmt.Errorf("%w; and it couldn't be shut down: %v", err, serr)
		}
		unstopped = serr != nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting, s.at, s.unstopped = false, time.Time{}, unstopped // the next question reads the machine afresh
	s.idleSince = time.Time{}                                     // a run is on its way: the idle count starts over
	if err != nil {
		s.ours = unstopped // a runtime this start brought up and couldn't shut down is still the waker's
		s.failed, s.failedAt = err.Error(), s.now().UTC()
		s.logf("boxwake: start failed: %v", err)
		return
	}
	s.ours = true
	s.logf("boxwake: runtime ready %s after the start began", s.now().Sub(began).Round(time.Second))
}

// HandOver runs fn, which puts another waker in this one's place, unless this one has a runtime to
// look after: one it started, is starting or is shutting down. The next waker would take such a
// runtime for its owner's and never shut it down. No start begins while fn runs. It says whether
// fn ran.
func (s *Server) HandOver(fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting || s.stopping || s.ours {
		return false
	}
	fn()
	return true
}

// WatchIdle shuts a runtime this waker started down once it has held nothing for after,
// until ctx ends. It asks every idlePoll while that runtime is up, and nothing otherwise.
func (s *Server) WatchIdle(ctx context.Context, after time.Duration) {
	for s.sleep(ctx, idlePoll) == nil {
		s.idleTick(ctx, after)
	}
}

// idleTick asks once, and shuts the runtime down when it has been idle long enough.
func (s *Server) idleTick(ctx context.Context, after time.Duration) {
	// Only a runtime this waker started is shut down, and so only that one is asked. One
	// its owner started by hand, or one that was up when the waker started, is theirs.
	s.mu.Lock()
	busy := s.starting || s.stopping || !s.ours
	s.mu.Unlock()
	if busy {
		return
	}
	idle := false
	actx, cancel := context.WithTimeout(ctx, idleAskTimeout)
	// Idle is asked inside the runtime, which would start one that is off: Up is asked first.
	up, err := s.Read.Up(actx)
	if err == nil && !up {
		s.mu.Lock()
		s.ours = false // it went off by itself; whoever starts it next, it isn't this one
		s.mu.Unlock()
	}
	if err == nil && up {
		var err error
		if idle, _, err = s.Read.Idle(actx); err != nil {
			idle = false // a runtime that can't be asked isn't shut down
			s.logf("boxwake: can't ask the runtime whether it is idle: %v", err)
		}
	}
	cancel()
	s.mu.Lock()
	now := s.now()
	switch {
	case s.starting || s.stopping || !s.ours:
		s.mu.Unlock()
		return
	case !idle:
		s.idleSince = time.Time{}
	case s.idleSince.IsZero():
		s.idleSince = now
	}
	due := idle && now.Sub(s.idleSince) >= after
	if due {
		s.stopping, s.stopSince = true, now.UTC()
	}
	s.mu.Unlock()
	if due {
		s.shutDown()
	}
}

// shutDown is the one idle shutdown under way. The runtime is asked to refuse new runs
// first, and is shut down only if it agrees that it holds nothing: a run that arrived
// since the last question keeps it up.
func (s *Server) shutDown() {
	ctx, cancel := context.WithTimeout(context.Background(), idleAskTimeout)
	// The drain is asked inside the runtime too, so not of one that went off meanwhile.
	up, err := s.Read.Up(ctx)
	drained, holds, stopped := false, "", false
	if err == nil && up {
		drained, holds, err = s.Read.Drain(ctx)
	}
	cancel()
	switch {
	case err != nil:
		s.logf("boxwake: no idle shutdown: the runtime couldn't be asked to refuse new runs: %v", err)
	case !up:
		s.logf("boxwake: no idle shutdown: the runtime went off by itself")
	case !drained:
		s.logf("boxwake: no idle shutdown: the runtime holds %s", holds)
	default:
		stopCtx, stop := context.WithTimeout(context.Background(), stopTimeout)
		err = s.Read.Stop(stopCtx)
		stop()
		stopped = err == nil
		if err != nil {
			// It refuses runs for a while yet, and takes them again by itself (boxd's
			// drainHold). The next idle spell tries again.
			s.logf("boxwake: the idle runtime couldn't be shut down: %v", err)
		} else {
			s.logf("boxwake: shut the runtime down after it idled")
		}
	}
	// A run may have asked for the runtime meanwhile. One that went down, however that
	// came about, is started again. One that stayed up is ready as it is, and gets no
	// start: a start that failed would shut down a runtime that holds a run.
	upCtx, cancelUp := context.WithTimeout(context.Background(), readTimeout)
	upNow, upErr := s.Read.Up(upCtx)
	cancelUp()
	s.mu.Lock()
	defer s.mu.Unlock()
	want, wantSize := s.wantStart, s.wantSize
	s.stopping, s.wantStart, s.idleSince, s.at = false, false, time.Time{}, time.Time{}
	down := stopped || upErr == nil && !upNow
	if down {
		s.ours = false // whoever starts it next, it isn't this start's any more
	}
	if want && down {
		// The start that waited was let in by a reading from before the shutdown, with the
		// runtime's memory still taken. The machine is read again: for the caps, and
		// because the run must still fit. If it doesn't, the caller finds the runtime off.
		rctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		m, err := s.Read.Machine(rctx)
		cancel()
		if err != nil {
			s.dropped = "the machine's free memory and CPU can't be read"
		} else if why := m.Fits(wantSize); why != "" {
			s.dropped = "its machine is in use: " + why
		}
		if s.dropped != "" {
			s.droppedAt = s.now()
			s.logf("boxwake: no start after the shutdown: %s", s.dropped)
			return
		}
		s.budget = m.Budget()
		s.starting, s.startSince, s.failed = true, s.now().UTC(), ""
		go s.runStart()
	}
}
