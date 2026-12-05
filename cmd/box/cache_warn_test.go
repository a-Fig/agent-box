package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	runCall := func(t *testing.T, f *fakePC) (text string, warnings []string) {
		t.Helper()
		a, _ := testApp(f)
		a.InlineWait = 5 * time.Second
		a.PausePoll = time.Hour // ensure quick runs finish before watchPause ticks
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "box_run",
				"arguments": map[string]any{
					"dir":     dir,
					"command": "echo hi",
					"reason":  "Check shared cache disk warning in box_run result.",
					"push":    false,
				},
			},
		})
		var out bytes.Buffer
		if err := serveMCP(context.Background(), a, bytes.NewReader(append(req, '\n')), &out); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				Structured struct {
					Warnings []string `json:"warnings"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		found := false
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			reply = struct {
				ID     json.RawMessage `json:"id"`
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					Structured struct {
						Warnings []string `json:"warnings"`
					} `json:"structuredContent"`
				} `json:"result"`
			}{}
			if err := json.Unmarshal([]byte(line), &reply); err != nil {
				t.Fatalf("decode line %q: %v", line, err)
			}
			if len(reply.ID) > 0 {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no RPC reply in %s", out.String())
		}
		return reply.Result.Content[0].Text, reply.Result.Structured.Warnings
	}

	t.Run("warns at 80% or more", func(t *testing.T) {
		f := &fakePC{
			t:    t,
			mode: "full",
			insts: []instance{{
				Name:   "my-repo",
				Status: "Running",
				State:  &instanceState{Disk: map[string]diskUsage{"cache": {Usage: 42 * gib, Total: 50 * gib}}},
			}},
			log:  "hi\n",
			exit: "0\n",
		}
		text, warnings := runCall(t, f)
		want := "box: warning: shared /cache is 84% full (42GiB of 50GiB)"
		if len(warnings) != 1 || warnings[0] != want {
			t.Fatalf("warnings = %v, want [%q]", warnings, want)
		}
		if !strings.Contains(text, want) {
			t.Fatalf("text missing warning %q:\n%s", want, text)
		}
	})

	t.Run("silent below 80%", func(t *testing.T) {
		f := &fakePC{
			t:    t,
			mode: "full",
			insts: []instance{{
				Name:   "my-repo",
				Status: "Running",
				State:  &instanceState{Disk: map[string]diskUsage{"cache": {Usage: 35 * gib, Total: 50 * gib}}},
			}},
			log:  "hi\n",
			exit: "0\n",
		}
		text, warnings := runCall(t, f)
		if len(warnings) != 0 {
			t.Fatalf("warnings = %v, want none", warnings)
		}
		if strings.Contains(text, "shared /cache") {
			t.Fatalf("unexpected cache warning in text:\n%s", text)
		}
	})

	t.Run("warns on cold-start quick run before watchPause ticks", func(t *testing.T) {
		f := &fakePC{
			t:    t,
			mode: "full",
			launched: func(f *fakePC) {
				for i := range f.insts {
					f.insts[i].State = &instanceState{
						Disk: map[string]diskUsage{"cache": {Usage: 43 * gib, Total: 50 * gib}},
					}
				}
			},
			log:  "hi\n",
			exit: "0\n",
		}
		text, warnings := runCall(t, f)
		want := "box: warning: shared /cache is 86% full (43GiB of 50GiB)"
		if len(warnings) != 1 || warnings[0] != want {
			t.Fatalf("warnings = %v, want [%q]", warnings, want)
		}
		if !strings.Contains(text, want) {
			t.Fatalf("text missing warning %q:\n%s", want, text)
		}
	})

	t.Run("warns from watchPause when box was launched on empty host", func(t *testing.T) {
		f := &fakePC{
			t:     t,
			mode:  "full",
			block: true,
			launched: func(f *fakePC) {
				for i := range f.insts {
					f.insts[i].State = &instanceState{
						Disk: map[string]diskUsage{"cache": {Usage: 41 * gib, Total: 50 * gib}},
					}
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
