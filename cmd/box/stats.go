package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// box stats (#916): summarizes the laptop's local telemetry flight recorder
// into a Performance, Agent Experience (AX), and Result Delivery report.

type localStats struct {
	Days       int            `json:"days"`
	Since      time.Time      `json:"since"`
	Until      time.Time      `json:"until"`
	RepoFilter string         `json:"repo,omitempty"`
	Events     int            `json:"events"`
	Sessions   int            `json:"sessions"`
	Clients    map[string]int `json:"clients,omitempty"`

	Runs     runSetupStats `json:"runs"`
	Phases   []phaseStats  `json:"phases,omitempty"`
	AX       axStats       `json:"ax"`
	Delivery deliveryStats `json:"delivery"`
}

type phaseStats struct {
	Name    string `json:"name"`
	Count   int    `json:"count"`
	P50Ms   int64  `json:"p50Ms"`
	P90Ms   int64  `json:"p90Ms"`
	TotalMs int64  `json:"totalMs"`
}

type runSetupStats struct {
	Total       int            `json:"total"`
	Started     int            `json:"started"`
	Queued      int            `json:"queued"`
	Refused     int            `json:"refused"`
	Errors      int            `json:"errors"`
	Fallbacks   int            `json:"fallbacks,omitempty"`
	IncEligible int            `json:"incEligible,omitempty"`
	IncHits     int            `json:"incHits,omitempty"`
	BundleBytes int64          `json:"bundleBytes,omitempty"`
	SentBytes   int64          `json:"sentBytes,omitempty"`
	SavedBytes  int64          `json:"savedBytes,omitempty"`
	ByHost      []hostRunStats `json:"byHost,omitempty"`
	ByRepo      []repoRunStats `json:"byRepo,omitempty"`
	FailCauses  map[string]int `json:"failCauses,omitempty"`
}

type hostRunStats struct {
	Host       string `json:"host"`
	Kind       string `json:"kind"`
	Runs       int    `json:"runs"`
	Started    int    `json:"started"`
	Queued     int    `json:"queued"`
	Refused    int    `json:"refused"`
	Errors     int    `json:"errors"`
	SetupP50Ms int64  `json:"setupP50Ms"`
	SetupP90Ms int64  `json:"setupP90Ms"`
}

type repoRunStats struct {
	Repo           string `json:"repo"`
	Runs           int    `json:"runs"`
	IncHits        int    `json:"incHits"`
	BundleP50Bytes int64  `json:"bundleP50Bytes"`
	SentP50Bytes   int64  `json:"sentP50Bytes"`
	SnapshotP50Ms  int64  `json:"snapshotP50Ms"`
	UploadP50Ms    int64  `json:"uploadP50Ms"`
}

type axStats struct {
	TotalCalls int             `json:"totalCalls"`
	ErrorCalls int             `json:"errorCalls"`
	ByTool     []toolCallStats `json:"byTool,omitempty"`
	ErrKinds   map[string]int  `json:"errKinds,omitempty"`
	Waste      axWaste         `json:"waste"`
}

type toolCallStats struct {
	Name           string `json:"name"`
	Calls          int    `json:"calls"`
	Errors         int    `json:"errors"`
	DurP50Ms       int64  `json:"durP50Ms"`
	DurP90Ms       int64  `json:"durP90Ms"`
	RespP50Bytes   int64  `json:"respP50Bytes"`
	RespP90Bytes   int64  `json:"respP90Bytes"`
	RespTotalBytes int64  `json:"respTotalBytes"`
}

type axWaste struct {
	ValidationErrors int `json:"validationErrors"`
	RedundantPolls   int `json:"redundantPolls"`
	PostPushRereads  int `json:"postPushRereads"`
	LogPages         int `json:"logPages"`
	SafetyNetFires   int `json:"safetyNetFires"`
	ClientCancelled  int `json:"clientCancelled"`
}

type deliveryStats struct {
	Total            int            `json:"total"`
	ByMethod         map[string]int `json:"byMethod,omitempty"`
	ByState          map[string]int `json:"byState,omitempty"`
	Digest           map[string]int `json:"digest,omitempty"`
	AsyncCount       int            `json:"asyncCount,omitempty"`
	DeliveryP50Ms    int64          `json:"deliveryP50Ms,omitempty"`
	DeliveryP90Ms    int64          `json:"deliveryP90Ms,omitempty"`
	BusyPollsTotal   int            `json:"busyPollsTotal,omitempty"`
	SendRetriesTotal int            `json:"sendRetriesTotal,omitempty"`
	BatchedTotal     int            `json:"batchedTotal,omitempty"`
	SupersededTotal  int            `json:"supersededTotal,omitempty"`
}

func runStats(a *App, args []string) int {
	fs := flag.NewFlagSet("box stats", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { fmt.Fprint(a.Err, commandUsage("stats")) }
	days := fs.Int("days", 7, "how many days of local telemetry to summarize (1-365)")
	repo := fs.String("repo", "", "filter runs to this repo short name")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := parseInterspersed(fs, args); err != nil || fs.NArg() != 0 {
		return badUsage(fs, err)
	}
	if *days < 1 || *days > 365 {
		fmt.Fprintln(a.Err, "box: --days must be between 1 and 365")
		return 2
	}
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	until := now().UTC()
	since := until.Add(-time.Duration(*days) * 24 * time.Hour)
	events, err := readTelemetry(a.telemetryDir(), since, until)
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	st := buildStats(events, *days, strings.TrimSpace(*repo), since, until)
	if *asJSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(st); err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			return 1
		}
		return 0
	}
	writeLocalStats(a.Out, st, a.telemetryDir(), a.telemetryOff())
	return 0
}

func buildStats(events []telemetryEvent, days int, repoFilter string, since, until time.Time) localStats {
	st := localStats{
		Days:       days,
		Since:      since,
		Until:      until,
		RepoFilter: repoFilter,
		Clients:    map[string]int{},
		Runs:       runSetupStats{FailCauses: map[string]int{}},
		AX:         axStats{ErrKinds: map[string]int{}},
		Delivery:   deliveryStats{ByMethod: map[string]int{}, ByState: map[string]int{}, Digest: map[string]int{}},
	}
	sessions := map[string]bool{}
	phaseOrder := []string{"route", "wake", "snapshot", "inc-check", "upload", "box", "setup-total", "queue", "lock-wait", "sync", "command"}
	phaseSamples := map[string][]int64{}

	type hostAcc struct {
		hostRunStats
		setups []int64
	}
	hosts := map[string]*hostAcc{}

	type repoAcc struct {
		repoRunStats
		bundles, sents, snaps, uploads []int64
	}
	repos := map[string]*repoAcc{}

	type toolAcc struct {
		toolCallStats
		durs, resps []int64
	}
	tools := map[string]*toolAcc{}

	var asyncDeliv []int64

	// If filtering by repo, keep the attemptIds/jobs belonging to that repo so
	// tool and delivery stats can still be narrowed cleanly.
	matchAttempt := map[string]bool{}
	matchJob := map[string]bool{}
	if repoFilter != "" {
		for _, ev := range events {
			if ev.Type == evRunSetup && ev.Setup != nil && strings.EqualFold(ev.Setup.Repo, repoFilter) {
				if ev.AttemptID != "" {
					matchAttempt[ev.AttemptID] = true
				}
				if ev.Job != "" {
					matchJob[ev.Job] = true
				}
			}
		}
	}

	matchesFilter := func(ev telemetryEvent) bool {
		if repoFilter == "" {
			return true
		}
		if ev.Type == evRunSetup && ev.Setup != nil {
			return strings.EqualFold(ev.Setup.Repo, repoFilter)
		}
		return (ev.AttemptID != "" && matchAttempt[ev.AttemptID]) || (ev.Job != "" && matchJob[ev.Job])
	}

	for _, ev := range events {
		if !matchesFilter(ev) {
			continue
		}
		st.Events++
		if ev.Session != "" {
			sessions[ev.Session] = true
		}
		if ev.Client != "" {
			st.Clients[ev.Client]++
		}
		switch ev.Type {
		case evRunSetup:
			if ev.Setup == nil {
				continue
			}
			s := ev.Setup
			if !s.QueuedStart {
				st.Runs.Total++
				switch s.Outcome {
				case "started":
					st.Runs.Started++
				case "queued":
					st.Runs.Queued++
				case "refused":
					st.Runs.Refused++
				default:
					st.Runs.Errors++
				}
			}
			st.Runs.Fallbacks += s.Fallbacks
			if s.SentBytes > 0 {
				if s.BundleBytes >= jobrun.HistoryMin || s.IncHit {
					st.Runs.IncEligible++
					if s.IncHit {
						st.Runs.IncHits++
					}
				}
				if s.BundleBytes > 0 {
					st.Runs.BundleBytes += s.BundleBytes
					st.Runs.SentBytes += s.SentBytes
					if s.BundleBytes > s.SentBytes {
						st.Runs.SavedBytes += s.BundleBytes - s.SentBytes
					}
				}
			}
			if s.RouteMs > 0 {
				phaseSamples["route"] = append(phaseSamples["route"], s.RouteMs)
			}
			if s.WakeMs > 0 {
				phaseSamples["wake"] = append(phaseSamples["wake"], s.WakeMs)
			}
			if s.SnapshotMs > 0 {
				phaseSamples["snapshot"] = append(phaseSamples["snapshot"], s.SnapshotMs)
			}
			if s.IncCheckMs > 0 {
				phaseSamples["inc-check"] = append(phaseSamples["inc-check"], s.IncCheckMs)
			}
			if s.UploadMs > 0 {
				phaseSamples["upload"] = append(phaseSamples["upload"], s.UploadMs)
			}
			if s.BoxMs > 0 {
				phaseSamples["box"] = append(phaseSamples["box"], s.BoxMs)
			}
			if s.TotalSetupMs > 0 && (s.Outcome == "started" || s.Outcome == "queued") {
				phaseSamples["setup-total"] = append(phaseSamples["setup-total"], s.TotalSetupMs)
			}
			if s.Outcome == "refused" || s.Outcome == "error" {
				cause := s.Outcome
				if s.FailPhase != "" {
					cause += ":" + s.FailPhase
				}
				if s.Why != "" {
					cause += " (" + s.Why + ")"
				}
				st.Runs.FailCauses[cause]++
			}
			if s.Host != "" {
				h := hosts[s.Host]
				if h == nil {
					h = &hostAcc{hostRunStats: hostRunStats{Host: s.Host, Kind: cmp.Or(s.HostKind, "incus")}}
					hosts[s.Host] = h
				}
				h.Runs++
				switch s.Outcome {
				case "started":
					h.Started++
				case "queued":
					h.Queued++
				case "refused":
					h.Refused++
				default:
					h.Errors++
				}
				if s.Outcome == "started" || s.Outcome == "queued" {
					h.setups = append(h.setups, s.TotalSetupMs)
				}
			}
			if s.Repo != "" {
				r := repos[s.Repo]
				if r == nil {
					r = &repoAcc{repoRunStats: repoRunStats{Repo: s.Repo}}
					repos[s.Repo] = r
				}
				if !s.QueuedStart {
					r.Runs++
				}
				if s.IncHit {
					r.IncHits++
				}
				if s.SentBytes > 0 && s.BundleBytes > 0 {
					r.bundles = append(r.bundles, s.BundleBytes)
					r.sents = append(r.sents, s.SentBytes)
				}
				if s.SnapshotMs > 0 {
					r.snaps = append(r.snaps, s.SnapshotMs)
				}
				if s.UploadMs > 0 {
					r.uploads = append(r.uploads, s.UploadMs)
				}
			}

		case evTool:
			if ev.Tool == nil {
				continue
			}
			t := ev.Tool
			st.AX.TotalCalls++
			if t.IsError {
				st.AX.ErrorCalls++
			}
			if t.ErrKind != "" {
				st.AX.ErrKinds[t.ErrKind]++
				if t.ErrKind == "validation" || t.ErrKind == "secret_env" {
					st.AX.Waste.ValidationErrors++
				}
			}
			if t.RedundantPoll {
				st.AX.Waste.RedundantPolls++
			}
			if t.PostPushReread {
				st.AX.Waste.PostPushRereads++
			}
			if t.Name == "box_job" && t.JobMode == "page" {
				st.AX.Waste.LogPages++
			}
			if t.SafetyNet {
				st.AX.Waste.SafetyNetFires++
			}
			if t.ClientCancelled {
				st.AX.Waste.ClientCancelled++
			}
			ta := tools[t.Name]
			if ta == nil {
				ta = &toolAcc{toolCallStats: toolCallStats{Name: t.Name}}
				tools[t.Name] = ta
			}
			ta.Calls++
			if t.IsError {
				ta.Errors++
			}
			ta.durs = append(ta.durs, t.DurMs)
			ta.resps = append(ta.resps, int64(t.RespBytes))
			ta.RespTotalBytes += int64(t.RespBytes)

		case evDelivery:
			if ev.Delivery == nil {
				continue
			}
			d := ev.Delivery
			st.Delivery.Total++
			if d.Method != "" {
				st.Delivery.ByMethod[d.Method]++
			}
			if d.State != "" {
				st.Delivery.ByState[d.State]++
			}
			if d.Digest != "" && d.Method != "cancelled" && d.Method != "superseded" {
				st.Delivery.Digest[d.Digest]++
			}
			st.Delivery.BusyPollsTotal += d.BusyPolls
			st.Delivery.SendRetriesTotal += d.SendRetries
			st.Delivery.BatchedTotal += d.Batched
			st.Delivery.SupersededTotal += d.Superseded
			if d.EndedToDeliveredMs > 0 && d.Method != "inline" && d.Method != "cancelled" {
				asyncDeliv = append(asyncDeliv, d.EndedToDeliveredMs)
			}
			if d.QueueMs != nil {
				phaseSamples["queue"] = append(phaseSamples["queue"], *d.QueueMs)
			}
			if d.WaitMs != nil {
				phaseSamples["lock-wait"] = append(phaseSamples["lock-wait"], *d.WaitMs)
			}
			if d.SyncMs != nil {
				phaseSamples["sync"] = append(phaseSamples["sync"], *d.SyncMs)
			}
			if d.CommandMs != nil {
				phaseSamples["command"] = append(phaseSamples["command"], *d.CommandMs)
			}
		}
	}

	st.Sessions = len(sessions)
	for _, name := range phaseOrder {
		ds := phaseSamples[name]
		if len(ds) == 0 {
			continue
		}
		var total int64
		for _, v := range ds {
			total += v
		}
		st.Phases = append(st.Phases, phaseStats{
			Name:    name,
			Count:   len(ds),
			P50Ms:   pctInt64(ds, 50),
			P90Ms:   pctInt64(ds, 90),
			TotalMs: total,
		})
	}
	for _, h := range hosts {
		h.SetupP50Ms = pctInt64(h.setups, 50)
		h.SetupP90Ms = pctInt64(h.setups, 90)
		st.Runs.ByHost = append(st.Runs.ByHost, h.hostRunStats)
	}
	slices.SortFunc(st.Runs.ByHost, func(a, b hostRunStats) int {
		if c := cmp.Compare(b.Runs, a.Runs); c != 0 {
			return c
		}
		return strings.Compare(a.Host, b.Host)
	})
	for _, r := range repos {
		r.BundleP50Bytes = pctInt64(r.bundles, 50)
		r.SentP50Bytes = pctInt64(r.sents, 50)
		r.SnapshotP50Ms = pctInt64(r.snaps, 50)
		r.UploadP50Ms = pctInt64(r.uploads, 50)
		st.Runs.ByRepo = append(st.Runs.ByRepo, r.repoRunStats)
	}
	slices.SortFunc(st.Runs.ByRepo, func(a, b repoRunStats) int {
		if c := cmp.Compare(b.SentP50Bytes, a.SentP50Bytes); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Runs, a.Runs); c != 0 {
			return c
		}
		return strings.Compare(a.Repo, b.Repo)
	})
	for _, t := range tools {
		t.DurP50Ms = pctInt64(t.durs, 50)
		t.DurP90Ms = pctInt64(t.durs, 90)
		t.RespP50Bytes = pctInt64(t.resps, 50)
		t.RespP90Bytes = pctInt64(t.resps, 90)
		st.AX.ByTool = append(st.AX.ByTool, t.toolCallStats)
	}
	slices.SortFunc(st.AX.ByTool, func(a, b toolCallStats) int {
		if c := cmp.Compare(b.Calls, a.Calls); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(asyncDeliv) > 0 {
		st.Delivery.AsyncCount = len(asyncDeliv)
		st.Delivery.DeliveryP50Ms = pctInt64(asyncDeliv, 50)
		st.Delivery.DeliveryP90Ms = pctInt64(asyncDeliv, 90)
	}
	if len(st.Runs.FailCauses) == 0 {
		st.Runs.FailCauses = nil
	}
	if len(st.AX.ErrKinds) == 0 {
		st.AX.ErrKinds = nil
	}
	if len(st.Delivery.ByMethod) == 0 {
		st.Delivery.ByMethod = nil
	}
	if len(st.Delivery.ByState) == 0 {
		st.Delivery.ByState = nil
	}
	if len(st.Delivery.Digest) == 0 {
		st.Delivery.Digest = nil
	}
	if len(st.Clients) == 0 {
		st.Clients = nil
	}
	return st
}

func pctInt64(vals []int64, p float64) int64 {
	if len(vals) == 0 {
		return 0
	}
	s := slices.Clone(vals)
	slices.Sort(s)
	idx := max(int(math.Ceil(p/100*float64(len(s))))-1, 0)
	return s[idx]
}

func writeLocalStats(out io.Writer, st localStats, dir string, off bool) {
	scope := fmt.Sprintf("last %dd", st.Days)
	if st.RepoFilter != "" {
		scope += ", repo " + st.RepoFilter
	}
	fmt.Fprintf(out, "Local box stats (%s): %d events across %d sessions\n", scope, st.Events, st.Sessions)
	if off {
		fmt.Fprintln(out, "Note: BOX_TELEMETRY is off on this machine, so no new events are being recorded.")
	}
	if st.Events == 0 {
		if dir != "" {
			fmt.Fprintf(out, "No local telemetry events in %s yet.\n", dir)
		} else {
			fmt.Fprintln(out, "No local telemetry events recorded yet.")
		}
		return
	}

	if st.Runs.Total > 0 {
		fmt.Fprintf(out, "\nRuns & setup (%d attempts: %d started, %d queued, %d refused, %d errors",
			st.Runs.Total, st.Runs.Started, st.Runs.Queued, st.Runs.Refused, st.Runs.Errors)
		if st.Runs.Fallbacks > 0 {
			fmt.Fprintf(out, ", %d host fallbacks", st.Runs.Fallbacks)
		}
		fmt.Fprintln(out, ")")
		if st.Runs.BundleBytes > 0 {
			line := fmt.Sprintf("  Bundles: %s sent of %s full", formatBytes(st.Runs.SentBytes), formatBytes(st.Runs.BundleBytes))
			if st.Runs.SavedBytes > 0 {
				line += fmt.Sprintf(" (saved %s)", formatBytes(st.Runs.SavedBytes))
			}
			if st.Runs.IncEligible > 0 {
				line += fmt.Sprintf(" · incremental hit %d/%d (%d%%)", st.Runs.IncHits, st.Runs.IncEligible, st.Runs.IncHits*100/st.Runs.IncEligible)
			}
			fmt.Fprintln(out, line)
		}
		if len(st.Phases) > 0 {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "  PHASE\tN\tP50\tP90\tTOTAL")
			for _, p := range st.Phases {
				fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%s\n", p.Name, p.Count, fmtMs(p.P50Ms), fmtMs(p.P90Ms), fmtMs(p.TotalMs))
			}
			tw.Flush()
		}
		if len(st.Runs.ByHost) > 0 {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "\n  HOST\tKIND\tRUNS\tSTARTED\tQUEUED\tREFUSED\tERR\tSETUP P50\tSETUP P90")
			for _, h := range st.Runs.ByHost {
				fmt.Fprintf(tw, "  %s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n",
					h.Host, h.Kind, h.Runs, h.Started, h.Queued, h.Refused, h.Errors, fmtMs(h.SetupP50Ms), fmtMs(h.SetupP90Ms))
			}
			tw.Flush()
		}
		if len(st.Runs.ByRepo) > 0 {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "\n  REPO\tRUNS\tBUNDLE P50\tSENT P50\tINC HITS\tSNAP P50\tUPLOAD P50")
			for i, r := range st.Runs.ByRepo {
				if i >= 10 {
					break
				}
				fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%d\t%s\t%s\n",
					r.Repo, r.Runs, formatBytes(r.BundleP50Bytes), formatBytes(r.SentP50Bytes), r.IncHits, fmtMs(r.SnapshotP50Ms), fmtMs(r.UploadP50Ms))
			}
			tw.Flush()
		}
		if len(st.Runs.FailCauses) > 0 {
			fmt.Fprintln(out, "\n  Top refusal/error causes: "+formatTopCounts(st.Runs.FailCauses, 6))
		}
	}

	if st.AX.TotalCalls > 0 {
		errPct := st.AX.ErrorCalls * 100 / st.AX.TotalCalls
		fmt.Fprintf(out, "\nAgent experience (%d MCP calls, %d errors / %d%%)\n", st.AX.TotalCalls, st.AX.ErrorCalls, errPct)
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  TOOL\tCALLS\tERR\tDUR P50\tDUR P90\tRESP P50\tRESP P90\tCONTEXT TOTAL")
		for _, t := range st.AX.ByTool {
			fmt.Fprintf(tw, "  %s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\n",
				t.Name, t.Calls, t.Errors, fmtMs(t.DurP50Ms), fmtMs(t.DurP90Ms),
				formatBytes(t.RespP50Bytes), formatBytes(t.RespP90Bytes), formatBytes(t.RespTotalBytes))
		}
		tw.Flush()
		w := st.AX.Waste
		fmt.Fprintf(out, "  Waste signals: %d validation/secret errors · %d redundant box_job polls · %d post-push re-reads · %d log pages · %d safety-net fires · %d client-cancelled calls\n",
			w.ValidationErrors, w.RedundantPolls, w.PostPushRereads, w.LogPages, w.SafetyNetFires, w.ClientCancelled)
		if len(st.AX.ErrKinds) > 0 {
			fmt.Fprintln(out, "  Error kinds: "+formatTopCounts(st.AX.ErrKinds, 8))
		}
	}

	if st.Delivery.Total > 0 {
		fmt.Fprintf(out, "\nResult delivery (%d results)\n", st.Delivery.Total)
		if len(st.Delivery.ByMethod) > 0 {
			fmt.Fprintln(out, "  Methods: "+formatTopCounts(st.Delivery.ByMethod, 10))
		}
		if len(st.Delivery.ByState) > 0 {
			fmt.Fprintln(out, "  States:  "+formatTopCounts(st.Delivery.ByState, 10))
		}
		if st.Delivery.AsyncCount > 0 {
			fmt.Fprintf(out, "  Async ended->delivered (%d): p50 %s · p90 %s\n",
				st.Delivery.AsyncCount, fmtMs(st.Delivery.DeliveryP50Ms), fmtMs(st.Delivery.DeliveryP90Ms))
		}
		if st.Delivery.BusyPollsTotal > 0 || st.Delivery.SendRetriesTotal > 0 || st.Delivery.BatchedTotal > 0 || st.Delivery.SupersededTotal > 0 {
			fmt.Fprintf(out, "  Push details: %d busy-thread polls · %d send retries · %d batched · %d superseded\n",
				st.Delivery.BusyPollsTotal, st.Delivery.SendRetriesTotal, st.Delivery.BatchedTotal, st.Delivery.SupersededTotal)
		}
		if len(st.Delivery.Digest) > 0 {
			fmt.Fprintln(out, "  Digests: "+formatTopCounts(st.Delivery.Digest, 6))
		}
	}
}

func fmtMs(ms int64) string {
	if ms <= 0 {
		return "0ms"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return elapsed(time.Duration(ms) * time.Millisecond)
}

func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKiB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1fMiB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.2fGiB", float64(n)/(1024*1024*1024))
	}
}

func formatTopCounts(m map[string]int, limit int) string {
	type kv struct {
		k string
		v int
	}
	var pairs []kv
	for k, v := range m {
		pairs = append(pairs, kv{k, v})
	}
	slices.SortFunc(pairs, func(a, b kv) int {
		if c := cmp.Compare(b.v, a.v); c != 0 {
			return c
		}
		return strings.Compare(a.k, b.k)
	})
	if limit > 0 && len(pairs) > limit {
		pairs = pairs[:limit]
	}
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = fmt.Sprintf("%s=%d", p.k, p.v)
	}
	return strings.Join(parts, ", ")
}
