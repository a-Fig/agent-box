package wake

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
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
// boxd (internal/boxd): it strips any copy the client sent.
const LoginHeader = "Tailscale-User-Login"

// stateFor is how long one reading answers every caller: a burst of box commands costs the
// machine one reading.
const stateFor = 5 * time.Second

// readTimeout bounds one reading of the machine.
const readTimeout = 10 * time.Second

// Server is the waker's HTTP side: GET /v1/state, for the owners only. It listens on
// loopback, and `tailscale serve` puts it on the tailnet and says who is asking.
type Server struct {
	// Owners are the tailnet logins allowed in. Empty lets nobody in.
	Owners []string
	Read   Reader
	Now    func() time.Time // nil is time.Now
	// Logf, when set, is told why a machine reading was left out of an answer.
	Logf func(format string, args ...any)

	mu   sync.Mutex
	last State
	at   time.Time // when last was read; zero before the first reading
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
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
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

// state is the runtime's state, read at most once every stateFor. Since is when this waker
// first saw the runtime in its present state, so it starts over when the waker restarts.
func (s *Server) state(ctx context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.at.IsZero() && now.Sub(s.at) < stateFor {
		return s.last, nil
	}
	// The reading is every caller's for stateFor, so the one who started it giving up (box
	// waits 2 seconds) doesn't stop it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	up, err := s.Read.Up(ctx)
	if err != nil {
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
	} else if s.Logf != nil {
		s.Logf("boxwake: no machine reading: %v", err)
	}
	s.last, s.at = st, now
	return st, nil
}
