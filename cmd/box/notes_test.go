package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/controller"
)

var notesNow = time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)

func TestNotesLine(t *testing.T) {
	at := notesNow
	full := controller.HostNotes{ID: "example-pc", Rev: 3,
		Prose: &controller.NoteText{Text: "Old gaming PC.\nIts owner\ttakes it back for games.", By: "owner", At: at},
		Specs: map[string]controller.NoteSpec{
			"os":          {Value: "Example Linux", By: "owner", At: at}, // not one the line shows
			"reliability": {Value: "crashes ~2x a week", By: "owner", At: at},
			"gpu":         {Value: "Example GPU, 8 GB", By: "owner", At: at},
		},
		Log: []controller.NoteEntry{{Text: "Lost power.", By: "agent", At: at}},
	}
	for _, tc := range []struct {
		name string
		n    controller.HostNotes
		want string
	}{
		// Cut at 80 characters, then the pointer.
		{"specs then prose", full, "gpu Example GPU, 8 GB · reliability crashes ~2x a week · Old gaming PC. Its own… (box hosts notes pc)"},
		{"only a log", controller.HostNotes{ID: "x", Rev: 1, Log: full.Log}, "1 observation (box hosts notes pc)"},
		{"only other specs", controller.HostNotes{ID: "x", Rev: 1, Specs: map[string]controller.NoteSpec{"os": full.Specs["os"], "cpu": full.Specs["os"]}}, "2 specs (box hosts notes pc)"},
		{"a multi-line spec", controller.HostNotes{ID: "x", Rev: 1, Specs: map[string]controller.NoteSpec{"gpu": {Value: "Example\nGPU"}}}, "gpu Example GPU (box hosts notes pc)"},
		{"none", controller.HostNotes{ID: "x"}, ""},
	} {
		if got := notesLine(tc.n, "pc"); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	long := controller.HostNotes{ID: "x", Rev: 1, Prose: &controller.NoteText{Text: strings.Repeat("é", 300)}}
	got := notesLine(long, "pc")
	body := strings.TrimSuffix(got, " (box hosts notes pc)")
	if n := len([]rune(body)); n != notesLineMax || !strings.HasSuffix(body, "…") {
		t.Fatalf("long line %d runes: %q", n, got)
	}
	// A name the shell would split is quoted, so the pointer runs as written.
	if got := notesLine(controller.HostNotes{ID: "x", Rev: 1, Log: full.Log}, "Lent Box"); got != `1 observation (box hosts notes "Lent Box")` {
		t.Fatalf("quoted: %q", got)
	}
}

func TestNotesForm(t *testing.T) {
	n := controller.HostNotes{ID: "example-pc", Rev: 4,
		Prose: &controller.NoteText{Text: "Old gaming PC."},
		Specs: map[string]controller.NoteSpec{"gpu": {Value: "Example GPU"}, "cpu": {Value: "8 cores"}},
	}
	form := notesForm(n, "pc")
	prose, specs, err := parseNotesForm(form)
	if err != nil || prose != "Old gaming PC." || len(specs) != 2 || specs["gpu"] != "Example GPU" || specs["cpu"] != "8 cores" {
		t.Fatalf("round trip: %q %v %v\n%s", prose, specs, err, form)
	}
	// A byte-order mark, Windows line endings, an emptied spec, and a line
	// starting with # in the prose, which is prose, not a comment.
	prose, specs, err = parseNotesForm("\uFEFF# head\r\ngpu: Example GPU\r\ncpu:\r\n---\r\n#406 power losses\r\nNew prose.\r\n\r\nSecond line.\r\n")
	if err != nil || prose != "#406 power losses\nNew prose.\n\nSecond line." || len(specs) != 1 || specs["gpu"] != "Example GPU" {
		t.Fatalf("edited: %q %v %v", prose, specs, err)
	}
	if prose, specs, err = parseNotesForm("---\nOnly prose.\n"); err != nil || prose != "Only prose." || len(specs) != 0 {
		t.Fatalf("no specs: %q %v %v", prose, specs, err)
	}
	for _, bad := range []string{"gpu: x\nno separator", "gpu x\n---\nprose"} {
		if _, _, err := parseNotesForm(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// notesApp is an App for the default host "pc" (no hosts.json) whose fleet
// manager is a MemServer.
func notesApp(t *testing.T) (*App, *httptest.Server, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: func() time.Time { return notesNow }})
	t.Cleanup(srv.Close)
	writeControllerConfig(t, srv.URL, "client-secret")
	var out, errb bytes.Buffer
	a := &App{Remote: "pc", Project: "agents", Out: &out, Err: &errb, Warn: func(string) {}, StateDir: t.TempDir(),
		Now: func() time.Time { return notesNow.Add(2 * time.Hour) }}
	return a, srv, &out, &errb
}

func TestHostNotesCommands(t *testing.T) {
	a, srv, out, errb := notesApp(t)
	ctx := context.Background()
	runNotes := func(args ...string) int {
		out.Reset()
		errb.Reset()
		return run(ctx, a, append([]string{"hosts", "notes"}, args...), nil)
	}

	if c := runNotes("pc"); c != 0 || !strings.Contains(out.String(), "pc has no notes (from the fleet manager)") {
		t.Fatalf("empty: %d %q %q", c, out, errb)
	}
	if c := runNotes("set", "pc", "--spec", "gpu=Example GPU, 8 GB", "--spec", "reliability=crashes ~2x a week"); c != 0 || out.String() != "pc notes are at rev 1\n" {
		t.Fatalf("set: %d %q %q", c, out, errb)
	}

	// The editor sees the specs, and saves new prose and one spec fewer.
	var seen string
	a.EditFile = func(path string) error {
		b, _ := os.ReadFile(path)
		seen = string(b)
		return os.WriteFile(path, []byte("gpu: Example GPU, 8 GB\n---\nOld gaming PC. Its owner takes it back for games.\n"), 0o600)
	}
	if c := runNotes("edit", "pc"); c != 0 || out.String() != "pc notes are at rev 2\n" {
		t.Fatalf("edit: %d %q %q", c, out, errb)
	}
	if !strings.Contains(seen, "reliability: crashes ~2x a week\n---\n") {
		t.Fatalf("the editor saw %q", seen)
	}

	// An edit that changes nothing sends nothing, even rewritten with CRLF.
	a.EditFile = func(path string) error {
		b, _ := os.ReadFile(path)
		return os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "\n", "\r\n")), 0o600)
	}
	if c := runNotes("edit", "pc"); c != 0 || out.String() != "pc notes unchanged\n" {
		t.Fatalf("unchanged: %d %q %q", c, out, errb)
	}
	// An editor that returns at once without a change (Notepad already open) is said.
	a.EditFile = func(string) error { return nil }
	if c := runNotes("edit", "pc"); c != 1 || !strings.Contains(errb.String(), "the editor returned at once without a change") {
		t.Fatalf("quick return: %d %q %q", c, out, errb)
	}

	// Someone else's change while the editor is open: nothing is saved.
	a.EditFile = func(path string) error {
		ctl := &controller.Client{URL: srv.URL, Token: "client-secret"}
		if _, err := ctl.AppendNote(ctx, "pc", controller.AppendNoteRequest{By: "agent", Text: "Lost power."}); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("---\nMine.\n"), 0o600)
	}
	// A save that fails keeps what the owner wrote, and says where.
	kept := func(want string) {
		t.Helper()
		_, path, ok := strings.Cut(strings.TrimSpace(errb.String()), "; your text is in ")
		if b, err := os.ReadFile(path); !ok || err != nil || string(b) != want {
			t.Fatalf("the text is lost: %q holds %q (%v); stderr %q", path, b, err, errb)
		}
		os.Remove(path)
	}
	if c := runNotes("edit", "pc"); c != 1 || !strings.Contains(errb.String(), "the notes changed since they were read") {
		t.Fatalf("conflict: %d %q %q", c, out, errb)
	}
	kept("---\nMine.\n")
	a.EditFile = func(path string) error { return os.WriteFile(path, []byte("No line.\n"), 0o600) }
	if c := runNotes("edit", "pc"); c != 1 || !strings.Contains(errb.String(), "the --- line between the specs and the prose is missing") {
		t.Fatalf("no --- line: %d %q %q", c, out, errb)
	}
	kept("No line.\n")
	a.EditFile = func(path string) error {
		return errors.Join(os.WriteFile(path, []byte("---\nSaved.\n"), 0o600), errors.New("exit status 1"))
	}
	if c := runNotes("edit", "pc"); c != 1 || !strings.Contains(errb.String(), "editor: exit status 1") {
		t.Fatalf("a failing editor: %d %q %q", c, out, errb)
	}
	kept("---\nSaved.\n")

	if c := runNotes("pc"); c != 0 {
		t.Fatalf("show: %d %q", c, errb)
	}
	want := `pc notes, rev 3 (from the fleet manager; times UTC)

Old gaming PC. Its owner takes it back for games.
  (owner, 2026-12-10 05:00)

specs:
  gpu: Example GPU, 8 GB (owner, 2026-12-10 05:00)

log, oldest first:
  2026-12-10 05:00 agent: Lost power.
`
	if out.String() != want {
		t.Fatalf("show:\n%s\nwant:\n%s", out, want)
	}

	// box status shows the short line.
	var report StatusReport
	report.Remote = "pc"
	notes, cached, err := a.allHostNotes(ctx, 0)
	if err != nil || !cached.IsZero() {
		t.Fatalf("allHostNotes: %v %v", cached, err)
	}
	n, _ := findNotes(notes, notesID("pc", ""))
	report.Notes = notesLine(n, "pc")
	var b strings.Builder
	writeStatus(&b, report)
	if !strings.Contains(b.String(), "\nnotes: gpu Example GPU, 8 GB · Old gaming PC. Its owner takes it back for games. (box hosts notes pc)\n") {
		t.Fatalf("status:\n%s", b.String())
	}

	// The short lines use a copy younger than five minutes without asking: a
	// change made elsewhere since shows only after that.
	if _, err := (&controller.Client{URL: srv.URL, Token: "client-secret"}).AppendNote(ctx, "pc", controller.AppendNoteRequest{By: "agent", Specs: map[string]string{"gpu": "Other GPU"}}); err != nil {
		t.Fatal(err)
	}
	if notes, _, _ := a.allHostNotes(ctx, notesLineAge); notes[0].Specs["gpu"].Value != "Example GPU, 8 GB" {
		t.Fatalf("a recent copy was asked for again: %+v", notes)
	}
	a.Now = func() time.Time { return notesNow.Add(2*time.Hour + notesLineAge) }
	if notes, _, _ := a.allHostNotes(ctx, notesLineAge); notes[0].Specs["gpu"].Value != "Other GPU" {
		t.Fatalf("an old copy was used: %+v", notes)
	}

	// The manager goes away two hours later: reads come from the cache, and edits are refused.
	srv.Close()
	a.Now = func() time.Time { return notesNow.Add(4 * time.Hour) }
	if c := runNotes("pc"); c != 0 || !strings.HasPrefix(out.String(), "pc notes, rev 4 (cached 1h55m00s ago; the fleet manager didn't answer; times UTC)\n") {
		t.Fatalf("cached: %d %q %q", c, out, errb)
	}
	if c := runNotes("set", "pc", "--spec", "gpu=x"); c != 1 {
		t.Fatalf("set without the manager: %d %q", c, out)
	}
	if c := runNotes("edit", "pc"); c != 1 || !strings.Contains(errb.String(), "edits need it") {
		t.Fatalf("edit without the manager: %d %q", c, errb)
	}
	os.Remove(filepath.Join(a.StateDir, notesCacheFile))
	if c := runNotes("pc"); c != 1 || !strings.Contains(errb.String(), "the fleet manager didn't answer for host notes") {
		t.Fatalf("no cache: %d %q", c, errb)
	}
}

func TestHostNotesNeedAManagerAndAKnownHost(t *testing.T) {
	setTestConfigDir(t)
	var out, errb bytes.Buffer
	a := &App{Remote: "pc", Project: "agents", Out: &out, Err: &errb, Warn: func(string) {}, StateDir: t.TempDir()}
	if c := run(context.Background(), a, []string{"hosts", "notes", "pc"}, nil); c != 1 || !strings.Contains(errb.String(), "none is set up") {
		t.Fatalf("no manager: %d %q", c, errb.String())
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "notes", "pcc"}, nil); c != 1 || !strings.Contains(errb.String(), `no host named "pcc"`) {
		t.Fatalf("typo: %d %q", c, errb.String())
	}
	errb.Reset()
	if c := run(context.Background(), a, []string{"hosts", "notes", "set", "pc"}, nil); c != 2 {
		t.Fatalf("set without --spec: %d", c)
	}
}

// box hosts puts each host's line under it, matched by controller_id or name.
func TestFleetRowsCarryNotes(t *testing.T) {
	hosts := []fleetHost{{Name: "pc", Remote: "pc", Project: "agents"}, {Name: "Lent Box", ControllerID: "example-lent"}, {Name: "modal", Kind: "modal"}}
	notes := []controller.HostNotes{
		{ID: "pc", Rev: 1, Specs: map[string]controller.NoteSpec{"gpu": {Value: "Example GPU"}}},
		{ID: "example-lent", Rev: 2, Prose: &controller.NoteText{Text: "Lent by a friend; weekends only."}},
	}
	rows := []fleetHostStatus{{Name: "pc", Remote: "pc", Project: "agents", Reachable: true, Mode: "shared", Room: "2 medium", GPU: "none"}, {Name: "Lent Box"}, {Name: "modal", Kind: "modal"}}
	attachNotes(notes, hosts, rows)
	var b strings.Builder
	writeFleet(&b, rows)
	for _, want := range []string{
		"  pc (pc/agents): shared, room 2 medium, GPU none, queue unknown\n    notes: gpu Example GPU (box hosts notes pc)\n",
		"    notes: Lent by a friend; weekends only. (box hosts notes \"Lent Box\")\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
	if rows[2].Notes != "" {
		t.Errorf("modal got %q", rows[2].Notes)
	}
}

// A manager without the notes routes (a Worker not yet redeployed) is asked
// once per five minutes for the short lines, not on every status.
func TestNotesFailureIsRemembered(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, `{"error":"not_found","message":"no such route"}`, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	writeControllerConfig(t, srv.URL, "client-secret")
	now := notesNow
	a := &App{Remote: "pc", Out: io.Discard, Err: io.Discard, Warn: func(string) {}, StateDir: t.TempDir(), Now: func() time.Time { return now }}
	ctx := context.Background()
	if _, _, err := a.allHostNotes(ctx, notesLineAge); err == nil || hits != 1 {
		t.Fatalf("first: %v, %d requests", err, hits)
	}
	if _, _, err := a.allHostNotes(ctx, notesLineAge); err == nil || hits != 1 {
		t.Fatalf("again within five minutes: %v, %d requests", err, hits)
	}
	now = now.Add(notesLineAge)
	_, _, err := a.allHostNotes(ctx, notesLineAge)
	if hits != 2 {
		t.Fatalf("after five minutes: %d requests", hits)
	}
	// The full view always asks, and says what to do about a manager without notes.
	if _, _, err = a.allHostNotes(ctx, 0); hits != 3 || err == nil || !strings.Contains(err.Error(), "redeploy it") {
		t.Fatalf("full view: %v, %d requests", err, hits)
	}
}

func TestEditorArgs(t *testing.T) {
	for in, want := range map[string][]string{
		"vi":          {"vi"},
		"code --wait": {"code", "--wait"},
		`"C:\Program Files\VS Code\code.cmd" --wait`: {`C:\Program Files\VS Code\code.cmd`, "--wait"},
	} {
		if got := editorArgs(in); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// box_status's note appends an agent's observation, and only that (#498).
func TestBoxStatusNote(t *testing.T) {
	a, srv, _, _ := notesApp(t)
	a.R = &setupRunner{reply: func(Cmd) (Result, error) { return Result{}, errors.New("no incus here") }}
	a.Client = clientInfo{Name: "claude-code"}
	a.Getenv = func(k string) string { return map[string]string{"T3CODE_THREAD_ID": "thread-1"}[k] }
	ctx := context.Background()
	ctl := &controller.Client{URL: srv.URL, Token: "client-secret"}
	if _, err := ctl.AppendNote(ctx, "pc", controller.AppendNoteRequest{By: "owner", Specs: map[string]string{"gpu": "Example GPU"}}); err != nil {
		t.Fatal(err)
	}
	status := func(args string) (string, bool) {
		res := callTool(ctx, a, json.RawMessage(`{"name":"box_status","arguments":`+args+`}`), nil)
		isErr, _ := res["isError"].(bool)
		return res["content"].([]map[string]any)[0]["text"].(string), isErr
	}

	text, isErr := status(`{"note":"  Lost power during job pc.20261210-040000-abcd.  "}`)
	if isErr || !strings.HasPrefix(text, "noted in pc's notes (rev 2; box hosts notes pc shows them)\n") {
		t.Fatalf("note: %v %q", isErr, text)
	}
	// The status after it still shows the host's line.
	if !strings.Contains(text, "notes: gpu Example GPU (box hosts notes pc)") {
		t.Fatalf("status after the note:\n%s", text)
	}
	resp, err := ctl.Notes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := findNotes(resp.Notes, "pc")
	if len(n.Log) != 1 || n.Log[0].Text != "Lost power during job pc.20261210-040000-abcd." || n.Log[0].By != "agent: claude-code t3 thread-1" ||
		n.Specs["gpu"].Value != "Example GPU" || n.Prose != nil {
		t.Fatalf("notes: %+v", n)
	}

	for args, want := range map[string]string{
		`{"host":"pc"}`:              "give note too",
		`{"note":"x","host":"nope"}`: `no host named "nope"`,
		`{"note":"   "}`:             "note is empty",
		`{"note":"` + strings.Repeat("a", controller.MaxNoteEntry+1) + `"}`: "at most 500 characters",
	} {
		if text, isErr := status(args); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s: %v %q, want %q", args, isErr, text, want)
		}
	}
	srv.Close()
	if text, isErr := status(`{"note":"x"}`); !isErr || !strings.HasPrefix(text, "note not saved: ") {
		t.Errorf("manager down: %v %q", isErr, text)
	}
}

func TestAgentBy(t *testing.T) {
	a := &App{Getenv: func(string) string { return "" }}
	if got := a.agentBy(); got != "agent: cli" {
		t.Errorf("no client: %q", got)
	}
	a.Client.Name = "codex"
	a.Thread = strings.Repeat("t", 200)
	if got := a.agentBy(); !strings.HasPrefix(got, "agent: codex t3 ttt") || utf8.RuneCountInString(got) != controller.MaxNoteBy {
		t.Errorf("long thread: %q", got)
	}
}

// With hosts.json, a note without host goes to the default host under its hosts.json name.
func TestBoxStatusNoteDefaultHost(t *testing.T) {
	srv := httptest.NewServer(&controller.MemServer{HostToken: "h", ClientToken: "c", Now: func() time.Time { return notesNow }})
	t.Cleanup(srv.Close)
	dir := writeControllerConfig(t, srv.URL, "c")
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[{"name":"primary","remote":"pc","project":"agents","controller_id":"main-pc"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{Remote: "pc", Project: "agents", Out: io.Discard, Err: io.Discard, Warn: func(string) {}, StateDir: t.TempDir(), Getenv: func(string) string { return "" }}
	got, err := a.addObservation(context.Background(), "", "Line one.\n  Line two.")
	if err != nil || got != "noted in primary's notes (rev 1; box hosts notes primary shows them)" {
		t.Fatalf("%q %v", got, err)
	}
	resp, err := (&controller.Client{URL: srv.URL, Token: "c"}).Notes(context.Background())
	n, _ := findNotes(resp.Notes, "main-pc")
	if err != nil || len(n.Log) != 1 || n.Log[0].Text != "Line one. Line two." || n.Log[0].By != "agent: cli" {
		t.Fatalf("%+v %v", n, err)
	}
}

// An old manager without the notes routes says to redeploy, for a write too.
func TestNoteWriteOnOldManager(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not_found","message":"no such route"}`, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	writeControllerConfig(t, srv.URL, "c")
	a := &App{Remote: "pc", Out: io.Discard, Err: io.Discard, Warn: func(string) {}, StateDir: t.TempDir(), Getenv: func(string) string { return "" }}
	if _, err := a.addObservation(context.Background(), "", "x"); !errors.Is(err, errNotesNotDeployed) {
		t.Fatalf("%v", err)
	}
}

// box app's notes on a host's page (#499): read and saved with the laptop's client token, by owner.
func TestNotesCall(t *testing.T) {
	a, _, _, _ := notesApp(t)
	ctx := context.Background()
	call := func(op, arg string) notesResult {
		t.Helper()
		v, err := a.notesCall(ctx, op, arg)
		if err != nil {
			t.Fatalf("%s %s: %v", op, arg, err)
		}
		return v.(notesResult)
	}
	if r := call("notes", `{"id":"example-pc"}`); !r.OK || !r.Editable || r.Notes.Rev != 0 {
		t.Fatalf("read: %+v", r)
	}
	r := call("notes-save", `{"id":"example-pc","rev":0,"prose":"Old gaming PC.","specs":{"gpu":"Example GPU"}}`)
	if !r.OK || r.Notes.Rev != 1 || r.Notes.Prose.By != "owner" || r.Notes.Specs["gpu"].Value != "Example GPU" {
		t.Fatalf("save: %+v", r)
	}
	if r := call("notes-save", `{"id":"example-pc","rev":0,"prose":"Mine."}`); r.OK || !r.Conflict || !strings.Contains(r.Error, "changed since they were read") {
		t.Fatalf("stale save: %+v", r)
	}
	if _, err := a.notesCall(ctx, "notes", `{"id":"Not A Host"}`); err == nil {
		t.Fatal("a bad ID was asked for")
	}
}

// box setup writes a new host's first notes, and never over notes it already has (#500).
func TestFirstNotes(t *testing.T) {
	a, srv, _, _ := notesApp(t)
	ctx := context.Background()
	cfg, _ := os.UserConfigDir()
	dir := filepath.Join(cfg, "agent-box")
	// As setup has just written it.
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[{"name":"pc","remote":"pc"},{"name":"modal","kind":"modal","endpoint":"https://example.modal.run","token_file":"t"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.firstNotes(ctx, "modal", cloudNotes("Modal cloud runner"), cloudSpecs); got != "notes: wrote modal's first notes; box hosts notes edit modal changes them" {
		t.Fatalf("first: %q", got)
	}
	ctl := &controller.Client{URL: srv.URL, Token: "client-secret"}
	n, err := ctl.HostNotes(ctx, "modal")
	if err != nil || n.Rev != 1 || n.Prose.Text != cloudNotes("Modal cloud runner") || n.Prose.By != "box setup" || n.Specs["availability"].Value != cloudSpecs["availability"] {
		t.Fatalf("notes: %+v %v", n, err)
	}
	// Run again (a changed cap, say): the owner's notes since stay as they are.
	if _, err := ctl.PutNotes(ctx, "modal", controller.PutNotesRequest{Rev: 1, By: "owner", Prose: "Mine."}); err != nil {
		t.Fatal(err)
	}
	if got := a.firstNotes(ctx, "modal", cloudNotes("Modal cloud runner"), cloudSpecs); !strings.Contains(got, "has some already, kept") {
		t.Fatalf("again: %q", got)
	}
	if n, _ := ctl.HostNotes(ctx, "modal"); n.Prose.Text != "Mine." {
		t.Fatalf("overwritten: %+v", n)
	}
	srv.Close()
	if got := a.firstNotes(ctx, "modal", cloudNotes("Modal cloud runner"), cloudSpecs); !strings.HasPrefix(got, "notes: not written (") {
		t.Fatalf("manager down: %q", got)
	}
	// A manager from before notes answers 404.
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	writeControllerConfigInDir(t, dir, old.URL, "client-secret")
	if got := a.firstNotes(ctx, "modal", cloudNotes("Modal cloud runner"), cloudSpecs); !strings.Contains(got, "redeploy it") {
		t.Fatalf("manager down: %q", got)
	}
	setTestConfigDir(t) // a config folder without controller.json
	if got := a.firstNotes(ctx, "modal", cloudNotes("Modal cloud runner"), cloudSpecs); got != "" {
		t.Fatalf("no manager: %q", got)
	}
}
