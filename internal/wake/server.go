package wake

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Reader is what a waker reads of its own machine. Neither call may start the runtime.
type Reader interface {
	// Up says whether the runtime is running now.
	Up(ctx context.Context) (bool, error)
	// Machine reads the whole machine's load.
	Machine(ctx context.Context) (Machine, error)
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

// Server is the waker's HTTP side: GET /v1/state, for the owners only. It listens on
// loopback, and `tailscale serve` puts it on the tailnet and says who is asking.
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
	// Logf, when set, is told why a reading failed.
	Logf func(format string, args ...any)

	mu      sync.Mutex
	last    State     // the last good reading, kept for its Since
	lastErr error     // why the latest reading failed, or nil
	at      time.Time // when the latest reading ended; zero before the first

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
// state, so it starts over when the waker restarts.
func (s *Server) state(ctx context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.at.IsZero() && now.Sub(s.at) < stateFor {
		return s.last, s.lastErr
	}
	// A caller who gave up while waiting its turn starts no reading: with a slow wsl.exe,
	// abandoned requests would otherwise each run one, back to back.
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	// Once started, the reading is every caller's, so the one who started it giving up (box
	// waits 2 seconds) doesn't stop it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	up, err := s.Read.Up(ctx)
	if err != nil {
		s.logf("boxwake: can't read the runtime's state: %v", err)
		s.lastErr, s.at = err, s.now()
		return State{}, err
	}
	st := State{Runtime: Off, Since: now.UTC()}
	if up {
		st.Runtime = Ready
	}
	if s.last.Runtime == st.Runtime {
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
