package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxOffHosts is how many hosts can be off at once. The Worker (controller/src/hostoff.js)
// applies the same limit, and the same rules for a body.
const MaxOffHosts = 64

const maxHostOffBytes = 4096 // a PUT's body

// parseHostOff checks a PUT /v1/hosts/{id}/off body and returns off and the
// trimmed by, or the message for a 400.
func parseHostOff(body []byte) (off bool, by, msg string) {
	var req struct {
		Off *bool  `json:"off"`
		By  string `json:"by"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Off == nil {
		return false, "", "The body needs a boolean off, and optionally a string by."
	}
	by = strings.TrimSpace(req.By)
	if utf8.RuneCountInString(by) > MaxPrioritiesBy {
		return false, "", fmt.Sprintf("by is at most %d characters.", MaxPrioritiesBy)
	}
	return *req.Off, by, ""
}

// handlePutHostOff turns one host off or on (#567). Only the host's own entry
// changes, so two people changing two hosts don't undo each other.
func (s *MemServer) handlePutHostOff(w http.ResponseWriter, r *http.Request, id string, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	body, ok := readLimited(w, r, maxHostOffBytes)
	if !ok {
		return
	}
	off, by, msg := parseHostOff(body)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Writing over a file that can't be read would turn every other host on.
	if err := s.loadOffLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read which hosts are off, so nothing changed.")
		return
	}
	next := maps.Clone(s.off)
	if next == nil {
		next = map[string]HostOff{}
	}
	at := now
	if off {
		next[id] = HostOff{By: by, At: &at}
	} else {
		delete(next, id)
	}
	if len(next) > MaxOffHosts {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%d hosts are off already, the most there can be.", MaxOffHosts))
		return
	}
	if s.OffFile != "" {
		if err := writeFileAtomic(s.OffFile, next); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't save which hosts are off, so nothing changed.")
			return
		}
	}
	s.off, s.offLoaded = next, true
	writeJSON(w, http.StatusOK, HostOffChange{Off: &off, By: by, At: &at})
}

// loadOffLocked reads OffFile once. A missing file is no host off; one that
// can't be read or parsed is an error, never "every host is on".
func (s *MemServer) loadOffLocked() error {
	if s.offLoaded || s.OffFile == "" {
		return nil
	}
	b, err := os.ReadFile(s.OffFile)
	if errors.Is(err, fs.ErrNotExist) {
		s.offLoaded = true
		return nil
	}
	if err != nil {
		return err
	}
	var off map[string]HostOff
	if err := json.Unmarshal(b, &off); err != nil {
		return fmt.Errorf("%s: %w", s.OffFile, err)
	}
	s.off, s.offLoaded = off, true
	return nil
}
