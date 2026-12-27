package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// The limits a cloud host's page sets (#564). The page can be open anywhere, but only a laptop has
// the runner's token, so the fleet manager keeps what the owner wants and box gives it to the runner
// when it probes it for a run, before anything starts there. A runner that doesn't take them gets no
// run: a lowered cap that never arrived would go on spending. Nor does any cloud host while the
// manager doesn't answer, since cloud launches count as paused then.

const limitsUnknown = "can't confirm its limits: the fleet controller didn't answer"

const oldManagerLimits = "the fleet controller is from before limits: update it (box setup cloudflare --redeploy, or the managing host's boxd)"

// hostLimits is what the manager holds for a cloud host, nil if nothing.
func (o fleetOrder) hostLimits(h fleetHost) *controller.HostLimits {
	if l, ok := o.Limits[notesID(h.Name, h.ControllerID)]; ok && h.Kind != "" {
		return &l
	}
	return nil
}

// limitsChange is the PUT /v1/config body that gives the runner the limits it doesn't have yet. A
// Modal runner from before #564 doesn't report keepSec, nor one from before #838 spentAdjust, so those
// wait for a redeploy. A correction for a month that is over isn't sent.
func limitsChange(want controller.HostLimits, p cloudProbeResponse) map[string]any {
	change := map[string]any{}
	if want.CapUSD != nil && (p.Budget == nil || p.Budget.CapUSD != *want.CapUSD) {
		change["capUSD"] = *want.CapUSD
	}
	if want.MaxConcurrent != nil && p.MaxConcurrent != *want.MaxConcurrent {
		change["maxConcurrent"] = *want.MaxConcurrent
	}
	if want.MaxTimeoutSec != nil && p.MaxTimeoutSec != *want.MaxTimeoutSec {
		change["maxTimeoutSec"] = *want.MaxTimeoutSec
	}
	if want.KeepSec != nil && p.KeepSec != nil && *p.KeepSec != *want.KeepSec {
		change["keepSec"] = *want.KeepSec
	}
	if adj := want.SpentAdjust; adj != nil && p.SpentAdjust != nil && p.Budget != nil && adj.Month == p.Budget.Month && *adj != *p.SpentAdjust {
		change["spentAdjust"] = *adj
	}
	return change
}

// spentAdjust is the correction that makes this month's spend, running jobs' too, usd.
func spentAdjust(p cloudProbeResponse, usd float64) (dash.SpentAdjust, error) {
	if p.Budget == nil || p.SpentAdjust == nil {
		return dash.SpentAdjust{}, errors.New("its runner is from before --spent: box setup modal deploys it again")
	}
	estimate := p.Budget.SpentUSD + p.Budget.RunningUSD
	if p.SpentAdjust.Month == p.Budget.Month {
		estimate -= p.SpentAdjust.USD
	}
	return dash.SpentAdjust{Month: p.Budget.Month, USD: math.Round((usd-estimate)*1e6) / 1e6}, nil
}

// probeWithLimits is probeStatus of a runner that has the host's limits first, with the fleet
// controller's count of its spend and jobs where there is one.
func (c *cloudHost) probeWithLimits(ctx context.Context) (fleetCandidate, cloudProbeResponse) {
	return c.probeCounted(ctx, "")
}

// probeCounted is probeWithLimits after the job of the ticket ended.
func (c *cloudHost) probeCounted(ctx context.Context, ended string) (fleetCandidate, cloudProbeResponse) {
	cand, p := c.probeLimited(ctx)
	if cand.Reachable && cand.Error == "" && p.LimitsError == "" && cand.Unavailable != limitsUnknown {
		c.count(ctx, &cand, &p, ended)
	}
	return cand, p
}

func (c *cloudHost) probeLimited(ctx context.Context) (fleetCandidate, cloudProbeResponse) {
	cand, p := c.probeStatus(ctx)
	if c.host.limitsUnread && cand.Unavailable == "" {
		cand.Unavailable, cand.broken = limitsUnknown, true
	}
	if c.host.limits == nil || !cand.Reachable || cand.Error != "" {
		return cand, p
	}
	change := limitsChange(*c.host.limits, p)
	if len(change) == 0 {
		return cand, p
	}
	putCtx, cancel := context.WithTimeout(ctx, cloudProbeTimeout)
	defer cancel()
	if err := c.doJSON(putCtx, http.MethodPut, "/v1/config", change, nil); err != nil {
		why := []rune(firstLine(err.Error()))
		p.LimitsError = string(why[:min(len(why), 300)])
		cand.Unavailable, cand.broken = "its runner didn't take the limits set on the dashboard: "+p.LimitsError, true
		return cand, p
	}
	return c.probeStatus(ctx)
}

// withLimits is a cloud host with its limits as the manager has them now, for a probe outside a run:
// box status, and those that report to the page. Without them a report would drop a refusal.
func (a *App) withLimits(ctx context.Context, h fleetHost) fleetHost {
	read := a.readOrder
	if read == nil {
		read = a.startFleetOrder(ctx)
	}
	o, _ := read()
	return o.apply([]fleetHost{h})[0]
}

// planLimits is for a command that gives a runner limits itself (box hosts set, box setup). The
// manager's would win at the next run, so where it holds any for the host, save changes them there
// too. It refuses here, before anything is changed, when this laptop can't. given is the runner's
// PUT /v1/config body.
func (a *App) planLimits(ctx context.Context, host fleetHost, given map[string]any) (save func(context.Context) error, err error) {
	none := func(context.Context) error { return nil }
	raw, err := json.Marshal(given)
	if err != nil {
		return nil, err
	}
	var l controller.HostLimits // mode isn't one, and stays the runner's own
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	if l == (controller.HostLimits{}) {
		return none, nil
	}
	f, has, err := a.managerFleet(ctx)
	if err != nil {
		return nil, fmt.Errorf("the fleet controller may keep %s's limits and didn't answer, so nothing was changed: %w", host.Name, err)
	}
	_, counts := f.Spend[notesID(host.Name, host.ControllerID)] // then the correction is of its total
	kept := (fleetOrder{Limits: f.Limits}).hostLimits(host)
	// A queue wait isn't one of the runner's limits.
	unlimited := kept == nil || *kept == (controller.HostLimits{QueueWaitSec: kept.QueueWaitSec, By: kept.By, At: kept.At})
	if !has || unlimited && !(counts && l.SpentAdjust != nil) {
		return none, nil
	}
	client, err := a.hostTokenClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("%s's limits are set on the dashboard, and can't be changed from here: %s. Change them on the host's page", host.Name, hostTokenMissing)
	}
	return func(ctx context.Context) error {
		_, err := a.saveLimits(ctx, client, host, l)
		if err == nil {
			fmt.Fprintf(a.Out, "%s: the fleet controller has these limits too, for every laptop\n", host.Name)
		}
		return err
	}, nil
}

// planQueueWait is box hosts set --queue-wait: save tells the manager how long a run waits in the
// fleet's queue before host may take it (#886). It is the manager's alone, for a PC as for a cloud host.
func (a *App) planQueueWait(host fleetHost, d time.Duration) (save func(context.Context) error, err error) {
	if d < 0 || d > controller.MaxLimitSeconds*time.Second || d%time.Second != 0 {
		return nil, errors.New("--queue-wait must be whole seconds, from 0 to 24h")
	}
	client, err := a.configuredControllerClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errors.New("--queue-wait needs a fleet controller, which keeps the queue (box setup cloudflare)")
	}
	if client, err = a.hostTokenClient(); err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("--queue-wait can't be changed from here: %s", hostTokenMissing)
	}
	return func(ctx context.Context) error {
		sec := int(d / time.Second)
		got, err := a.saveLimits(ctx, client, host, controller.HostLimits{QueueWaitSec: &sec})
		var api *controller.APIError
		old := errors.As(err, &api) && api.Status == http.StatusBadRequest && strings.Contains(api.Message, "at least one of")
		if old || err == nil && got.QueueWaitSec == nil {
			return errors.New("the fleet controller is from before --queue-wait: update it (box setup cloudflare --redeploy, or the managing host's boxd)")
		}
		if err != nil {
			return err
		}
		if sec == 0 {
			fmt.Fprintf(a.Out, "%s: takes a run as soon as it is the run's turn, for every laptop\n", host.Name)
		} else {
			fmt.Fprintf(a.Out, "%s: takes a run once it has waited %s in the fleet's queue, for every laptop\n", host.Name, shortDuration(d))
		}
		return nil
	}, nil
}

// namedHost is the cloud host box setup is setting up: hosts.json's entry, or a new one.
func namedHost(hosts []fleetHost, name, kind string) fleetHost {
	if i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name && h.Kind == kind }); i >= 0 {
		return hosts[i]
	}
	return fleetHost{Name: name, Kind: kind}
}

func (a *App) saveLimits(ctx context.Context, client *controller.Client, host fleetHost, l controller.HostLimits) (controller.HostLimits, error) {
	l.By, l.At = notesBy, nil
	got, err := client.SetHostLimits(ctx, notesID(host.Name, host.ControllerID), l)
	if isTooOld(err) {
		return got, errors.New(oldManagerLimits)
	}
	if err != nil {
		return got, fmt.Errorf("the fleet controller didn't take %s's limits: %w", host.Name, err)
	}
	return got, nil
}

// isTooOld says whether the manager answered as one that doesn't have the route.
func isTooOld(err error) bool {
	var api *controller.APIError
	return errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed)
}

// limitsCall is a cloud host's page in box app: the manager keeps the limits, and a runner this
// laptop has a token for gets them now, so the page needn't wait for a run. It answers once the
// manager has them: a runner can take many seconds to wake, and what it says reaches the page as a
// report. If box app closes first, the next run gives them.
func (a *App) limitsCall(ctx context.Context, giving *sync.Mutex, id string, l controller.HostLimits) (controller.HostLimits, error) {
	client, err := a.hostTokenClient()
	if err == nil && client == nil {
		err = errors.New(hostTokenMissing)
	}
	if err != nil {
		return l, err
	}
	saveCtx, cancel := context.WithTimeout(ctx, cloudControlTimeout)
	defer cancel()
	got, err := a.saveLimits(saveCtx, client, fleetHost{Name: id, ControllerID: id}, l)
	if err != nil {
		return got, err
	}
	go a.giveLimits(ctx, giving, id)
	return got, nil
}

// giveLimits gives a runner the limits the manager has for it now. One at a time, so two quick
// saves can't leave it with the older.
func (a *App) giveLimits(ctx context.Context, giving *sync.Mutex, id string) {
	giving.Lock()
	defer giving.Unlock()
	ctx, cancel := context.WithTimeout(ctx, cloudControlTimeout)
	defer cancel()
	hosts, err := a.configuredHosts()
	if err != nil {
		return // saved; the next run applies it
	}
	for _, h := range hosts {
		if h.Kind != "" && notesID(h.Name, h.ControllerID) == id {
			a.reprobeCloud(ctx, h.Name)
		}
	}
}

// carryLimits sets the old manager's limits on the new one. A host that has some there keeps them.
func (a *App) carryLimits(ctx context.Context, out io.Writer, from, to controller.Fleet, fromErr, toErr error, owner *controller.Client, dryRun bool) (done bool) {
	switch {
	case fromErr != nil && fromErr != errNoTierList:
		fmt.Fprintf(out, "  cloud hosts' limits: NOT carried: the old manager couldn't give them (%v).\n", fromErr)
		return false
	case len(from.Limits) == 0:
		fmt.Fprintln(out, "  cloud hosts' limits: none, so there is nothing to carry.")
		return true
	case toErr != nil && toErr != errNoTierList:
		fmt.Fprintf(out, "  cloud hosts' limits: NOT carried: the new manager couldn't say which it has (%v).\n", toErr)
		return false
	}
	done = true
	for _, id := range slices.Sorted(maps.Keys(from.Limits)) {
		if _, ok := to.Limits[id]; ok {
			fmt.Fprintf(out, "  limits for %s: the new manager already has some, which stay as they are.\n", id)
			continue
		}
		l, verb := from.Limits[id], "carried"
		if l.At = nil; l.By == "" {
			l.By = carryBy
		}
		err := toErr
		if err == nil && dryRun {
			verb = "would be carried"
		} else if err == nil {
			_, err = owner.SetHostLimits(ctx, id, l)
		}
		if err == errNoTierList || isTooOld(err) {
			err = errors.New("the new manager's version is too old to keep them: update it, then carry again")
		}
		if err != nil {
			fmt.Fprintf(out, "  limits for %s: NOT carried (%v).\n", id, err)
			done = false
			continue
		}
		fmt.Fprintf(out, "  limits for %s: %s.\n", id, verb)
	}
	return done
}
