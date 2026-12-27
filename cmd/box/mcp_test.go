package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMCP(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "agent-box", Status: "Running", Config: map[string]string{"user.expires": "2026-11-24T00:00:00Z"}}}}
	a, _ := testApp(f)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"box_ls","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"box_new","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"box_run","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"nope"}`,
		`not json`,
	}, "\n")
	var out bytes.Buffer
	if err := serveMCP(context.Background(), a, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		ID     *int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			Tools           []tool `json:"tools"`
			Content         []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	got := map[int]reply{}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 8 { // no reply to the notification, and tools/list_changed after it
		t.Fatalf("got %d replies:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[1], `"method":"notifications/tools/list_changed"`) {
		t.Errorf("second line = %s, want tools/list_changed after initialized", lines[1])
	}
	for _, l := range lines {
		var r reply
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("bad reply %q: %v", l, err)
		}
		id := -1
		if r.ID != nil {
			id = *r.ID
		}
		got[id] = r
	}

	if v := got[1].Result.ProtocolVersion; v != "2025-03-26" {
		t.Errorf("protocolVersion = %q", v)
	}
	var names []string
	for _, tl := range got[2].Result.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "box_status,box_run,box_job,box_cancel,box_pull,box_expose,box_tell" {
		t.Errorf("tools = %v", names)
	}
	for _, id := range []int{3, 4} { // CLI only now
		if r := got[id].Result; !r.IsError || !strings.Contains(r.Content[0].Text, "unknown tool") {
			t.Errorf("removed tool %d = %+v", id, r)
		}
	}
	if !got[5].Result.IsError {
		t.Error("box_run without arguments didn't fail")
	}
	if e := got[6].Error; e == nil || e.Code != -32601 {
		t.Errorf("unknown method error = %+v", e)
	}
	if e := got[-1].Error; e == nil || e.Code != -32700 {
		t.Errorf("parse error = %+v", e)
	}
}

func TestMCPJobIDSurvivesLongLog(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "agent-box", Status: "Running"}},
		log: strings.Repeat("x", 40<<10) + "\n", exit: "4\n"}
	a, _ := testApp(f)
	text, st := pushEnv{a: a}.call(t, "box_job", map[string]any{"id": "agent-box.20261123-120000-0001"})
	// Claude Code shows structuredContent, not the text, when a result has both
	// (#33): the log tail must be there too.
	if st["job"] != "agent-box.20261123-120000-0001" || st["box"] != "agent-box" || st["state"] != stateDone || st["exitCode"] != 4.0 || !strings.Contains(fmt.Sprint(st["tail"]), "xxx") {
		t.Errorf("structuredContent = %.500v", st)
	}
	first, rest, _ := strings.Cut(text, "\n")
	if first != "job agent-box.20261123-120000-0001 on box agent-box: done, exit code: 4" {
		t.Errorf("first line = %q", first)
	}
	if !strings.HasPrefix(rest, "source unknown\n[earlier output cut]") {
		t.Errorf("source or truncated log missing: %.65q", rest)
	}
}

func TestMCPCancelDetaches(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "agent-box", Status: "Running"}}, script: "running - 0\n", block: true}
	a, _ := testApp(f)
	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- serveMCP(context.Background(), a, pr, &out) }()
	io.WriteString(pw, `{"jsonrpc":"2.0","id":"r7","method":"tools/call","params":{"name":"box_job","arguments":{"id":"agent-box.20261123-120000-0001"}}}`+"\n")
	io.WriteString(pw, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"r7","reason":"user"}}`+"\n")
	pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled call kept running")
	}
	if out.Len() != 0 {
		t.Errorf("replied to a cancelled request: %s", out.String())
	}
	if c := f.callList(); c != "exec exec" {
		t.Errorf("incus calls = %q, want only the log probe and follow", c)
	}
}

func TestMCPRunCancelDetaches(t *testing.T) {
	f := &fakePC{t: t, block: true}
	a, _ := testApp(f)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	input, request := io.Pipe()
	defer request.Close()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- serveMCP(ctx, a, input, &out) }()
	io.WriteString(request, `{"jsonrpc":"2.0","id":"run","method":"tools/call","params":{"name":"box_run","arguments":{"dir":`+jsonString(newRepo(t))+`,"command":"true","new":true,"reason":"Run the tests in a box for this change."}}}`+"\n")
	for !strings.Contains(f.callList(), "file file exec exec") {
		select {
		case <-ctx.Done():
			t.Fatalf("never followed job: %s", f.callList())
		case <-time.After(10 * time.Millisecond):
		}
	}
	io.WriteString(request, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"run"}}`+"\n")
	request.Close()
	if err := <-done; err != nil || ctx.Err() != nil || out.Len() != 0 {
		t.Fatalf("after cancellation: %v, reply %q", err, out.String())
	}
	if f.names() != "my-repo-0002" {
		t.Error("cancellation deleted the box")
	}
}

func TestMCPSubmoduleWarningSurvivesLongLog(t *testing.T) {
	repo := newRepo(t)
	gitT(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", newRepo(t), "dependency")
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}, log: strings.Repeat("x", 40<<10), exit: "0"}
	a, _ := testApp(f)
	text, st := pushEnv{a: a}.call(t, "box_run", map[string]any{"dir": repo, "command": "true", "reason": "Run the tests in a box for this change."})
	const warning = "box: warning: submodules aren't synced and will be empty in the box: dependency"
	if got, _ := st["warnings"].([]any); len(got) != 1 || got[0] != warning {
		t.Errorf("warnings = %q", got)
	}
	if got := strings.SplitN(text, "\n", 5); len(got) < 4 ||
		got[1] != warning || !strings.HasPrefix(got[2], "source ") || got[3] != "[earlier output cut]" {
		t.Error("warning and source were not shown ahead of the truncated log")
	}
}

// box_run as a client sends it: without a reason nothing runs and the error
// says what to send; with one, the result carries the log's tail.
func TestMCPRunNeedsAReason(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}, log: "ok\n", exit: "0"}
	a, _ := testApp(f)
	repo := jsonString(newRepo(t))
	for reason, want := range map[string]string{
		``: `reason is required: give reason one or two sentences`,
		`,"reason":"Run the tests in a box for this change."`: `\nok\n","source"`,
	} {
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"box_run","arguments":{"dir":` + repo + `,"command":"go test ./..."` + reason + `}}}`
		var out bytes.Buffer
		if err := serveMCP(context.Background(), a, strings.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, want) {
			t.Errorf("box_run with %q = %s", reason, got)
		}
	}
	if len(f.starts) != 1 {
		t.Errorf("%d jobs started, want 1", len(f.starts))
	}
}

// An agent that hasn't read the schema sends timeout "900" (#312): a bare
// number is seconds, and a value that is neither says the expected form.
func TestMCPDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"": time.Minute, "900": 15 * time.Minute, "15m": 15 * time.Minute, "90s": 90 * time.Second} {
		if got, err := mcpDuration("timeout", in, time.Minute); err != nil || got != want {
			t.Errorf("mcpDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	_, err := mcpDuration("timeout", "soon", 0)
	if err == nil || err.Error() != `timeout takes a duration like "15m" or a number of seconds, not "soon"` {
		t.Errorf("bad value's error = %v", err)
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 4}
	b.Write([]byte("abc"))
	b.Write([]byte("def"))
	if s := b.String(); s != "[earlier output cut]\ncdef" {
		t.Errorf("tail = %q", s)
	}
}

// A result with a digest, or of a job still running, keeps only the last 4 KiB of output, from a
// line start, and says where the rest is, while the box holds the log. A finished run with no
// digest, one that failed though its tests passed, and the end recorded on the laptop once the box
// is gone keep it all (#331, #714).
func TestDigestShortensTail(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 20<<10; i++ {
		fmt.Fprintf(&b, "daemon log line %d \u2713\n", i)
	}
	b.WriteString("--- FAIL: TestX\nFAIL\n")
	lines := b.String()
	// 9 KiB of 3-byte runes and one newline, at the very end, shifted a byte so the cut lands
	// inside a rune.
	oneLine := strings.Repeat("\u2713", 3<<10) + "!\n"
	fail := "FAIL: 1 of 9 tests failed (go test)\n"
	result := func(r JobResult, log string) (text, tail string) {
		res := jobResult(r, nil, log, nil)
		b, _ := json.Marshal(res["structuredContent"])
		var out struct{ Tail string }
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return res["content"].([]map[string]any)[0]["text"].(string), out.Tail
	}
	for _, tc := range []struct {
		name  string
		r     JobResult
		log   string
		short bool
	}{
		{"failed tests", JobResult{Job: "j", State: stateDone, Code: 1, Digest: fail}, lines, true},
		{"failed tests, one long line", JobResult{Job: "j", State: stateDone, Code: 1, Digest: fail}, oneLine, true},
		{"failed tests, short log", JobResult{Job: "j", State: stateDone, Code: 1, Digest: fail}, "FAIL\n", false},
		{"failed tests, box gone", JobResult{Job: "j", State: stateDone, Code: 1, Digest: fail, recorded: true}, lines, false},
		{"passed", JobResult{Job: "j", State: stateDone, Code: 0, Digest: "PASS: 9 tests passed (go test)\n"}, lines, true},
		{"passed, box gone", JobResult{Job: "j", State: stateDone, Code: 0, Digest: "PASS: 9 tests passed (go test)\n", recorded: true}, lines, false},
		{"tests passed, the run failed", JobResult{Job: "j", State: stateDone, Code: 1, Digest: "PASS: 9 tests passed (go test)\n"}, lines, false},
		{"still running", JobResult{Job: "j", State: stateDetached}, lines, true},
		{"a later report failed", JobResult{Job: "j", State: stateDone, Code: 1, Digest: "PASS: 9 tests passed (go test)\nFAIL: 1 of 3 tests failed (vitest)\n"}, lines, true},
		{"no digest", JobResult{Job: "j", State: stateDone, Code: 1}, lines, false},
	} {
		text, got := result(tc.r, tc.log)
		if !strings.HasSuffix(text, got) {
			t.Errorf("%s: the text doesn't end with the tail", tc.name)
		}
		if !tc.short {
			if got != tc.log {
				t.Errorf("%s: tail cut to %d bytes, want all %d", tc.name, len(got), len(tc.log))
			}
			continue
		}
		note, rest, _ := strings.Cut(got, "\n")
		if !strings.Contains(note, "box_job with offset or limit") || len(rest) > digestTail || len(rest) < digestTail-64 ||
			!strings.HasSuffix(tc.log, rest) || !utf8.ValidString(rest) {
			t.Errorf("%s: tail = %q..., %d bytes", tc.name, got[:min(len(got), 160)], len(rest))
		}
	}
}
