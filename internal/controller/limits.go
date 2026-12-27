package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
)

// The limits a cloud host's page sets (#564): the manager keeps what the owner wants, and box,
// which has the runner's token, gives it to the runner before it next starts a job there.
// queueWaitSec is for any host, and only the queue uses it. The
// Worker (controller/src/limits.js) checks a body the same way. The runner has checks of its own.
const (
	MaxLimitHosts   = 64
	MaxCapUSD       = 1e6
	MaxLimitJobs    = 100   // the most any runner takes at once
	MaxLimitSeconds = 86400 // the longest any runner's sandbox lives
)

const maxLimitsBytes = 4096 // a PUT's body

var monthRe = regexp.MustCompile(`^\d{4}-\d{2}$`)

// parseLimits checks a PUT /v1/hosts/{id}/limits body and returns the limits it gives, with by
// trimmed, or the message for a 400. A null is a limit not given.
func parseLimits(body []byte) (l HostLimits, msg string) {
	var req struct {
		CapUSD        *float64 `json:"capUSD"`
		MaxConcurrent *float64 `json:"maxConcurrent"`
		MaxTimeoutSec *float64 `json:"maxTimeoutSec"`
		KeepSec       *float64 `json:"keepSec"`
		QueueWaitSec  *float64 `json:"queueWaitSec"`
		SpentAdjust   *struct {
			Month string   `json:"month"`
			USD   *float64 `json:"usd"`
		} `json:"spentAdjust"`
		By string `json:"by"`
	}
	if json.Unmarshal(body, &req) != nil {
		return l, "The body needs numbers: capUSD, maxConcurrent, maxTimeoutSec, keepSec, queueWaitSec or a spentAdjust of {month, usd}, and optionally a string by."
	}
	if req.CapUSD == nil && req.MaxConcurrent == nil && req.MaxTimeoutSec == nil && req.KeepSec == nil && req.QueueWaitSec == nil && req.SpentAdjust == nil {
		return l, "The body needs at least one of capUSD, maxConcurrent, maxTimeoutSec, keepSec, queueWaitSec and spentAdjust."
	}
	if v := req.CapUSD; v != nil && (*v < 0 || *v > MaxCapUSD) {
		return l, fmt.Sprintf("capUSD must be from 0 to %d.", int(MaxCapUSD))
	}
	l.CapUSD = req.CapUSD
	for _, f := range []struct {
		name     string
		v        *float64
		min, max float64
		to       **int
	}{
		{"maxConcurrent", req.MaxConcurrent, 1, MaxLimitJobs, &l.MaxConcurrent},
		{"maxTimeoutSec", req.MaxTimeoutSec, 1, MaxLimitSeconds, &l.MaxTimeoutSec},
		{"keepSec", req.KeepSec, 0, MaxLimitSeconds, &l.KeepSec},
		{"queueWaitSec", req.QueueWaitSec, 0, MaxLimitSeconds, &l.QueueWaitSec},
	} {
		if f.v == nil {
			continue
		}
		if *f.v != math.Trunc(*f.v) || *f.v < f.min || *f.v > f.max {
			return l, fmt.Sprintf("%s must be a whole number from %d to %d.", f.name, int(f.min), int(f.max))
		}
		n := int(*f.v)
		*f.to = &n
	}
	if v := req.SpentAdjust; v != nil {
		if !monthRe.MatchString(v.Month) || v.USD == nil || math.Abs(*v.USD) > MaxCapUSD {
			return l, fmt.Sprintf("spentAdjust must be a month (YYYY-MM) and usd from -%[1]d to %[1]d.", int(MaxCapUSD))
		}
		l.SpentAdjust = &dash.SpentAdjust{Month: v.Month, USD: *v.USD}
	}
	l.By = strings.TrimSpace(req.By)
	if utf8.RuneCountInString(l.By) > MaxPrioritiesBy {
		return l, fmt.Sprintf("by is at most %d characters.", MaxPrioritiesBy)
	}
	return l, ""
}

// handlePutLimits sets the limits given for one host and keeps its others.
func (s *MemServer) handlePutLimits(w http.ResponseWriter, r *http.Request, id string, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	body, ok := readLimited(w, r, maxLimitsBytes)
	if !ok {
		return
	}
	l, msg := parseLimits(body)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLimitsLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved limits, so nothing changed.")
		return
	}
	next := maps.Clone(s.limits)
	if next == nil {
		next = map[string]HostLimits{}
	}
	at, had := now, next[id]
	l.CapUSD, l.MaxConcurrent = cmp.Or(l.CapUSD, had.CapUSD), cmp.Or(l.MaxConcurrent, had.MaxConcurrent)
	l.MaxTimeoutSec, l.KeepSec = cmp.Or(l.MaxTimeoutSec, had.MaxTimeoutSec), cmp.Or(l.KeepSec, had.KeepSec)
	l.QueueWaitSec, l.SpentAdjust = cmp.Or(l.QueueWaitSec, had.QueueWaitSec), cmp.Or(l.SpentAdjust, had.SpentAdjust)
	l.At = &at
	next[id] = l
	if len(next) > MaxLimitHosts {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%d hosts have limits already, the most there can be.", MaxLimitHosts))
		return
	}
	if s.LimitsFile != "" {
		if err := writeFileAtomic(s.LimitsFile, next); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't save the limits, so nothing changed.")
			return
		}
	}
	s.limits, s.limitsLoaded = next, true
	writeJSON(w, http.StatusOK, l)
}

// loadLimitsLocked reads LimitsFile once. A missing file is no limits; one that can't be read or
// parsed is an error, since a lowered cap must not be forgotten quietly.
func (s *MemServer) loadLimitsLocked() error {
	if s.limitsLoaded {
		return nil
	}
	var l map[string]HostLimits
	if err := readSaved(s.LimitsFile, &l); err != nil {
		return err
	}
	s.limits, s.limitsLoaded = l, true
	return nil
}
