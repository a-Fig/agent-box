package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/controller"
)

// Moving the fleet manager (#529). A new manager starts empty, and four things it holds are
// the owner's own and exist nowhere else: the pause on cloud launches, the tier list (#537),
// which hosts are off (#567) and the host notes. box setup cloudflare copies them as its last step, since its Worker
// answers by then. A host-run manager doesn't answer until its host is set up by hand, so
// box setup manager records the old manager as "previous_url" in controller.json and box
// setup carry copies later. While that record stands cloud launches stop
// (cloudPauseReason): the pause is about money, and the new manager can't say whether one
// was set.

const carryBy = "box setup carry"

const carryNotCarriedText = `Not carried, and not needed:
  - each host's last state: a host pushes it again once its boxd.json names the
    new manager;
  - the request count, which is the old manager's own and starts again;
  - controls waiting in a Worker's queue: press them again if a host hadn't
    taken them.
`

// managerEnd is one manager and the tokens box holds for it.
type managerEnd struct {
	URL         string
	ClientToken string
	HostToken   string
}

func (a *App) managerClient(url, token string) *controller.Client {
	hc := &http.Client{Timeout: controller.DefaultTimeout}
	if a.HTTP != nil {
		hc.Transport = roundTripFunc(a.HTTP)
	}
	return &controller.Client{URL: url, Token: token, HTTP: hc}
}

// previousManager is the manager to carry from when controller.json, naming current and
// perhaps an earlier one not yet carried from, is pointed at next. The earlier one wins: the
// one between them never got what it held. "" means there is nothing to carry from.
func previousManager(current, previous, next string) string {
	if previous == "" {
		previous = current
	}
	if previous == next {
		return ""
	}
	return previous
}

// readControllerMove reads controller.json's url and previous_url; a missing file is neither.
func readControllerMove(path string) (url, previous string, err error) {
	var c struct {
		URL         string `json:"url"`
		PreviousURL string `json:"previous_url"`
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && strings.TrimSpace(string(data)) == "") {
		return "", "", nil
	}
	if err == nil {
		err = json.Unmarshal(data, &c)
	}
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", path, err)
	}
	return strings.TrimSpace(c.URL), strings.TrimSpace(c.PreviousURL), nil
}

// errNoTierList is a manager from before the tier list (#537), which has no /v1/fleet.
var errNoTierList = errors.New("its version is too old to keep one")

// managerFleet reads a manager's cloud pause and tier list. When it answers but not with
// both, the pause comes from its own route and tiersErr says why the list is missing:
// errNoTierList, or what the manager couldn't read.
func managerFleet(ctx context.Context, c *controller.Client) (f controller.Fleet, tiersErr, err error) {
	f, err = c.Fleet(ctx)
	var api *controller.APIError
	if !errors.As(err, &api) {
		return f, nil, err
	}
	tiersErr = err
	if api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed {
		tiersErr = errNoTierList
	}
	f.CloudPause, err = c.CloudPause(ctx)
	return f, tiersErr, err
}

// managerNotes reads a manager's host notes; one from before them (#478), as v0.2.0 is, has none.
func managerNotes(ctx context.Context, c *controller.Client) (controller.NotesResponse, error) {
	notes, err := c.Notes(ctx)
	var api *controller.APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return controller.NotesResponse{}, nil
	}
	return notes, err
}

// carryManager copies the cloud pause, the tier list, which hosts are off and the host notes
// from one manager to another and says what it did. It never overwrites: a pause is only ever
// set, a host only ever turned off, and a tier list or a host's notes already on the new manager stay. done is false when something
// couldn't be read or written, so the caller keeps its record of the old manager. A dry run
// reads both managers and writes nothing.
func (a *App) carryManager(ctx context.Context, out io.Writer, from, to managerEnd, dryRun bool) (done bool) {
	verb := "carried"
	if dryRun {
		verb = "would be carried"
	}
	fmt.Fprintf(out, "Carrying over from %s to %s:\n", from.URL, to.URL)
	old := a.managerClient(from.URL, from.ClientToken)
	fleet, oldTiersErr, err := managerFleet(ctx, old)
	pause := fleet.CloudPause
	var notes controller.NotesResponse
	if err == nil {
		notes, err = managerNotes(ctx, old)
	}
	if err != nil {
		fmt.Fprintf(out, "  the old manager didn't answer (%v). Nothing was carried.\n", err)
		return false
	}
	client := a.managerClient(to.URL, to.ClientToken)
	have, err := managerNotes(ctx, client)
	var newFleet controller.Fleet
	var newTiersErr error
	if err == nil {
		newFleet, newTiersErr, err = managerFleet(ctx, client)
	}
	if err != nil {
		fmt.Fprintf(out, "  the new manager didn't answer (%v). Nothing was carried.\n", err)
		return false
	}
	done = true
	// All but the notes are the host token's to write (docs/controller-protocol.md).
	owner := a.managerClient(to.URL, to.HostToken)

	switch {
	case !pause.Paused:
		fmt.Fprintln(out, "  cloud pause: not set, so there is nothing to carry.")
	case newFleet.CloudPause.Paused:
		fmt.Fprintln(out, "  cloud pause: already set on the new manager.")
	default:
		by := pause.By
		if by == "" {
			by = carryBy
		}
		if !dryRun {
			_, err = owner.SetCloudPause(ctx, true, by)
		}
		if err != nil {
			fmt.Fprintf(out, "  cloud pause: NOT carried (%v). Cloud launches were paused: pause them again.\n", err)
			done = false
		} else {
			fmt.Fprintf(out, "  cloud pause: %s. Cloud launches stay paused.\n", verb)
		}
	}

	tiers := fleet.Priorities
	count := plural(len(tiers.Hosts), "host")
	switch {
	case oldTiersErr != nil && oldTiersErr != errNoTierList:
		fmt.Fprintf(out, "  tier list: NOT carried: the old manager couldn't give it (%v).\n", oldTiersErr)
		done = false
	case len(tiers.Hosts) == 0:
		fmt.Fprintln(out, "  tier list: not set, so there is nothing to carry.")
	case maps.Equal(tiers.Hosts, newFleet.Priorities.Hosts):
		fmt.Fprintln(out, "  tier list: already on the new manager.")
	case len(newFleet.Priorities.Hosts) > 0:
		fmt.Fprintf(out, "  tier list: the new manager has its own, which stays (%s not carried).\n", count)
	case newTiersErr == errNoTierList:
		fmt.Fprintf(out, "  tier list: NOT carried (%s). The new manager's version is too old to keep one: update it, then carry again.\n", count)
		done = false
	case newTiersErr != nil: // it may hold one, which a write would replace
		fmt.Fprintf(out, "  tier list: NOT carried (%s): the new manager couldn't say whether it has one (%v).\n", count, newTiersErr)
		done = false
	default:
		by := tiers.By
		if by == "" {
			by = carryBy
		}
		if !dryRun {
			_, err = owner.PutPriorities(ctx, tiers.Hosts, by)
		}
		if err != nil {
			fmt.Fprintf(out, "  tier list: NOT carried (%v).\n", err)
			done = false
		} else {
			fmt.Fprintf(out, "  tier list: %s %s.\n", count, verb)
		}
	}

	if !a.carryOff(ctx, out, fleet, newFleet, oldTiersErr, newTiersErr, owner, dryRun) {
		done = false
	}
	if !a.carryLimits(ctx, out, fleet, newFleet, oldTiersErr, newTiersErr, owner, dryRun) {
		done = false
	}

	existing := map[string]bool{}
	for _, n := range have.Notes {
		existing[n.ID] = n.Rev > 0
	}
	sort.Slice(notes.Notes, func(i, j int) bool { return notes.Notes[i].ID < notes.Notes[j].ID })
	carried := 0
	for _, n := range notes.Notes {
		if n.Rev == 0 {
			continue
		}
		carried++
		what := noteCount(n)
		if existing[n.ID] {
			// Its own, or what an earlier carry brought.
			fmt.Fprintf(out, "  notes for %s: the new manager already has some, which stay as they are.\n", n.ID)
			continue
		}
		kept := len(n.Log)
		if !dryRun {
			kept, err = carryNotes(ctx, client, n)
		}
		if err != nil {
			// Anything that arrived makes the host one with notes of its own, so a second
			// carry leaves it alone: the rest is the owner's to copy while the old manager is up.
			fmt.Fprintf(out, "  notes for %s: NOT all carried (%v). If some arrived, another carry leaves this host alone: read its notes, and copy the rest by hand.\n", n.ID, err)
			done = false
			continue
		}
		fmt.Fprintf(out, "  notes for %s: %s %s.\n", n.ID, what, verb)
		if lost := len(n.Log) - kept; lost > 0 {
			// The date in front of each entry is 12 bytes more, and a host's notes have a
			// size cap: the manager makes room by dropping the oldest entries.
			fmt.Fprintf(out, "    The log was at its size cap: its oldest %d of %d entries didn't fit and stayed behind.\n", lost, len(n.Log))
		}
	}
	if carried == 0 {
		fmt.Fprintln(out, "  host notes: none, so there is nothing to carry.")
	}
	fmt.Fprint(out, carryNotCarriedText)
	a.listUnpushedHosts(ctx, out, client, to.URL)
	return done
}

// carryOff turns off on the new manager the hosts that are off on the old one. A host that is
// off there already stays as it is. A manager from before #567 has none.
func (a *App) carryOff(ctx context.Context, out io.Writer, from, to controller.Fleet, fromErr, toErr error, owner *controller.Client, dryRun bool) (done bool) {
	switch {
	case fromErr != nil && fromErr != errNoTierList:
		fmt.Fprintf(out, "  hosts turned off: NOT carried: the old manager couldn't give them (%v).\n", fromErr)
		return false
	case len(from.Off) == 0:
		fmt.Fprintln(out, "  hosts turned off: none, so there is nothing to carry.")
		return true
	case toErr != nil && toErr != errNoTierList:
		fmt.Fprintf(out, "  hosts turned off: NOT carried: the new manager couldn't say which it has (%v).\n", toErr)
		return false
	}
	const tooOld = "the new manager's version is too old to keep it: update it, then carry again"
	done = true
	for _, id := range slices.Sorted(maps.Keys(from.Off)) {
		if _, ok := to.Off[id]; ok {
			fmt.Fprintf(out, "  %s turned off: already so on the new manager.\n", id)
			continue
		}
		by, verb := from.Off[id].By, "carried"
		if by == "" {
			by = carryBy
		}
		var err error
		switch {
		case toErr != nil:
			err = errors.New(tooOld)
		case dryRun:
			verb = "would be carried"
		default:
			_, err = owner.SetHostOff(ctx, id, true, by)
		}
		var api *controller.APIError
		if errors.As(err, &api) && api.Status == http.StatusNotFound {
			err = errors.New(tooOld)
		}
		if err != nil {
			fmt.Fprintf(out, "  %s turned off: NOT carried (%v).\n", id, err)
			done = false
			continue
		}
		fmt.Fprintf(out, "  %s turned off: %s.\n", id, verb)
	}
	return done
}

// noteCount says what a host's notes hold, for the line about them.
func noteCount(n controller.HostNotes) string {
	var parts []string
	if n.Prose != nil && n.Prose.Text != "" {
		parts = append(parts, "prose")
	}
	if c := len(n.Specs); c > 0 {
		parts = append(parts, plural(c, "spec"))
	}
	if c := len(n.Log); c > 0 {
		if c == 1 {
			parts = append(parts, "1 log entry")
		} else {
			parts = append(parts, fmt.Sprintf("%d log entries", c))
		}
	}
	if len(parts) == 0 {
		return "empty notes"
	}
	return strings.Join(parts, ", ")
}

// carryNotes writes n to a manager that has no notes for the host. The protocol stamps every
// write with the time it arrives, so who wrote each part is kept and when is not: a log
// entry carries its own date in front of its text when that fits. kept is how many log
// entries the new manager holds afterwards.
func carryNotes(ctx context.Context, client *controller.Client, n controller.HostNotes) (kept int, err error) {
	who := func(by string) string {
		if by == "" {
			return carryBy
		}
		return by
	}
	if n.Prose != nil && n.Prose.Text != "" {
		// Rev 0: if someone wrote notes there since the read, this conflicts and theirs stay.
		if _, err := client.PutNotes(ctx, n.ID, controller.PutNotesRequest{By: who(n.Prose.By), Prose: n.Prose.Text}); err != nil {
			return 0, err
		}
	}
	byWho := map[string]map[string]string{}
	for k, s := range n.Specs {
		if byWho[who(s.By)] == nil {
			byWho[who(s.By)] = map[string]string{}
		}
		byWho[who(s.By)][k] = s.Value
	}
	names := make([]string, 0, len(byWho))
	for by := range byWho {
		names = append(names, by)
	}
	sort.Strings(names)
	for _, by := range names {
		if _, err := client.AppendNote(ctx, n.ID, controller.AppendNoteRequest{By: by, Specs: byWho[by]}); err != nil {
			return 0, err
		}
	}
	for _, e := range n.Log {
		text := e.Text
		if dated := e.At.UTC().Format("2006-01-02") + ": " + text; !e.At.IsZero() && utf8.RuneCountInString(dated) <= controller.MaxNoteEntry {
			text = dated
		}
		now, err := client.AppendNote(ctx, n.ID, controller.AppendNoteRequest{By: who(e.By), Text: text})
		if err != nil {
			return 0, err
		}
		kept = len(now.Log)
	}
	return kept, nil
}

// listUnpushedHosts names the hosts in hosts.json that the manager doesn't hear from: the
// ones whose boxd.json still names the old manager. A stale record counts as silence, since a
// manager that served before keeps the rows from then. box can't write a host's
// /etc/agent-box, so each is changed by hand.
func (a *App) listUnpushedHosts(ctx context.Context, out io.Writer, client *controller.Client, url string) {
	resp, err := client.Hosts(ctx)
	if err != nil {
		fmt.Fprintf(out, "Couldn't list the hosts that push to %s (%v).\n", url, err)
		return
	}
	hosts, _ := a.configuredHosts()
	if len(hosts) == 0 {
		hosts = []fleetHost{{Name: a.Remote}}
	}
	var waiting []string
	for _, h := range hosts {
		// Cloud hosts have no boxd and push nothing.
		if h.Kind != "" || h.Name == "" {
			continue
		}
		if rec, ok := matchControllerHost(resp.Hosts, h.Name, h.ControllerID); !ok || rec.Stale {
			waiting = append(waiting, h.Name)
		}
	}
	if len(waiting) == 0 {
		fmt.Fprintf(out, "Every host box knows pushes its state to %s.\n", url)
		return
	}
	fmt.Fprintf(out, `Not pushing to %s now: %s.
  One already changed that is off or asleep pushes again when it wakes. Any
  other needs the "controller" block that setup printed in its
  /etc/agent-box/boxd.json, with the new url, then a boxd restart. Until then
  a pause pressed on its dashboard goes to the old manager, where box no
  longer looks.
`, url, strings.Join(waiting, ", "))
}

type carrySetup struct {
	DryRun bool
	Forget bool
}

// setupCarry is box setup carry: the copy box setup manager couldn't make, because the
// manager it set up didn't answer yet.
func (a *App) setupCarry(ctx context.Context, o carrySetup) error {
	dir, err := agentBoxConfigDir()
	if err != nil {
		return err
	}
	controllerPath := filepath.Join(dir, "controller.json")
	url, previous, err := readControllerMove(controllerPath)
	if err != nil {
		return err
	}
	out := a.Out
	if previous == "" || url == "" {
		fmt.Fprintf(out, "Nothing to carry: %s names no earlier manager. box setup manager records one when it changes the manager.\n", controllerPath)
		return nil
	}
	forget := func() error {
		before, after, err := mergeControllerConfig(controllerPath, url, "", "")
		if err != nil {
			return err
		}
		if err := writeFileAtomic(controllerPath, after, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s:\n%s", controllerPath, lineDiff(before, after))
		return nil
	}
	if o.Forget {
		if o.DryRun {
			fmt.Fprintf(out, "dry run: would forget %s without copying anything from it.\n", previous)
			return nil
		}
		fmt.Fprintf(out, "Forgetting %s without copying anything from it. If cloud launches were paused there, pause them again, set the tier list again if it had one, and turn off again any host that was off.\n", previous)
		return forget()
	}
	cfg, clientToken, err := configuredController()
	if err != nil {
		return err
	}
	if cfg == nil {
		return fmt.Errorf("%s names no manager", controllerPath)
	}
	// box setup manager keeps the same two tokens when it moves the manager, so they open the
	// old one too.
	rawHost, err := os.ReadFile(hostTokenPath(cfg.TokenFile))
	if err != nil {
		return fmt.Errorf("read the host token, which sets the cloud pause, the tier list and which hosts are off: %w", err)
	}
	hostToken := strings.TrimSpace(string(rawHost))
	if o.DryRun {
		fmt.Fprintln(out, "dry run: both managers are read, and nothing is written.")
	}
	done := a.carryManager(ctx, out,
		managerEnd{URL: previous, ClientToken: clientToken, HostToken: hostToken},
		managerEnd{URL: url, ClientToken: clientToken, HostToken: hostToken}, o.DryRun)
	if o.DryRun {
		return nil
	}
	if !done {
		return errors.New("not everything was carried, so cloud launches stay stopped. Run box setup carry again, or box setup carry --forget to go on without the old manager")
	}
	return forget()
}
