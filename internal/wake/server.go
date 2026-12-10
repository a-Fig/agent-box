package wake

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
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

// stopTimeout bounds shutting down a runtime whose start failed.
const stopTimeout = 30 * time.Second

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
		st, err := s.start(r.Context())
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
		s.unstopped = false
	}
	switch {
	case up && !s.unstopped:
		st.Runtime, s.failed = Ready, ""
	case s.failed != "":
		// A failed start stays the answer until the next start, or until the runtime is up.
		// Since is that failure's time, so box's pause after it counts from the latest one.
		st.Runtime, st.Reason, st.Since = Failed, s.failed, s.failedAt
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
// one its owner already had running.
func (s *Server) start(ctx context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting {
		return s.startingState(), nil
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
	s.starting, s.startSince, s.failed = true, s.now().UTC(), ""
	go s.runStart()
	return s.startingState(), nil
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
	if err != nil {
		s.failed, s.failedAt = err.Error(), s.now().UTC()
		s.logf("boxwake: start failed: %v", err)
		return
	}
	s.logf("boxwake: runtime ready %s after the start began", s.now().Sub(began).Round(time.Second))
}
