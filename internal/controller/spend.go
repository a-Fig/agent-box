package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
)

// What each cloud host has spent this month, and what runs there now (#874, docs/cloud.md): the
// same rules as controller/src/spend.js, the Cloudflare Worker's. Both are tested against
// docs/protocol/controller-v1/spend-scenario.json.
//
// A host's month is the sum of:
//   - its sources: whoever keeps a count of ended jobs reports it whole, each time, and its last
//     figure holds, since a runner may count a job at its dearest first and lower it later. A runner of its
//     own is one source; where box is the runner, each laptop's file is one.
//   - owed: jobs that ended, or whose laptop went away, that no source has counted yet, at what box
//     said they cost a second.
//   - the jobs running there, which are the queue's started tickets, at the same rate.
//
// When unsure it counts more: the report that comes with a job's start was read a while before, so
// it can only raise its source's figure.

const (
	maxRateUSD    = 1 // a second
	maxSpendSec   = 8 * 24 * 3600
	maxSpendHosts = 64
	maxSources    = 64
	maxSpendCount = 1_000_000

	// A box from before this says nothing of a cloud run's cost, so its runs count at these until a
	// source has counted them: the dearest a cloud host's sizes were on 2026-12-26 (Modal's
	// Sandboxes).
	oldBoxRateUSD    = 1.5 / 3600
	oldBoxGPURateUSD = 2.5 / 3600

	// spendFresh is how long the line leaves out a host for a cap or a count it was last told of.
	// Then a run is offered it again, and its box asks the runner, whose own limits may have changed.
	spendFresh = 15 * time.Minute
)

var sourceRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// SpendReport is POST /v1/hosts/{id}/spend: what one source has counted of a cloud host's month.
// A job's start has it too, with the job's cost.
type SpendReport struct {
	// Source is who counted: "runner", or the ID of the laptop's file where box is the runner.
	Source string `json:"source"`
	// Laptop is the computer's name as its tickets have it, which ties the runs of an older box
	// there to this source. Whole says the source counts every laptop's jobs.
	Laptop string `json:"laptop,omitempty"`
	Whole  bool   `json:"whole,omitempty"`
	Month  string `json:"month"` // YYYY-MM, UTC
	// SpentUSD is the ended jobs' cost, without the owner's correction. Running is how many jobs
	// it knows of that aren't in it yet.
	SpentUSD float64 `json:"spentUSD"`
	Running  int     `json:"running"`
	// CapUSD and MaxConcurrent are the runner's own, which hold where the owner set none here.
	CapUSD        float64 `json:"capUSD"`
	MaxConcurrent int     `json:"maxConcurrent"`
	// AdjustUSD is a correction the source holds itself, for a month the owner set none for here.
	AdjustUSD float64 `json:"adjustUSD,omitempty"`
	// Jobs is ended jobs that SpentUSD has, by their tickets.
	Jobs []string `json:"jobs,omitempty"`
	// RateUSD is what the job starting costs a second, and MaxSec the longest it can.
	RateUSD float64 `json:"rateUSD,omitempty"`
	MaxSec  int     `json:"maxSec,omitempty"`
}

// ticketCost is a cloud run's cost, on its started ticket.
type ticketCost struct {
	Source  string  `json:"source,omitempty"`
	Laptop  string  `json:"laptop,omitempty"`
	RateUSD float64 `json:"rateUSD"`
	MaxSec  int     `json:"maxSec"`
}

// at is what a started ticket has cost by now.
func (c *ticketCost) at(started, now time.Time) float64 {
	return c.RateUSD * min(max(0, now.Sub(started).Seconds()), float64(c.MaxSec))
}

// owedJob is an ended job that no source has counted yet.
type owedJob struct {
	Job    string    `json:"job"`
	Source string    `json:"source,omitempty"`
	Laptop string    `json:"laptop,omitempty"`
	USD    float64   `json:"usd"`
	At     time.Time `json:"at"`
}

// sourceSpend is one source's last report.
type sourceSpend struct {
	USD       float64 `json:"usd"`
	AdjustUSD float64 `json:"adjustUSD,omitempty"`
}

// hostSpend is one cloud host's month, as SpendFile keeps it.
type hostSpend struct {
	Month         string                 `json:"month"`
	Sources       map[string]sourceSpend `json:"sources"`
	Owed          []owedJob              `json:"owed,omitempty"`
	CapUSD        float64                `json:"capUSD"`
	MaxConcurrent int                    `json:"maxConcurrent"`
	At            time.Time              `json:"at"` // the last report, or refused start (spendFresh)
}

func monthOf(t time.Time) string { return t.UTC().Format("2006-01") }

func roundUSD(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// checkReport returns the message for a 400, or "". starting: it comes with a job's start.
func checkReport(r *SpendReport, starting bool) string {
	jobsOK := len(r.Jobs) <= maxCheckJobs && !slices.ContainsFunc(r.Jobs, func(j string) bool { return !ticketJobRe.MatchString(j) })
	if !sourceRe.MatchString(r.Source) || utf8.RuneCountInString(r.Laptop) > maxTicketAgent || !monthRe.MatchString(r.Month) ||
		r.SpentUSD < 0 || r.SpentUSD > MaxCapUSD || r.CapUSD < 0 || r.CapUSD > MaxCapUSD || math.Abs(r.AdjustUSD) > MaxCapUSD ||
		r.Running < 0 || r.Running > maxSpendCount || r.MaxConcurrent < 0 || r.MaxConcurrent > maxSpendCount || !jobsOK {
		return "A spend report needs source, month and spentUSD, and optionally laptop, whole, running, capUSD, maxConcurrent, adjustUSD and jobs."
	}
	if starting && (r.RateUSD < 0 || r.RateUSD > maxRateUSD || r.MaxSec < 1 || r.MaxSec > maxSpendSec) {
		return "A job's start needs rateUSD, what it costs a second, and maxSec, the longest it can cost that."
	}
	return ""
}

// oldBoxCost is what a run from a box from before this is taken to cost.
func oldBoxCost(t *ticket, l HostLimits) *ticketCost {
	sec := t.TimeoutSec
	if sec == 0 && l.MaxTimeoutSec != nil {
		sec = *l.MaxTimeoutSec
	}
	c := &ticketCost{Laptop: t.Agent.Host, RateUSD: oldBoxRateUSD, MaxSec: cmp.Or(sec, 24*3600) + 600}
	if t.GPU {
		c.RateUSD = oldBoxGPURateUSD
	}
	return c
}

// spendEntryLocked is the host's entry for this month: a new month starts from nothing.
func (s *MemServer) spendEntryLocked(id string, now time.Time) *hostSpend {
	month := monthOf(now)
	e := s.spend[id]
	if e == nil {
		e = &hostSpend{Month: month}
		if s.spend == nil {
			s.spend = map[string]*hostSpend{}
		}
		s.spend[id] = e
	}
	if e.Month != month {
		e.Month, e.Sources = month, nil
		e.Owed = slices.DeleteFunc(e.Owed, func(o owedJob) bool { return monthOf(o.At) != month })
	}
	if e.Sources == nil {
		e.Sources = map[string]sourceSpend{}
	}
	return e
}

// takeReportLocked takes a report in, and returns the message for a 400, or "". starting: it came
// with a job's start.
func (s *MemServer) takeReportLocked(id string, r SpendReport, starting bool, now time.Time) string {
	if s.spend[id] == nil && len(s.spend) >= maxSpendHosts {
		return "Too many hosts have a spend."
	}
	e := s.spendEntryLocked(id, now)
	if _, ok := e.Sources[r.Source]; !ok && len(e.Sources) >= maxSources {
		return "Too many sources count this host's spend."
	}
	e.CapUSD, e.MaxConcurrent, e.At = r.CapUSD, r.MaxConcurrent, now
	if r.Month != e.Month {
		return "" // read just before a month's end, or by a wrong clock
	}
	n := sourceSpend{USD: r.SpentUSD, AdjustUSD: r.AdjustUSD}
	if starting {
		n.USD = max(n.USD, e.Sources[r.Source].USD)
	}
	e.Sources[r.Source] = n
	// The report has the jobs it names. With none running there, it has every one of its own, except
	// one that came and went since a start's report was read.
	e.Owed = slices.DeleteFunc(e.Owed, func(o owedJob) bool {
		its := r.Whole || o.Source == r.Source || o.Source == "" && o.Laptop == r.Laptop
		return slices.Contains(r.Jobs, o.Job) || !starting && r.Running == 0 && its
	})
	return ""
}

// oweLocked counts a started ticket that ended at the time at, until a source has it.
func (s *MemServer) oweLocked(t *ticket, at, now time.Time) {
	e := s.spendEntryLocked(t.Host, now)
	if monthOf(at) != e.Month {
		return
	}
	e.Owed = slices.DeleteFunc(e.Owed, func(o owedJob) bool { return o.Job == t.Job })
	e.Owed = append(e.Owed, owedJob{Job: t.Job, Source: t.Spend.Source, Laptop: t.Spend.Laptop, USD: roundUSD(t.Spend.at(*t.StartedAt, at)), At: at})
}

// spendLocked is the host's month as pages and box show it; false before anything is known of it.
func (s *MemServer) spendLocked(id string, now time.Time) (dash.CloudSpend, bool) {
	var v dash.CloudSpend
	running := 0.0
	for _, t := range s.queue {
		if t.State == TicketStarted && t.Host == id && t.Spend != nil {
			v.Running++
			running += t.Spend.at(*t.StartedAt, now)
		}
	}
	if s.spend[id] == nil && v.Running == 0 {
		return v, false
	}
	e, l := s.spendEntryLocked(id, now), s.limits[id]
	v.Month, v.CapUSD, v.MaxConcurrent = e.Month, e.CapUSD, e.MaxConcurrent
	if l.CapUSD != nil {
		v.CapUSD = *l.CapUSD
	}
	if l.MaxConcurrent != nil {
		v.MaxConcurrent = *l.MaxConcurrent
	}
	spent := 0.0
	for _, source := range slices.Sorted(maps.Keys(e.Sources)) {
		spent += e.Sources[source].USD
		v.AdjustUSD += e.Sources[source].AdjustUSD
	}
	if a := l.SpentAdjust; a != nil && a.Month == e.Month {
		v.AdjustUSD = a.USD
	}
	spent += v.AdjustUSD
	for _, o := range e.Owed {
		spent += o.USD
	}
	// What the settled spend can't absorb of a correction comes off the running jobs'.
	v.SpentUSD, v.RunningUSD = roundUSD(max(0, spent)), roundUSD(max(0, running+min(0, spent)))
	return v, true
}

// refusesLocked is why the host takes no new job, both "" when it does.
func (s *MemServer) refusesLocked(id string, now time.Time) (why, msg string) {
	v, _ := s.spendLocked(id, now)
	switch {
	case v.CapUSD > 0 && v.SpentUSD+v.RunningUSD >= v.CapUSD:
		return WhyCap, fmt.Sprintf("It reached its monthly cap (~$%.2f of $%.2f).", v.SpentUSD+v.RunningUSD, v.CapUSD)
	case v.MaxConcurrent > 0 && v.Running >= v.MaxConcurrent:
		return WhyBusy, fmt.Sprintf("It runs all the jobs it may at once (%d of %d).", v.Running, v.MaxConcurrent)
	}
	return "", ""
}

// allSpendLocked is GET /v1/fleet's spend: every host whose month a source counts. With none, only
// runs of boxes from before this are known, and the figure would be too low to show.
func (s *MemServer) allSpendLocked(now time.Time) map[string]dash.CloudSpend {
	out := map[string]dash.CloudSpend{}
	for id := range s.spend {
		if v, ok := s.spendLocked(id, now); ok && len(s.spend[id].Sources) > 0 {
			out[id] = v
		}
	}
	return out
}

// startCloudLocked checks a cloud host's cap and jobs at once and gives the ticket its cost, in the
// one request that starts it, so two laptops can't both take the last place. A refusal is the
// status, code and message to answer.
func (s *MemServer) startCloudLocked(t *ticket, r *SpendReport, now time.Time) (status int, code, msg string) {
	cost := oldBoxCost(t, s.limits[t.Host])
	if r != nil {
		msg := checkReport(r, true)
		if msg == "" {
			msg = s.takeReportLocked(t.Host, *r, true, now)
		}
		if msg != "" {
			return http.StatusBadRequest, "bad_request", msg
		}
		cost = &ticketCost{Source: r.Source, Laptop: r.Laptop, RateUSD: r.RateUSD, MaxSec: r.MaxSec}
	}
	if why, msg := s.refusesLocked(t.Host, now); why != "" {
		s.spendEntryLocked(t.Host, now).At = now
		return http.StatusConflict, why, msg
	}
	t.Spend = cost
	return 0, "", ""
}

// handleSpend takes what box or a runner has counted, and answers the host's month.
func (s *MemServer) handleSpend(w http.ResponseWriter, r *http.Request, id string, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	body, ok := readLimited(w, r, maxTicketBytes)
	if !ok {
		return
	}
	var req SpendReport
	if json.Unmarshal(body, &req) != nil {
		req = SpendReport{} // which checkReport refuses
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(err error) bool {
		if err != nil {
			s.queueLoaded, s.spendLoaded = false, false
			writeError(w, http.StatusInternalServerError, "internal", queueUnread)
		}
		return err != nil
	}
	if fail(s.loadQueueLocked(now)) || fail(s.loadLimitsLocked()) {
		return
	}
	msg := checkReport(&req, false)
	if msg == "" {
		msg = s.takeReportLocked(id, req, false, now)
	}
	if msg != "" {
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return
	}
	// A job that is counted has ended, even if the request that said so was lost.
	for _, job := range req.Jobs {
		if t := s.ticketLocked(job); t != nil && t.State == TicketStarted && t.Host == id {
			s.dropLocked(job)
		}
	}
	if fail(s.saveQueueLocked()) {
		return
	}
	v, _ := s.spendLocked(id, now)
	writeJSON(w, http.StatusOK, v)
}
