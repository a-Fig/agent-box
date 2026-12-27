package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// A cloud host's month of spend and its running jobs are the fleet controller's, one count for every
// laptop and every kind of host (#874, docs/cloud.md). box tells it what the runner has counted at
// each probe, uses the controller's answer in place of the runner's own figures, and starts a job
// only once the controller has checked the cap and the jobs at once, and counted it.
//
// Without a controller, or with one from before this, the runner's own count holds.

const spendUnknown = "can't confirm its spend: the fleet controller didn't answer"

// spendCount is what a job's start on a host the controller counts is made from.
type spendCount struct {
	report  controller.SpendReport
	keepSec int
}

// reportSpend tells the controller what the runner counted, and that the job of the ticket ended is
// in it, unless ended is "". Both results are nil when the controller doesn't count.
func (c *cloudHost) reportSpend(ctx context.Context, p cloudProbeResponse, ended string) (*spendCount, *dash.CloudSpend, error) {
	client, err := c.app.configuredControllerClient()
	if err != nil {
		return nil, nil, err
	}
	b := p.Budget
	if client == nil || b == nil {
		return nil, nil, nil
	}
	r := controller.SpendReport{Source: "runner", Whole: true, Month: b.Month, Running: p.Running, CapUSD: b.CapUSD, MaxConcurrent: p.MaxConcurrent}
	if c.sandbox != nil {
		r.Whole, r.Laptop = false, thisLaptop()
		if r.Source, err = c.sandbox.source(ctx); err != nil {
			return nil, nil, err
		}
	}
	// The correction is the controller's to add: the owner's there, or else the runner's.
	if adj := p.SpentAdjust; adj != nil && adj.Month == b.Month {
		r.AdjustUSD = adj.USD
	}
	r.SpentUSD = max(0, b.SpentUSD-r.AdjustUSD)
	if b.SettledUSD != nil {
		r.SpentUSD = *b.SettledUSD
	}
	if ended != "" {
		r.Jobs = []string{ended}
	}
	if r.Running == 0 && b.RunningUSD > 0 { // Modal's runner hasn't put an ended job's cost in its spend yet
		r.Running, r.Jobs = 1, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cloudUsageTimeout)
	defer cancel()
	v, err := client.ReportSpend(ctx, notesID(c.host.Name, c.host.ControllerID), r)
	if isTooOld(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	n := &spendCount{report: r}
	n.report.Jobs = nil
	if p.KeepSec != nil {
		n.keepSec = *p.KeepSec
	}
	return n, &v, nil
}

// count puts the controller's figures in a probe's place of the runner's own. A controller that
// doesn't answer means no run here: this is money.
func (c *cloudHost) count(ctx context.Context, cand *fleetCandidate, p *cloudProbeResponse, ended string) {
	n, v, err := c.reportSpend(ctx, *p, ended)
	if err != nil {
		cand.Unavailable, cand.broken = spendUnknown, true
		return
	}
	if n == nil {
		return
	}
	b := *p.Budget
	b.Month, b.SpentUSD, b.RunningUSD, b.CapUSD = v.Month, v.SpentUSD, v.RunningUSD, v.CapUSD
	p.Budget, p.Running, p.MaxConcurrent = &b, v.Running, v.MaxConcurrent
	if p.SpentAdjust != nil { // else its runner can't take a correction
		p.SpentAdjust = &dash.SpentAdjust{Month: v.Month, USD: v.AdjustUSD}
	}
	cand.setRoom(*p)
	cand.count = n
}

// starting is what the controller is told of a job about to start: nil when it doesn't count here.
func (c *cloudHost) starting(size string, timeoutSec int, longest time.Duration) *controller.SpendReport {
	if c.counted == nil {
		return nil
	}
	r := c.counted.report
	limit := time.Duration(timeoutSec) * time.Second
	if timeoutSec == 0 {
		limit = longest
	}
	keep := time.Duration(c.counted.keepSec) * time.Second
	sz, _ := mode.LookupSize(size)
	if c.sandbox != nil {
		r.RateUSD = c.sandbox.p.rate(sz)
		limit = min(limit+sandboxGrace+max(keep, sandboxUnseen), c.sandbox.p.limits().MaxLife)
	} else {
		r.RateUSD = runnerRate(sz, c.host.Mode)
		limit += 10*time.Minute + keep // it can wait for its machine first
	}
	r.MaxSec = int(limit / time.Second)
	return &r
}

// runnerRate is about what a job costs a second on a host whose runner isn't box: Modal's rates of
// 2026-11-27 (provision/modal/rates.py), with the memory doubled since a job can use more than its
// size. It counts only until the runner has its own figure for the job.
func runnerRate(sz mode.Size, cloudMode string) float64 {
	memory, _ := mode.ParseBytes(sz.Memory)
	usd := 0.0000131*float64(sz.CPUs) + 2*0.00000222*float64(memory)/(1<<30)
	if cloudMode == cloudModeSandbox {
		usd *= 3
	}
	if sz.GPU {
		usd += 0.000164
	}
	return usd
}

// thisLaptop is this computer's name as its tickets have it (ticketRequest).
func thisLaptop() string {
	host, _ := os.Hostname()
	return shortName(host)
}

func shortName(s string) string {
	if r := []rune(s); len(r) > 100 {
		return string(r[:100])
	}
	return s
}

// source is this machine's ID in the controller's count. It has a file of its own because an older
// box would drop it from state.json, and a new ID would count this month's spend twice.
func (h *sandboxHost) source(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lock, err := openLocked(ctx, filepath.Join(h.dir, ".lock"))
	if err != nil {
		return "", fmt.Errorf("lock %s's state: %w", h.name, err)
	}
	defer lock.Close()
	p := filepath.Join(h.dir, "source")
	raw, err := os.ReadFile(p)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return strings.TrimSpace(string(raw)), err
	}
	id := make([]byte, 8)
	rand.Read(id)
	source := "box-" + hex.EncodeToString(id)
	return source, writeSecretFile(p, []byte(source+"\n"))
}

// notCounted is why a start the controller had to count can't go on, or nil. A turn that passed, or
// a host that filled up meanwhile, is a 409: the ticket then waits or goes elsewhere.
func notCounted(err error) *turnAwayInfo {
	if err == nil || apiStatus(err) == http.StatusConflict {
		return nil
	}
	return &turnAwayInfo{broken: true, msg: "the fleet controller didn't count this job (" + firstLine(err.Error()) + "); nothing started"}
}
