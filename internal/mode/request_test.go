package mode

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func reqJSON(t *testing.T, m Mode, at time.Time) string {
	t.Helper()
	b, err := json.Marshal(ModeRequest{Mode: m, At: at, By: "phone"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func handshakeMgr(f *fake, start Mode) (*Manager, *[]Mode) {
	m := New(f, start)
	m.Handshake = true
	var saved []Mode
	m.Persist = func(c Mode, _ time.Time) { saved = append(saved, c) }
	return m, &saved
}

func storedChoice(t *testing.T, f *fake) chosenValue {
	t.Helper()
	var v chosenValue
	if err := json.Unmarshal([]byte(f.project[ProjectChosenKey]), &v); err != nil {
		t.Fatalf("chosen key %q: %v", f.project[ProjectChosenKey], err)
	}
	return v
}

func TestRequestIsAdoptedStoredPersistedAndCleared(t *testing.T) {
	f := newFake()
	at := t0.Add(-time.Minute)
	f.project[ProjectModeRequestKey] = reqJSON(t, Shared, at)
	m, saved := handshakeMgr(f, Full)
	st := tick(m, 0)
	if st.Chosen != Shared || st.Err != nil {
		t.Fatalf("status %+v", st)
	}
	if v := storedChoice(t, f); v.Mode != Shared || !v.At.Equal(at) {
		t.Fatalf("stored %+v", v)
	}
	if f.project[ProjectModeRequestKey] != "" {
		t.Fatalf("request not cleared: %q", f.project[ProjectModeRequestKey])
	}
	if f.project[ProjectModeKey] != "shared" {
		t.Fatalf("mode label %q", f.project[ProjectModeKey])
	}
	if len(*saved) != 1 || (*saved)[0] != Shared {
		t.Fatalf("persisted %v", *saved)
	}
}

func TestRequestOlderThanTenMinutesIsDroppedAndCleared(t *testing.T) {
	f := newFake()
	f.project[ProjectModeRequestKey] = reqJSON(t, MyPC, t0.Add(-RequestMaxAge-time.Second))
	m, saved := handshakeMgr(f, Full)
	if st := tick(m, 0); st.Chosen != Full {
		t.Fatalf("a stale request was applied: %+v", st)
	}
	if f.project[ProjectModeRequestKey] != "" || len(*saved) != 0 || f.project[ProjectChosenKey] != "" {
		t.Fatalf("request=%q saved=%v chosen=%q", f.project[ProjectModeRequestKey], *saved, f.project[ProjectChosenKey])
	}
}

func TestLastChoiceWinsByTime(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	m.SetChosenAt(MyPC, t0) // a click at t0
	f.project[ProjectModeRequestKey] = reqJSON(t, Shared, t0.Add(-time.Second))
	if st := tick(m, time.Second); st.Chosen != MyPC {
		t.Fatalf("an older request beat a newer click: %+v", st)
	}
	if f.project[ProjectModeRequestKey] != "" {
		t.Fatal("the losing request stays")
	}
	f.project[ProjectModeRequestKey] = reqJSON(t, Shared, t0.Add(2*time.Second))
	if st := tick(m, 3*time.Second); st.Chosen != Shared {
		t.Fatalf("a newer request lost to an older click: %+v", st)
	}
}

func TestClickIsStoredInTheProject(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	m.SetChosenAt(Shared, t0)
	tick(m, 0)
	if v := storedChoice(t, f); v.Mode != Shared || !v.At.Equal(t0) {
		t.Fatalf("stored %+v", v)
	}
}

func TestUnreadableOrUnknownRequestIsCleared(t *testing.T) {
	for _, raw := range []string{"not json", `{"mode":"turbo","at":"2026-01-01T11:59:00Z","by":"x"}`} {
		f := newFake()
		f.project[ProjectModeRequestKey] = raw
		m, _ := handshakeMgr(f, Full)
		if st := tick(m, 0); st.Chosen != Full || f.project[ProjectModeRequestKey] != "" {
			t.Fatalf("%q: %+v request=%q", raw, st, f.project[ProjectModeRequestKey])
		}
	}
}

// What the headless enforcer chooses survives its hand-over to the tray, and
// the other way round: a fresh manager adopts the stored pick before applying.
func TestChosenModeIsTheProjectsAcrossEnforcers(t *testing.T) {
	f := newFake()
	headless, _ := handshakeMgr(f, Full) // Full is its default, not a choice
	f.project[ProjectModeRequestKey] = reqJSON(t, MyPC, t0.Add(-time.Minute))
	if st := tick(headless, 0); st.Chosen != MyPC {
		t.Fatalf("headless: %+v", st)
	}
	tray, saved := handshakeMgr(f, Shared) // its boxtray.json says Shared
	tray.SeedChosen = true
	if st := tick(tray, time.Minute); st.Chosen != MyPC {
		t.Fatalf("tray did not adopt the project's pick: %+v", st)
	}
	if len(*saved) != 1 || (*saved)[0] != MyPC {
		t.Fatalf("tray persisted %v", *saved)
	}
	tray.SetChosenAt(Full, t0.Add(2*time.Minute)) // Tyler clicks, then logs off
	tick(tray, 3*time.Minute)
	headless2, _ := handshakeMgr(f, Full)
	if st := tick(headless2, 4*time.Minute); st.Chosen != Full {
		t.Fatalf("headless after logoff: %+v", st)
	}
}

func TestNothingIsStoredUntilSomeoneChooses(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full) // headless: a default, not a choice
	tick(m, 0)
	if f.project[ProjectChosenKey] != "" {
		t.Fatalf("a default was stored: %q", f.project[ProjectChosenKey])
	}
	tray, _ := handshakeMgr(f, Shared)
	tray.SeedChosen = true // the tray's saved pick seeds an empty project
	tick(tray, time.Minute)
	if v := storedChoice(t, f); v.Mode != Shared {
		t.Fatalf("stored %+v", v)
	}
}

// A new enforcer applies nothing until it has read the project's chosen mode.
func TestNothingIsAppliedUntilTheChosenModeWasRead(t *testing.T) {
	f := newFake("a", "Running")
	f.project[ProjectChosenKey] = `{"mode":"mypc","at":"2026-01-01T11:00:00Z"}`
	f.failOn = "project get"
	m, _ := handshakeMgr(f, Full)
	if st := tick(m, 0); !st.Down || st.Err == nil {
		t.Fatalf("status %+v", st)
	}
	equal(t, f.take(), nil) // Full's default was not applied to the box
	f.failOn = ""
	if st := tick(m, 5*time.Second); st.Chosen != MyPC {
		t.Fatalf("status %+v", st)
	}
	equal(t, f.take(), []string{"project user.agent-box.mode=mypc", "pause a"})
}

// racy lets a second request arrive while the first is being handled.
type racy struct {
	*fake
	second string
}

func (r *racy) SetProjectConfig(ctx context.Context, k, v string) error {
	err := r.fake.SetProjectConfig(ctx, k, v)
	if k == ProjectChosenKey && r.second != "" {
		r.project[ProjectModeRequestKey], r.second = r.second, ""
	}
	return err
}

func TestASecondRequestArrivingMeanwhileIsNotCleared(t *testing.T) {
	f := newFake()
	f.project[ProjectModeRequestKey] = reqJSON(t, Shared, t0.Add(-2*time.Minute))
	second := reqJSON(t, MyPC, t0.Add(-time.Minute))
	m := New(&racy{f, second}, Full)
	m.Handshake = true
	if st := tick(m, 0); st.Chosen != Shared {
		t.Fatalf("first: %+v", st)
	}
	if f.project[ProjectModeRequestKey] != second {
		t.Fatalf("the second request was cleared: %q", f.project[ProjectModeRequestKey])
	}
	if st := tick(m, time.Second); st.Chosen != MyPC || f.project[ProjectModeRequestKey] != "" {
		t.Fatalf("second: %+v", st)
	}
}

// Seeding an empty project stores the tray's old pick under the time of
// seeding, but that must not make a slightly older request look outdated.
func TestSeedingDoesNotOutdateARecentRequest(t *testing.T) {
	f := newFake()
	f.project[ProjectModeRequestKey] = reqJSON(t, MyPC, t0.Add(-time.Minute))
	m, _ := handshakeMgr(f, Shared)
	m.SeedChosen = true
	if st := tick(m, 0); st.Chosen != MyPC {
		t.Fatalf("%+v", st)
	}
	if v := storedChoice(t, f); v.Mode != MyPC {
		t.Fatalf("stored %+v", v)
	}
}

// A pick saved on Windows while WSL was off and the project's: the newer wins.
func TestSavedPickAndTheProjectsTheNewerWins(t *testing.T) {
	for _, c := range []struct {
		name    string
		project string
		want    Mode
		wantAt  time.Time
		writes  bool
	}{
		{"project newer", `{"mode":"shared","at":"` + t0.Add(time.Minute).Format(time.RFC3339) + `"}`, Shared, t0.Add(time.Minute), false},
		{"saved newer", `{"mode":"shared","at":"` + t0.Add(-time.Minute).Format(time.RFC3339) + `"}`, MyPC, t0, true},
		{"the same", `{"mode":"mypc","at":"` + t0.Format(time.RFC3339) + `"}`, MyPC, t0, false},
		{"none in the project", "", MyPC, t0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			f.project[ProjectChosenKey] = c.project
			writes := 0
			f.onSet = func(k, _ string) {
				if k == ProjectChosenKey {
					writes++
				}
			}
			m, _ := handshakeMgr(f, Full)
			m.SetSaved(MyPC, t0)
			if st := tick(m, 2*time.Minute); st.Chosen != c.want || st.Err != nil {
				t.Fatalf("status %+v, want %s", st, c.want)
			}
			if v := storedChoice(t, f); v.Mode != c.want || !v.At.Equal(c.wantAt) || (writes == 1) != c.writes || writes > 1 {
				t.Fatalf("stored %+v with %d writes", v, writes)
			}
		})
	}
}

func TestSeededPickIsPersistedWithoutATime(t *testing.T) {
	f := newFake()
	m := New(f, MyPC)
	m.Handshake, m.SeedChosen = true, true
	var saved Mode
	m.Persist = func(c Mode, at time.Time) {
		if !at.IsZero() {
			t.Errorf("persisted %s at %s", c, at)
		}
		saved = c
	}
	tick(m, 0)
	if v := storedChoice(t, f); saved != MyPC || v.Mode != MyPC || v.At.IsZero() {
		t.Fatalf("stored %+v, persisted %q", v, saved)
	}
}

// With the host off on purpose, neither Release memory nor Quit calls Incus.
func TestNothingIsStoredWhileTheHostIsOff(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	off := true
	m.HostOff = func(context.Context) bool { return off }
	m.SetChosenAt(MyPC, t0)
	if !m.BeginRelease(context.Background()) {
		t.Fatal("BeginRelease")
	}
	m.EndRelease()
	if stored, err := m.StorePending(context.Background()); stored || err != nil {
		t.Fatalf("stored %v, %v", stored, err)
	}
	if f.project[ProjectChosenKey] != "" {
		t.Fatalf("stored %q with the host off", f.project[ProjectChosenKey])
	}
	off = false
	tick(m, 0)
	if v := storedChoice(t, f); v.Mode != MyPC || !v.At.Equal(t0) {
		t.Fatalf("stored %+v once the host is back", v)
	}
}

func TestOpenOperationsCoverEveryProjectAndSkipEndedOnes(t *testing.T) {
	var calls [][]string
	c := CLI{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "list" {
			return []byte(`[{"name":"a","project":"other","status":"Running"}]`), nil
		}
		return []byte(`[{"description":"Executing command","status":"Running"},{"status":"Success"},{"status":"Failure"},{"status":"Cancelled"}]`), nil
	}}
	ops, err := c.OpenOperations(context.Background())
	if err != nil || len(ops) != 1 || ops[0].Description != "Executing command" {
		t.Fatalf("operations %v, %v", ops, err)
	}
	ins, err := c.ListAll(context.Background())
	if err != nil || len(ins) != 1 || ins[0].Project != "other" {
		t.Fatalf("instances %v, %v", ins, err)
	}
	for _, args := range calls {
		if !slices.Contains(args, "--all-projects") {
			t.Errorf("%v doesn't cover every project", args)
		}
	}
}

func TestHandshakeOffTouchesNoRequestKeys(t *testing.T) {
	f := newFake()
	f.project[ProjectModeRequestKey] = reqJSON(t, MyPC, t0)
	m := New(f, Full)
	if st := tick(m, 0); st.Chosen != Full || f.project[ProjectModeRequestKey] == "" {
		t.Fatalf("%+v", st)
	}
}

func TestReleaseStoresAPickNoTickStored(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	tick(m, 0) // synced: the project holds nothing newer
	m.SetChosenAt(MyPC, t0.Add(time.Second))
	if !m.BeginRelease(context.Background()) {
		t.Fatal("BeginRelease")
	}
	defer m.EndRelease()
	if v := storedChoice(t, f); v.Mode != MyPC || !v.At.Equal(t0.Add(time.Second)) {
		t.Fatalf("stored %+v, want my-pc from the click", v)
	}
}

// A pick made while the release writes the previous one is written too, so
// the project ends with the latest pick (#204).
func TestReleaseStoresAPickMadeDuringItsWrite(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	tick(m, 0)
	m.SetChosenAt(MyPC, t0.Add(time.Second))
	f.onSet = func(k, _ string) {
		if k == ProjectChosenKey {
			f.onSet = nil
			m.SetChosenAt(Shared, t0.Add(2*time.Second))
		}
	}
	if !m.BeginRelease(context.Background()) {
		t.Fatal("BeginRelease")
	}
	defer m.EndRelease()
	if v := storedChoice(t, f); v.Mode != Shared || !v.At.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("stored %+v, want shared, picked during the write", v)
	}
}

func TestStorePendingStoresTheLatestPick(t *testing.T) {
	f := newFake()
	m, _ := handshakeMgr(f, Full)
	tick(m, 0)
	if stored, err := m.StorePending(context.Background()); stored || err != nil {
		t.Fatalf("nothing pending: got %v, %v", stored, err)
	}
	if _, ok := f.project[ProjectChosenKey]; ok {
		t.Fatal("wrote with nothing pending")
	}
	m.SetChosenAt(MyPC, t0.Add(time.Second))
	f.onSet = func(k, _ string) {
		if k == ProjectChosenKey {
			f.onSet = nil
			m.SetChosenAt(Shared, t0.Add(2*time.Second))
		}
	}
	if stored, err := m.StorePending(context.Background()); !stored || err != nil {
		t.Fatalf("got %v, %v", stored, err)
	}
	if v := storedChoice(t, f); v.Mode != Shared {
		t.Fatalf("stored %+v, want shared", v)
	}
}

// StorePending waits for the tick lock, but no longer than ctx allows.
func TestStorePendingGivesUpAtTheDeadline(t *testing.T) {
	m, _ := handshakeMgr(newFake(), Full)
	m.SetChosenAt(MyPC, t0)
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.StorePending(ctx); err == nil {
		t.Fatal("want an error once the deadline passes")
	}
}
