package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestCacheDiskSample(t *testing.T) {
	const gib = int64(1 << 30)
	withCache := func(name string, used, total int64) instance {
		return instance{
			Name:   name,
			Status: "Running",
			State:  &instanceState{Disk: map[string]diskUsage{"cache": {Usage: used, Total: total}}},
		}
	}
	for name, tc := range map[string]struct {
		insts     []instance
		want      string
		wantKnown bool
	}{
		"no instances":  {nil, "", false},
		"nil state":     {[]instance{{Name: "a", Status: "Stopped"}}, "", false},
		"zero total":    {[]instance{withCache("a", 10*gib, 0)}, "", false},
		"below 80%":     {[]instance{withCache("a", 39*gib, 50*gib)}, "", true},
		"exact 80%":     {[]instance{withCache("a", 40*gib, 50*gib)}, "box: warning: shared /cache is 80% full (40GiB of 50GiB)", true},
		"84% of 50GiB":  {[]instance{withCache("a", 42*gib+300*(1<<20), 50*gib)}, "box: warning: shared /cache is 84% full (42.3GiB of 50GiB)", true},
		"skips stopped": {[]instance{{Name: "s", Status: "Stopped"}, withCache("r", 45*gib, 50*gib)}, "box: warning: shared /cache is 90% full (45GiB of 50GiB)", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, known := cacheDiskSample(tc.insts)
			if got != tc.want || known != tc.wantKnown {
				t.Errorf("cacheDiskSample = (%q, %v), want (%q, %v)", got, known, tc.want, tc.wantKnown)
			}
		})
	}
}

func TestMCPBoxRunCacheWarning(t *testing.T) {
	const gib = int64(1 << 30)
	dir := newRepo(t)

	cache := func(used int64) *instanceState {
		return &instanceState{Disk: map[string]diskUsage{"cache": {Usage: used, Total: 50 * gib}}}
	}
	for name, tc := range map[string]struct {
		f    *fakePC
		want string
	}{
		"running box": {&fakePC{insts: []instance{{Name: "my-repo", Status: "Running", State: cache(42 * gib)}}},
			"box: warning: shared /cache is 84% full (42GiB of 50GiB)"},
		"cold start, before watchPause ticks": {&fakePC{launched: func(f *fakePC) {
			for i := range f.insts {
				f.insts[i].State = cache(43 * gib)
			}
		}}, "box: warning: shared /cache is 86% full (43GiB of 50GiB)"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.f.t, tc.f.mode, tc.f.log, tc.f.exit = t, "full", "hi\n", "0\n"
			a, _ := testApp(tc.f)
			a.InlineWait = 5 * time.Second
			a.PausePoll = time.Hour // ensure quick runs finish before watchPause ticks
			text, st := pushEnv{a: a}.call(t, "box_run", map[string]any{"dir": dir, "command": "echo hi", "push": false,
				"reason": "Check shared cache disk warning in box_run result."})
			if got, _ := st["warnings"].([]any); len(got) != 1 || got[0] != tc.want || !strings.Contains(text, tc.want) {
				t.Fatalf("warnings = %v, want [%q]\n%s", st["warnings"], tc.want, text)
			}
		})
	}

	t.Run("warns from watchPause when box was launched on empty host", func(t *testing.T) {
		f := &fakePC{
			t:     t,
			mode:  "full",
			block: true,
			launched: func(f *fakePC) {
				for i := range f.insts {
					f.insts[i].State = cache(41 * gib)
				}
			},
		}
		a, _ := testApp(f)
		a.PausePoll = 5 * time.Millisecond
		a.InlineWait = 40 * time.Millisecond
		var warnings []string
		a.Warn = func(msg string) { warnings = append(warnings, msg) }
		_, err := a.Run(context.Background(), RunOpts{
			Dir:    dir,
			Cmd:    []string{"sleep 10"},
			Wait:   40 * time.Millisecond,
			Reason: "Verify watchPause picks up /cache warning on fresh launch.",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		want := "box: warning: shared /cache is 82% full (41GiB of 50GiB)"
		if len(warnings) != 1 || warnings[0] != want {
			t.Fatalf("warnings = %v, want [%q]", warnings, want)
		}
	})
}
