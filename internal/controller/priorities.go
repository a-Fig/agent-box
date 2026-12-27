package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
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

// readLimited reads a body of at most limit bytes. When it can't, it has
// answered the request, and ok is false.
func readLimited(w http.ResponseWriter, r *http.Request, limit int64) (body []byte, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Request body exceeds the %d-byte limit.", limit))
		return nil, false
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad_request", "Unable to read request body.")
		return nil, false
	}
	return body, true
}

func (s *MemServer) handlePutPriorities(w http.ResponseWriter, r *http.Request, now time.Time) {
	body, ok := readLimited(w, r, MaxPrioritiesBytes)
	if !ok {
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

func (s *MemServer) handleFleet(w http.ResponseWriter, now time.Time) {
	s.mu.Lock()
	pauseErr := s.loadPauseLocked()
	prioErr := s.loadPrioritiesLocked()
	offErr := s.loadOffLocked()
	limitsErr := s.loadLimitsLocked()
	f := Fleet{CloudPause: s.pause, Priorities: s.priorities, Off: maps.Clone(s.off), Limits: maps.Clone(s.limits)}
	f.Priorities.Hosts = maps.Clone(s.priorities.Hosts)
	var queueErr error
	if f.Queue, queueErr = s.queueViewLocked(now); queueErr == nil { // only shown, so one that can't be read is left out
		f.Spend = s.allSpendLocked(now)
	}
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
	if offErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read which hosts are off.")
		return
	}
	if limitsErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved limits.")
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
	if s.prioritiesLoaded {
		return nil
	}
	var p Priorities
	if err := readSaved(s.PrioritiesFile, &p); err != nil {
		return err
	}
	s.priorities, s.prioritiesLoaded = p, true
	return nil
}
