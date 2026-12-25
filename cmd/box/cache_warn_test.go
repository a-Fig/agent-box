package main

import (
	"strings"
	"testing"
	"time"
)

func TestCacheWarning(t *testing.T) {
	const gib = int64(1 << 30)
	withCache := func(name string, used, total int64) instance {
		return instance{
			Name:   name,
			Status: "Running",
			State:  &instanceState{Disk: map[string]diskUsage{"cache": {Usage: used, Total: total}}},
		}
	}
	for name, tc := range map[string]struct {
		insts []instance
		want  string
	}{
		"no instances":  {nil, ""},
		"nil state":     {[]instance{{Name: "a", Status: "Stopped"}}, ""},
		"zero total":    {[]instance{withCache("a", 10*gib, 0)}, ""},
		"below 80%":     {[]instance{withCache("a", 39*gib, 50*gib)}, ""},
		"exact 80%":     {[]instance{withCache("a", 40*gib, 50*gib)}, "box: warning: shared /cache is 80% full (40GiB of 50GiB)"},
		"84% of 50GiB":  {[]instance{withCache("a", 42*gib+300*(1<<20), 50*gib)}, "box: warning: shared /cache is 84% full (42.3GiB of 50GiB)"},
		"skips stopped": {[]instance{{Name: "s", Status: "Stopped"}, withCache("r", 45*gib, 50*gib)}, "box: warning: shared /cache is 90% full (45GiB of 50GiB)"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := cacheWarning(tc.insts); got != tc.want {
				t.Errorf("cacheWarning = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMCPBoxRunCacheWarning(t *testing.T) {
	const gib = int64(1 << 30)
	dir := newRepo(t)

	f := &fakePC{t: t, mode: "full", log: "hi\n", exit: "0\n", insts: []instance{{Name: "my-repo", Status: "Running",
		State: &instanceState{Disk: map[string]diskUsage{"cache": {Usage: 42 * gib, Total: 50 * gib}}}}}}
	a, _ := testApp(f)
	a.InlineWait = 5 * time.Second
	text, st := pushEnv{a: a}.call(t, "box_run", map[string]any{"dir": dir, "command": "echo hi", "push": false,
		"reason": "Check shared cache disk warning in box_run result."})
	want := "box: warning: shared /cache is 84% full (42GiB of 50GiB)"
	if got, _ := st["warnings"].([]any); len(got) != 1 || got[0] != want || !strings.Contains(text, want) {
		t.Fatalf("warnings = %v, want [%q]\n%s", st["warnings"], want, text)
	}
}
