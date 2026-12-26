package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/controller"
)

// Host notes (#478, docs/box.md "Host notes") live on the fleet manager. box
// keeps the last copy it read in its state directory, for when the manager
// doesn't answer; edits need the manager.

const (
	notesCacheFile = "host-notes.json"
	notesLineMax   = 80 // runes of a host's short line, before its pointer
	notesBy        = "owner"
	// notesLineAge is how old a cached copy the short lines use before asking
	// the manager again: box_status is called often, and each call would
	// otherwise be a request against the Worker's daily limit.
	notesLineAge = 5 * time.Minute
)

// notesLineSpecs are the specs a host's short line shows, in this order.
var notesLineSpecs = []string{"gpu", "reliability", "availability"}

var errNotesNotDeployed = errors.New("the fleet manager has no host notes yet: redeploy it (box setup cloudflare --redeploy, or update the managing host's boxd)")

var errNoManager = errors.New("host notes live on the fleet manager, and none is set up (box setup cloudflare, docs/cloud.md)")

type notesCache struct {
	FetchedAt time.Time              `json:"fetchedAt,omitzero"` // when Notes came from the manager
	TriedAt   time.Time              `json:"triedAt,omitzero"`   // the last read that failed
	Notes     []controller.HostNotes `json:"notes"`
}

// allHostNotes reads every host's notes from the manager and keeps them in
// the cache. A cached copy younger than maxAge is used without asking. If the
// manager doesn't answer it gives the cached copy, with when it was read;
// cached is zero for a copy the manager just gave.
func (a *App) allHostNotes(ctx context.Context, maxAge time.Duration) (notes []controller.HostNotes, cached time.Time, err error) {
	client, err := a.configuredControllerClient()
	if err != nil {
		return nil, time.Time{}, err
	}
	if client == nil {
		return nil, time.Time{}, errNoManager
	}
	now := a.clock()
	recent := func(t time.Time) bool { age := now.Sub(t); return !t.IsZero() && age >= 0 && age < maxAge }
	c, ok := a.readNotesCache()
	// The short lines don't ask again within maxAge of the last read, whether
	// it worked or not: a manager that fails would otherwise be asked on every
	// box_status, each a request against the Worker's daily limit.
	if ok && maxAge > 0 && (recent(c.FetchedAt) || recent(c.TriedAt)) {
		if c.FetchedAt.IsZero() {
			return nil, time.Time{}, errors.New("the fleet manager didn't answer for host notes")
		}
		cached := c.FetchedAt
		if recent(c.FetchedAt) {
			cached = time.Time{}
		}
		return c.Notes, cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, controllerTimeout)
	defer cancel()
	resp, err := client.Notes(ctx)
	if err == nil {
		a.saveNotesCache(resp.Notes)
		return resp.Notes, time.Time{}, nil
	}
	// Record the failure on the cache as it is now, which another box may
	// have refreshed meanwhile; a call that was cancelled is no failure.
	if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if latest, ok := a.readNotesCache(); ok {
			c = latest
		}
		c.TriedAt = now.UTC()
		a.writeNotesCache(c)
	}
	if !c.FetchedAt.IsZero() {
		return c.Notes, c.FetchedAt, nil
	}
	var api *controller.APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return nil, time.Time{}, errNotesNotDeployed
	}
	return nil, time.Time{}, fmt.Errorf("the fleet manager didn't answer for host notes: %w", err)
}

func (a *App) notesCachePath() string {
	if a.StateDir == "" {
		return ""
	}
	return filepath.Join(a.StateDir, notesCacheFile)
}

func (a *App) saveNotesCache(notes []controller.HostNotes) {
	a.writeNotesCache(notesCache{FetchedAt: a.clock().UTC(), Notes: notes})
}

func (a *App) writeNotesCache(c notesCache) {
	path := a.notesCachePath()
	if path == "" {
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		writeFile(path, b) // a cache: a failed write only means no copy next time
	}
}

// cacheHostNotes puts a host's notes, as a write returned them, in the cache,
// so the short lines show the change at once.
func (a *App) cacheHostNotes(n controller.HostNotes) {
	c, ok := a.readNotesCache()
	if !ok || c.FetchedAt.IsZero() {
		return
	}
	if i := slices.IndexFunc(c.Notes, func(o controller.HostNotes) bool { return o.ID == n.ID }); i >= 0 {
		c.Notes[i] = n
	} else {
		c.Notes = append(c.Notes, n)
	}
	a.writeNotesCache(c)
}

func (a *App) readNotesCache() (notesCache, bool) {
	path := a.notesCachePath()
	if path == "" {
		return notesCache{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return notesCache{}, false
	}
	var c notesCache
	if json.Unmarshal(b, &c) != nil || (c.FetchedAt.IsZero() && c.TriedAt.IsZero()) {
		return notesCache{}, false
	}
	return c, true
}

// notesID is the ID a host's notes are kept under: its controller_id, or its
// name as the manager would sanitize it.
func notesID(name, controllerID string) string {
	if controllerID != "" {
		return controllerID
	}
	return controller.SanitizeHostID(name)
}

func findNotes(notes []controller.HostNotes, id string) (controller.HostNotes, bool) {
	i := slices.IndexFunc(notes, func(n controller.HostNotes) bool { return n.ID == id })
	if i < 0 {
		return controller.HostNotes{ID: id}, false
	}
	return notes[i], true
}

// notesLine is a host's notes in one short line for box hosts, box status and
// box_status: the main specs and the start of the prose, then where the rest
// is. The text forms put "notes: " before it.
func notesLine(n controller.HostNotes, name string) string {
	var parts []string
	for _, k := range notesLineSpecs {
		if s, ok := n.Specs[k]; ok {
			parts = append(parts, k+" "+oneLine(s.Value))
		}
	}
	if n.Prose != nil {
		parts = append(parts, oneLine(n.Prose.Text))
	}
	if len(parts) == 0 {
		switch {
		case len(n.Log) > 0:
			parts = append(parts, plural(len(n.Log), "observation"))
		case len(n.Specs) > 0:
			parts = append(parts, plural(len(n.Specs), "spec"))
		default:
			return ""
		}
	}
	s := strings.Join(parts, " · ")
	if utf8.RuneCountInString(s) > notesLineMax {
		s = string([]rune(s)[:notesLineMax-1]) + "…"
	}
	return s + " (box hosts notes " + quoteName(name) + ")"
}

// quoteName quotes a host name a shell would split.
func quoteName(name string) string {
	if strings.ContainsAny(name, " \t\"'") {
		return fmt.Sprintf("%q", name)
	}
	return name
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// attachNotes puts each host's short line on its row.
func attachNotes(notes []controller.HostNotes, hosts []fleetHost, rows []fleetHostStatus) {
	for i := range rows {
		if i >= len(hosts) {
			break
		}
		if n, ok := findNotes(notes, notesID(hosts[i].Name, hosts[i].ControllerID)); ok {
			rows[i].Notes = notesLine(n, hosts[i].Name)
		}
	}
}

// runHostNotes is box hosts notes <name>, and its edit and set.
func runHostNotes(ctx context.Context, a *App, args []string) int {
	sub := "show"
	if len(args) > 0 && (args[0] == "edit" || args[0] == "set") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("box hosts notes", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { fmt.Fprint(a.Err, commandUsage("hosts")) }
	var specs specFlags
	if sub == "set" {
		fs.Var(&specs, "spec", "")
	}
	if err := parseInterspersed(fs, args); err != nil || fs.NArg() != 1 || (sub == "set" && len(specs) == 0) {
		return badUsage(fs, err)
	}
	name := fs.Arg(0)
	id, err := a.hostNotesID(name)
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	switch sub {
	case "set":
		err = a.setHostSpecs(ctx, id, name, specs)
	case "edit":
		err = a.editHostNotes(ctx, id, name)
	default:
		err = a.showHostNotes(ctx, id, name)
	}
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	return 0
}

// hostNotesID is the notes ID of a host named in hosts.json, or of the
// default host; any other name is refused, so a typo doesn't start new notes.
func (a *App) hostNotesID(name string) (string, error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return "", err
	}
	for _, h := range hosts {
		if h.Name == name {
			return notesID(h.Name, h.ControllerID), nil
		}
	}
	if len(hosts) == 0 && name == a.Remote {
		return notesID(name, ""), nil
	}
	return "", fmt.Errorf("no host named %q (box hosts lists them)", name)
}

func (a *App) showHostNotes(ctx context.Context, id, name string) error {
	all, cached, err := a.allHostNotes(ctx, 0)
	if err != nil {
		return err
	}
	n, _ := findNotes(all, id)
	writeHostNotes(a.Out, n, name, cached, a.clock())
	return nil
}

func writeHostNotes(w io.Writer, n controller.HostNotes, name string, cached, now time.Time) {
	from := "from the fleet manager"
	if !cached.IsZero() {
		from = "cached " + elapsed(now.Sub(cached)) + " ago; the fleet manager didn't answer"
	}
	if n.Rev == 0 {
		fmt.Fprintf(w, "%s has no notes (%s). box hosts notes edit %s adds them.\n", name, from, name)
		return
	}
	fmt.Fprintf(w, "%s notes, rev %d (%s; times UTC)\n", name, n.Rev, from)
	if n.Prose != nil {
		fmt.Fprintf(w, "\n%s\n  (%s, %s)\n", strings.TrimRight(n.Prose.Text, "\n"), n.Prose.By, noteDate(n.Prose.At))
	}
	if len(n.Specs) > 0 {
		fmt.Fprintln(w, "\nspecs:")
		keys := make([]string, 0, len(n.Specs))
		for k := range n.Specs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			s := n.Specs[k]
			fmt.Fprintf(w, "  %s: %s (%s, %s)\n", k, s.Value, s.By, noteDate(s.At))
		}
	}
	if len(n.Log) > 0 {
		fmt.Fprintln(w, "\nlog, oldest first:")
		for _, e := range n.Log {
			fmt.Fprintf(w, "  %s %s: %s\n", noteDate(e.At), e.By, e.Text)
		}
	}
}

func noteDate(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") }

type specFlags map[string]string

func (s *specFlags) String() string { return "" }

func (s *specFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return errors.New("--spec takes name=value (an empty value removes the spec)")
	}
	if *s == nil {
		*s = specFlags{}
	}
	(*s)[k] = val
	return nil
}

func (a *App) notesClient() (*controller.Client, error) {
	client, err := a.configuredControllerClient()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errNoManager
	}
	return client, nil
}

func (a *App) setHostSpecs(ctx context.Context, id, name string, specs specFlags) error {
	client, err := a.notesClient()
	if err != nil {
		return err
	}
	n, err := client.AppendNote(ctx, id, controller.AppendNoteRequest{By: notesBy, Specs: specs})
	if err != nil {
		return notesWriteError(err)
	}
	a.cacheHostNotes(n)
	fmt.Fprintf(a.Out, "%s notes are at rev %d\n", name, n.Rev)
	return nil
}

// editHostNotes opens the prose and specs in the user's editor and saves
// them with the revision they were read at.
func (a *App) editHostNotes(ctx context.Context, id, name string) error {
	client, err := a.notesClient()
	if err != nil {
		return err
	}
	resp, err := client.Notes(ctx)
	if err != nil {
		return fmt.Errorf("the fleet manager didn't answer, and edits need it: %w", err)
	}
	a.saveNotesCache(resp.Notes)
	cur, _ := findNotes(resp.Notes, id)
	f, err := os.CreateTemp("", "box-notes-*.txt")
	if err != nil {
		return err
	}
	path := f.Name()
	unsaved := false
	defer func() {
		if !unsaved {
			os.Remove(path)
		}
	}()
	before := notesForm(cur, name)
	_, werr := f.WriteString(before)
	opened := time.Now()
	if cerr := f.Close(); werr != nil || cerr != nil {
		return errors.Join(werr, cerr)
	}
	edit := a.EditFile
	if edit == nil {
		edit = runEditor
	}
	// What the owner wrote is only in this file until the manager has it.
	keep := func(err error) error {
		unsaved = true
		return fmt.Errorf("%w; your text is in %s", err, path)
	}
	editErr := edit(path)
	b, err := os.ReadFile(path)
	if editErr != nil {
		editErr = fmt.Errorf("editor: %w", editErr)
		if err == nil && string(b) != before {
			return keep(editErr)
		}
		return editErr
	}
	if err != nil {
		return err
	}
	if string(b) == before {
		if time.Since(opened) < 2*time.Second {
			return errors.New("the editor returned at once without a change, so nothing was saved. If it is still open (Notepad on Windows 11 does this), set EDITOR to one that waits, such as \"code --wait\"")
		}
		fmt.Fprintf(a.Out, "%s notes unchanged\n", name)
		return nil
	}
	prose, specs, err := parseNotesForm(string(b))
	if err != nil {
		return keep(err)
	}
	if notesSame(cur, prose, specs) {
		fmt.Fprintf(a.Out, "%s notes unchanged\n", name)
		return nil
	}
	n, err := client.PutNotes(ctx, id, controller.PutNotesRequest{Rev: cur.Rev, By: notesBy, Prose: prose, Specs: specs})
	if err != nil {
		return keep(notesWriteError(err))
	}
	a.cacheHostNotes(n)
	fmt.Fprintf(a.Out, "%s notes are at rev %d\n", name, n.Rev)
	return nil
}

// notesSame reports whether prose and specs are what n already holds.
func notesSame(n controller.HostNotes, prose string, specs map[string]string) bool {
	old := ""
	if n.Prose != nil {
		old = strings.TrimSpace(n.Prose.Text)
	}
	if prose != old || len(specs) != len(n.Specs) {
		return false
	}
	for k, v := range specs {
		if s, ok := n.Specs[k]; !ok || oneLine(s.Value) != v {
			return false
		}
	}
	return true
}

func notesWriteError(err error) error {
	var api *controller.APIError
	if errors.As(err, &api) && api.Status == http.StatusConflict {
		return errors.New("the notes changed since they were read; run the command again")
	}
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return errNotesNotDeployed
	}
	return err
}

// addObservation appends an agent's observation to a host's notes log (box_status's note).
// Agents get only this append: the owner's prose and specs are box hosts notes edit and set.
func (a *App) addObservation(ctx context.Context, host, text string) (string, error) {
	text = oneLine(text) // the log is shown a line an entry
	if text == "" {
		return "", errors.New("note is empty")
	}
	if n := utf8.RuneCountInString(text); n > controller.MaxNoteEntry {
		return "", fmt.Errorf("a note is at most %d characters; this one is %d", controller.MaxNoteEntry, n)
	}
	var id string
	var err error
	if host == "" {
		host, id, err = a.defaultNotesHost()
	} else {
		id, err = a.hostNotesID(host)
	}
	if err != nil {
		return "", err
	}
	client, err := a.notesClient()
	if err != nil {
		return "", err
	}
	n, err := client.AppendNote(ctx, id, controller.AppendNoteRequest{By: a.agentBy(), Text: text})
	if err != nil {
		return "", notesWriteError(err)
	}
	a.cacheHostNotes(n)
	return fmt.Sprintf("noted in %s's notes (rev %d; box hosts notes %s shows them)", host, n.Rev, quoteName(host)), nil
}

// defaultNotesHost is the default host as box status names it: the hosts.json
// entry for BOX_REMOTE and BOX_PROJECT, else the remote's own name.
func (a *App) defaultNotesHost() (name, id string, err error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return "", "", err
	}
	for _, h := range hosts {
		if h.Kind == "" && h.Remote == a.Remote && h.Project == a.Project {
			return h.Name, notesID(h.Name, h.ControllerID), nil
		}
	}
	return a.Remote, notesID(a.Remote, ""), nil
}

// notesCall is box app's notes on a host's page (#499): op notes reads a host's notes by its ID on
// the manager, notes-save saves its prose and specs from the revision read, recorded as by owner.
func (a *App) notesCall(ctx context.Context, op, arg string) (any, error) {
	var req struct {
		ID    string            `json:"id"`
		Rev   int64             `json:"rev"`
		Prose string            `json:"prose"`
		Specs map[string]string `json:"specs"`
	}
	if err := json.Unmarshal([]byte(arg), &req); err != nil {
		return nil, fmt.Errorf("bad request: %w", err)
	}
	if !controller.ValidHostID(req.ID) {
		return nil, fmt.Errorf("%q isn't a host ID on the fleet manager", req.ID)
	}
	client, err := a.notesClient()
	if err != nil {
		return notesResult{Error: err.Error(), NoManager: errors.Is(err, errNoManager)}, nil
	}
	var n controller.HostNotes
	if op == "notes" {
		n, err = client.HostNotes(ctx, req.ID)
	} else {
		n, err = client.PutNotes(ctx, req.ID, controller.PutNotesRequest{Rev: req.Rev, By: notesBy, Prose: req.Prose, Specs: req.Specs})
	}
	if err != nil {
		var api *controller.APIError
		r := notesResult{Error: notesWriteError(err).Error()}
		if errors.As(err, &api) {
			r.Conflict, r.NoManager = api.Status == http.StatusConflict, api.Status == http.StatusNotFound
		}
		return r, nil
	}
	a.cacheHostNotes(n)
	return notesResult{OK: true, Notes: &n, Editable: true}, nil
}

// notesResult is what box app's notes calls answer the page.
type notesResult struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Conflict bool   `json:"conflict,omitempty"`
	// NoManager: none is set up, or it was deployed before notes; Error says which.
	NoManager bool                  `json:"noManager,omitempty"`
	Notes     *controller.HostNotes `json:"notes,omitempty"`
	Editable  bool                  `json:"editable,omitempty"`
}

// A cloud host's first notes (#500): what setting it up says about it that box doesn't show
// elsewhere. Its cap, mode and GPU are in hosts.json and box status, so they aren't copied here,
// where they would go stale.
func cloudNotes(what string) string {
	return what + ", metered: each run costs money, against the monthly cap box status shows. box sends runs here only when no owned host can start them, or when --host names it."
}

var cloudSpecs = map[string]string{"availability": "on demand; a run may wait seconds for a container"}

// firstNotes writes host name's first notes as by box setup, only if it has none: the save from
// revision 0 is refused once it has some. It returns the line setup prints, or "" without a
// manager. A failure only says so: the host is set up either way.
func (a *App) firstNotes(ctx context.Context, name, prose string, specs map[string]string) string {
	client, err := a.configuredControllerClient()
	if err != nil {
		return fmt.Sprintf("notes: not written (%v)", err)
	}
	if client == nil {
		return ""
	}
	id, err := a.hostNotesID(name)
	if err != nil {
		return fmt.Sprintf("notes: not written (%v)", err)
	}
	n, err := client.PutNotes(ctx, id, controller.PutNotesRequest{By: "box setup", Prose: prose, Specs: specs})
	var api *controller.APIError
	switch {
	case errors.As(err, &api) && api.Status == http.StatusConflict:
		return fmt.Sprintf("notes: %s has some already, kept as they are (box hosts notes %s)", name, name)
	case errors.As(err, &api) && api.Status == http.StatusNotFound:
		return "notes: not written: " + errNotesNotDeployed.Error()
	case err != nil:
		return fmt.Sprintf("notes: not written (%v); box hosts notes edit %s adds them later", err, name)
	}
	a.cacheHostNotes(n)
	return fmt.Sprintf("notes: wrote %s's first notes; box hosts notes edit %s changes them", name, name)
}

// agentBy records which agent wrote a note: its harness and, when known, its session.
func (a *App) agentBy() string {
	by := "agent: " + cmp.Or(a.Client.Name, "cli")
	if id, source := a.session(); id != "" {
		by += " " + source + " " + id
	}
	if r := []rune(by); len(r) > controller.MaxNoteBy {
		by = string(r[:controller.MaxNoteBy])
	}
	return by
}

// notesForm is the text the editor shows: spec lines, a --- line, the prose.
func notesForm(n controller.HostNotes, name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s notes, rev %d. Above the --- line, lines starting with # are ignored.\n", name, n.Rev)
	b.WriteString("# Specs, one \"name: value\" a line, such as gpu, reliability or availability.\n")
	b.WriteString("# Then the --- line, then the prose. The log is kept as it is.\n")
	keys := make([]string, 0, len(n.Specs))
	for k := range n.Specs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: %s\n", k, oneLine(n.Specs[k].Value))
	}
	b.WriteString("---\n")
	if n.Prose != nil {
		b.WriteString(strings.TrimRight(n.Prose.Text, "\n") + "\n")
	}
	return b.String()
}

func parseNotesForm(s string) (prose string, specs map[string]string, err error) {
	s = strings.TrimPrefix(strings.ReplaceAll(s, "\r\n", "\n"), "\uFEFF")
	head, body, ok := strings.Cut(s, "\n---\n")
	if !ok {
		if rest, found := strings.CutPrefix(s, "---\n"); found {
			head, body, ok = "", rest, true
		}
	}
	if !ok {
		return "", nil, errors.New("the --- line between the specs and the prose is missing; nothing was saved")
	}
	specs = map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, ":")
		if !found {
			return "", nil, fmt.Errorf("spec line %q needs name: value; nothing was saved", line)
		}
		if v = strings.TrimSpace(v); v != "" {
			specs[strings.TrimSpace(k)] = v
		}
	}
	// Below the --- line everything is prose, a line starting with # too.
	return strings.TrimSpace(body), specs, nil
}

// runEditor opens path in $VISUAL or $EDITOR, else notepad on Windows and vi
// elsewhere, and waits for it.
func runEditor(path string) error {
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if editor == "" {
		editor = "vi"
		if runtime.GOOS == "windows" {
			editor = "notepad"
		}
	}
	f := editorArgs(editor)
	cmd := exec.Command(f[0], append(f[1:], path)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// editorArgs splits an editor setting into words, keeping a double-quoted
// first word whole, as in "C:\Program Files\...\code.cmd" --wait.
func editorArgs(editor string) []string {
	if rest, ok := strings.CutPrefix(editor, `"`); ok {
		if prog, args, found := strings.Cut(rest, `"`); found {
			return append([]string{prog}, strings.Fields(args)...)
		}
	}
	return strings.Fields(editor)
}
