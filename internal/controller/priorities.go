package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// The tier list's limits (#537). The Worker (controller/src/priorities.js) applies the same ones.
const (
	MaxPriorityHosts   = 64
	MaxPriority        = 1000 // a priority is from -MaxPriority to MaxPriority
	MaxPrioritiesBy    = 100  // characters
	MaxPrioritiesBytes = 8192 // a PUT's body
)

// parsePriorities checks a PUT /v1/fleet/priorities body and returns its list
// and trimmed by, or the message for a 400.
func parsePriorities(body []byte) (map[string]int, string, string) {
	var req struct {
		// Pointers, so a null priority is refused rather than read as 0.
		Hosts map[string]*float64 `json:"hosts"`
		By    string              `json:"by"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Hosts == nil {
		return nil, "", "The body needs hosts, an object of host IDs to priorities, and optionally a string by."
	}
	if len(req.Hosts) > MaxPriorityHosts {
		return nil, "", fmt.Sprintf("The list has %d hosts; it takes at most %d.", len(req.Hosts), MaxPriorityHosts)
	}
	hosts := make(map[string]int, len(req.Hosts))
	for id, v := range req.Hosts {
		if !ValidHostID(id) {
			return nil, "", fmt.Sprintf("%q isn't a host ID: it needs 1 to 40 of a-z, 0-9 and -.", id)
		}
		if v == nil || *v != math.Trunc(*v) || math.Abs(*v) > MaxPriority {
			return nil, "", fmt.Sprintf("%s's priority must be an integer from %d to %d.", id, -MaxPriority, MaxPriority)
		}
		hosts[id] = int(*v)
	}
	by := strings.TrimSpace(req.By)
	if utf8.RuneCountInString(by) > MaxPrioritiesBy {
		return nil, "", fmt.Sprintf("by is at most %d characters.", MaxPrioritiesBy)
	}
	return hosts, by, ""
}

func (s *MemServer) handlePutPriorities(w http.ResponseWriter, r *http.Request, now time.Time) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxPrioritiesBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Request body exceeds the %d-byte limit.", MaxPrioritiesBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "Unable to read request body.")
		return
	}
	hosts, by, msg := parsePriorities(body)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return
	}
	at := now
	p := Priorities{Hosts: hosts, By: by, At: &at}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PrioritiesFile != "" {
		if err := writeFileAtomic(s.PrioritiesFile, p); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't save the priorities, so they didn't change.")
			return
		}
	}
	s.priorities, s.prioritiesLoaded = p, true
	writeJSON(w, http.StatusOK, p)
}

func (s *MemServer) handleFleet(w http.ResponseWriter) {
	s.mu.Lock()
	pauseErr := s.loadPauseLocked()
	prioErr := s.loadPrioritiesLocked()
	f := Fleet{CloudPause: s.pause, Priorities: s.priorities}
	f.Priorities.Hosts = maps.Clone(s.priorities.Hosts)
	s.mu.Unlock()
	// Box takes an error here as paused, as it does from GET /v1/cloud/pause.
	if pauseErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved cloud pause.")
		return
	}
	if prioErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved priorities.")
		return
	}
	if f.Priorities.Hosts == nil {
		f.Priorities.Hosts = map[string]int{}
	}
	writeJSON(w, http.StatusOK, f)
}

// loadPrioritiesLocked reads PrioritiesFile once. A missing file is an empty
// list; one that can't be read or parsed is an error, never "no priorities".
func (s *MemServer) loadPrioritiesLocked() error {
	if s.prioritiesLoaded || s.PrioritiesFile == "" {
		return nil
	}
	b, err := os.ReadFile(s.PrioritiesFile)
	if errors.Is(err, fs.ErrNotExist) {
		s.prioritiesLoaded = true
		return nil
	}
	if err != nil {
		return err
	}
	var p Priorities
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("%s: %w", s.PrioritiesFile, err)
	}
	s.priorities, s.prioritiesLoaded = p, true
	return nil
}
