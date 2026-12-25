// Package wake is the contract between box and an overflow host's waker (#439): a small
// daemon that runs outside the host's box runtime (WSL, Incus, boxd) and says whether the
// runtime is up, so box can show the host as asleep without waking it.
//
// The waker serves GET /v1/state and POST /v1/start on the tailnet, to the owner only.
// Looking never starts the runtime, and a start is refused while the machine is too busy
// for the run (room.go). The waker shuts the runtime down once it has idled,
// after the runtime itself agrees that it holds nothing.
package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Runtime states.
const (
	Off      = "off"      // only the waker runs
	Starting = "starting" // a start is under way
	Ready    = "ready"    // the runtime is up: the host is asked as any host is
	Stopping = "stopping" // an idle shutdown is under way; a start is asked for again until it is done
	Failed   = "failed"   // the last start or stop failed; Reason says why
)

// StartHeader must be on POST /v1/start, with the value "1". A page in a browser can't
// send it to another site without that site's leave, so no page can start a runtime by
// way of the owner's browser. boxd's controls have the same guard (dash.ControlHeader).
const StartHeader = "X-Agent-Box-Wake"

// Machine is what the waker reads of the whole machine, cheaply, while the runtime is off.
// At says when, so a reader can tell a fresh reading from an old one.
type Machine struct {
	At       time.Time `json:"at"`
	CPUPct   float64   `json:"cpuPct"`
	CPUs     int       `json:"cpus,omitempty"` // logical CPUs
	MemTotal int64     `json:"memTotal"`       // bytes
	MemFree  int64     `json:"memFree"`        // bytes
	// RuntimeMax is the most memory the runtime may have when it is up: WSL's VM is capped
	// well below the machine (half of it by default). 0 when the waker can't tell.
	RuntimeMax int64 `json:"runtimeMax,omitempty"`
	DiskFree   int64 `json:"diskFree"` // bytes free where the runtime keeps its disk
}

// State is GET /v1/state's answer.
type State struct {
	Runtime string    `json:"runtime"`
	Since   time.Time `json:"since"`            // when it entered Runtime
	Reason  string    `json:"reason,omitempty"` // why it Failed, or what it is doing
	Machine *Machine  `json:"machine,omitempty"`
}

// Valid checks a State as a client reads it.
func (s State) Valid() error {
	switch s.Runtime {
	case Off, Starting, Ready, Stopping, Failed:
	default:
		return fmt.Errorf("unknown runtime state %q", s.Runtime)
	}
	if s.Runtime == Failed && strings.TrimSpace(s.Reason) == "" {
		return errors.New("a failed runtime gives no reason")
	}
	return nil
}

// Asleep says whether the host's runtime isn't up to take a run now.
func (s State) Asleep() bool { return s.Runtime != Ready }

// Client talks to one waker.
type Client struct {
	URL  string       // the waker's base URL, like https://laptop.tailnet.ts.net:7790
	HTTP *http.Client // nil uses a client with a 5s timeout
	// Size is the box size the run that wakes the host asks for: the waker starts the
	// runtime only when a box of it fits in what the machine has free. "" is medium.
	Size string
}

// BusyError is the waker's refusal to start a runtime on a machine too busy for the run.
type BusyError struct{ Why string }

func (e *BusyError) Error() string { return "its machine is in use: " + e.Why }

// startCallTimeout is how long Start waits for the waker's answer. The waker reads the
// machine afresh before it starts anything, which a busy machine can take seconds over.
const startCallTimeout = 25 * time.Second

// maxState is the most of an answer a client reads.
const maxState = 64 << 10

// State reads GET /v1/state. It never starts the runtime.
func (c Client) State(ctx context.Context) (State, error) {
	return c.do(ctx, http.MethodGet, "/v1/state")
}

// Start asks the waker to start the runtime, and returns where that stands: ready already,
// or starting, or stopping, when it must be asked again. It doesn't wait for the start;
// Wake does.
func (c Client) Start(ctx context.Context) (State, error) {
	return c.do(ctx, http.MethodPost, "/v1/start")
}

func (c Client) do(ctx context.Context, method, path string) (State, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
		if method == http.MethodPost {
			hc.Timeout = startCallTimeout
		}
	}
	if method == http.MethodPost && c.Size != "" {
		path += "?size=" + url.QueryEscape(c.Size)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, nil)
	if err != nil {
		return State{}, err
	}
	if method == http.MethodPost {
		req.Header.Set(StartHeader, "1")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return State{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxState))
	if err != nil {
		return State{}, err
	}
	if resp.StatusCode == http.StatusConflict {
		return State{}, &BusyError{Why: strings.TrimSpace(string(body))}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return State{}, fmt.Errorf("waker answered %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var s State
	if err := json.Unmarshal(body, &s); err != nil {
		return State{}, fmt.Errorf("waker's state: %w", err)
	}
	if err := s.Valid(); err != nil {
		return State{}, fmt.Errorf("waker's state: %w", err)
	}
	return s, nil
}

// wakeMisses is how many questions in a row may go unanswered while a start is waited on.
const wakeMisses = 3

// Wake starts the runtime and waits until it is ready, asking every `every`; sleep waits
// between questions. While the runtime is shutting down it asks for the start again, so one
// follows the shutdown. It returns the ready state, or why the runtime isn't ready: the
// waker's own reason for a failed start, its refusal (BusyError), or ctx's end. Two callers
// waking one host wait on the same start.
func (c Client) Wake(ctx context.Context, every time.Duration, sleep func(context.Context, time.Duration) error) (State, error) {
	st, err := c.Start(ctx)
	if err != nil {
		return State{}, err
	}
	for misses := 0; ; {
		switch st.Runtime {
		case Ready:
			return st, nil
		case Failed:
			return st, fmt.Errorf("the start failed: %s", st.Reason)
		case Off:
			// The waker dropped the start: it restarted, or something shut the runtime down.
			return st, errors.New("the runtime is off again, and no start is under way")
		}
		if err := sleep(ctx, every); err != nil {
			return st, fmt.Errorf("gave up waiting for the runtime, which is still %s: %w", st.Runtime, err)
		}
		ask := c.State
		if st.Runtime == Stopping {
			ask = c.Start // the waker starts nothing during a shutdown, and keeps no start for later
		}
		next, err := ask(ctx)
		if busy := (*BusyError)(nil); errors.As(err, &busy) {
			return State{}, err
		}
		if err != nil {
			if misses++; misses >= wakeMisses || ctx.Err() != nil {
				return st, fmt.Errorf("the waker stopped answering while the runtime was %s: %w", st.Runtime, err)
			}
			continue
		}
		st, misses = next, 0
	}
}
