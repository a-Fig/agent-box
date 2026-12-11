package main

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// timingLine is one line saying where a run's time went (#255), from the
// setup in its .meta (box's or boxd's) and the wrapper's .times:
//
//	took 87s: queue 0s · box 31s (new) · sync 12s · command 44s
//
// queue shows only for a queued run, and wait (for the repo box's checkout)
// only when there was one. Sync is making and sending the snapshot (for a
// queued run, only sending it from boxd), checking it out in the box and
// waiting for a new box's network. The total is the sum of the phases, not the wall clock from the call. A phase
// nothing measured shows as ?, and the total then counts only what was
// measured. Empty when nothing was.
func timingLine(meta, times string) string {
	var m jobMeta
	if b, err := base64.StdEncoding.DecodeString(meta); err == nil {
		json.Unmarshal(b, &m)
	}
	f := strings.Fields(times)
	var ms [3]int64
	wrapped := len(f) == 3
	for i := range f {
		n, err := strconv.ParseInt(f[i], 10, 64)
		if err != nil || n < 0 || i > 2 {
			wrapped = false
			break
		}
		ms[i] = n
	}
	if m.Setup == nil && !wrapped {
		return ""
	}
	var parts []string
	var total int64
	partial := false
	add := func(name string, n int64, known bool, note string) {
		if !known {
			parts, partial = append(parts, name+" ?"), true
			return
		}
		total += n
		parts = append(parts, name+" "+msText(n)+note)
	}
	if m.QueuedAt != "" {
		q, qerr := time.Parse(time.RFC3339, m.QueuedAt)
		s, serr := time.Parse(time.RFC3339, m.StartedAt)
		add("queue", s.Sub(q).Milliseconds(), qerr == nil && serr == nil && !s.Before(q), "")
	}
	if m.Setup != nil {
		note := ""
		if m.Setup.Box != "" {
			note = " (" + m.Setup.Box + ")"
		}
		add("box", m.Setup.BoxMs, true, note)
	} else {
		add("box", 0, false, "")
	}
	if wrapped && ms[0] >= 500 {
		add("wait", ms[0], true, "")
	}
	add("sync", ms[1]+syncMs(m.Setup), wrapped && m.Setup != nil, "")
	add("command", ms[2], wrapped, "")
	took := "took " + msText(total)
	if partial {
		took = "took at least " + msText(total)
	}
	return took + ": " + strings.Join(parts, " · ")
}

func syncMs(s *dash.RunSetup) int64 {
	if s == nil {
		return 0
	}
	return s.SyncMs
}

// msText is a duration in milliseconds as elapsed writes it: 0s, 45s, 6m12s.
func msText(ms int64) string { return elapsed(time.Duration(ms) * time.Millisecond) }
