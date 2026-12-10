// Package wake is the contract between box and an overflow host's waker (#439): a small
// daemon that runs outside the host's box runtime (WSL, Incus, boxd) and says whether the
// runtime is up, so box can show the host as asleep without waking it.
//
// The waker serves GET /v1/state on the tailnet, to the owner only. Looking never starts
// the runtime. Starting it on demand (POST /v1/start) and shutting it down when idle come in
// later steps of #439.
package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Runtime states.
const (
	Off      = "off"      // only the waker runs
	Starting = "starting" // a start is under way
	Ready    = "ready"    // Incus and boxd answer: the host takes runs as any host does
	Stopping = "stopping" // an idle shutdown is under way; a run waits for off, then wakes it
	Failed   = "failed"   // the last start or stop failed; Reason says why
)

// Machine is what the waker reads of the whole machine, cheaply, while the runtime is off.
// At says when, so a reader can tell a fresh reading from an old one.
type Machine struct {
	At       time.Time `json:"at"`
	CPUPct   float64   `json:"cpuPct"`
	MemTotal int64     `json:"memTotal"` // bytes
	MemFree  int64     `json:"memFree"`  // bytes
	DiskFree int64     `json:"diskFree"` // bytes free where the runtime keeps its disk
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

// Client asks one waker for its state.
type Client struct {
	URL  string       // the waker's base URL, like https://laptop.tailnet.ts.net:7790
	HTTP *http.Client // nil uses a client with a 5s timeout
}

// maxState is the most of an answer a client reads.
const maxState = 64 << 10

// State reads GET /v1/state. It never starts the runtime.
func (c Client) State(ctx context.Context) (State, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/v1/state", nil)
	if err != nil {
		return State{}, err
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
	if resp.StatusCode != http.StatusOK {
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
