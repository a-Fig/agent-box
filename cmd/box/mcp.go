package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/version"
)

// A hand-written MCP server: JSON-RPC 2.0, one message per line on stdio.

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// OutputSchema describes structuredContent, for the job tools.
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// How long a throwaway is kept after its job, and its first minutes safe from eviction.
var keptMinutes, overflowMinutes = strconv.Itoa(int(endedKeep.Minutes())), strconv.Itoa(int(jobrun.OverflowKeep.Minutes()))

var pausedHint = "state refused (exit 75): nothing started or queued; capacity results name the limiting resource and may suggest a smaller size. Paused jobs (exit 75) resume if the owner switches out of My PC within " + frozenWindow + ", otherwise they are lost; resumed jobs report when they were paused so you can check network-sensitive steps even on exit 0. Exit 75 with state done is the command's own exit code."

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

var tools = []tool{
	{"box_status", `Check host capacity before offloading: mode, room by size, GPU, queue, and notes for each configured host (cloud hosts report running jobs, spend, and cap; asleep overflow hosts wake in 20-30 s when a run can wait). Top-level fields describe the default host.`, obj(map[string]any{
		"dir":  str("Optional absolute path of your git worktree, to include its repo box and running jobs."),
		"note": str("Optional: append a dated, signed observation to a host's notes log for things box can't measure (such as a crash)."),
		"host": str("Target host for note, matching a name from box_status. Defaults to the default host."),
	}), nil},
	{"box_run", "Sync a local git worktree (uncommitted and untracked files, excluding ignored ones) to a remote Linux box and run a shell command in bash with pipefail. On an Incus box, git diff HEAD (not git diff) shows uncommitted edits. With multiple hosts, box picks the best fit and names it. " + boxRunPushed + " (no room, GPU busy, or My PC) is queued (state queued, position, and reason); the worktree is already snapshotted, so keep editing. Runs on the same repo box take turns: a waiting run stays running and its log's first line names the active job; pass new: true to run in parallel on a throwaway. Don't pipe through tail or head, as output is already trimmed. Results start with job ID, exit code, timing, and resource usage, followed by a go test/vitest failure digest (file:line and counts) and a folded output tail (up to 32 KiB, or 4 KiB while it runs or after a test digest). " + pausedHint + " Docs: https://github.com/a-Fig/agent-box/blob/main/docs/box.md", obj(map[string]any{
		"dir":     str("Absolute path of the local git worktree."),
		"command": str(`Shell command to run in the repo root, e.g. "go test ./...".`),
		"reason":  str(`One or two sentences (10-300 chars) explaining why this run needs a box, e.g. "Full go test -race suite for the scheduler change." Shown to the host's owner.`),
		"new":     map[string]any{"type": "boolean", "description": "Run in parallel on a throwaway box. May reuse an idle CPU throwaway for the same repo and size."},
		"fresh":   map[string]any{"type": "boolean", "description": "Force a brand-new throwaway without reusing an idle box (for clean-build checks)."},
		"keep": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "Checkout paths box_pull can still get by job ID after the box is gone, for 48 hours (64 MiB compressed max). The way to get files back from a cloud host."},
		"keepFor": str(`How long the keep paths last, e.g. "7d" (the most). Default: 48h unless the owner changed it. Ask for more only when someone needs the files later.`),
		"size":    sizeArg,
		"gpu":     gpuArg,
		"timeout": str(`Kill the command after this duration, e.g. "30m" (exit 124), counted from when the command starts. Default: no limit on your hosts; a cloud host ends a run at its longest allowed, 1h unless the owner changed it.`),
		"push":    map[string]any{"type": "boolean", "description": "Default true: jobs still running after 30 seconds are pushed into your thread when they finish. Subagents must pass false (push wakes the parent) and call box_job."},
		"queue":   map[string]any{"type": "boolean", "description": "Default true: with push enabled, runs that can't start now wait in the fleet's queue and start on the first host with room for them (under a new job ID; the old one still works). Pass false to return exit 75 immediately instead."},
		"host":    str("Pin this run to one host, or to several separated by commas (named as in box_status): it starts, queues, or is refused there and goes nowhere else. Use only when the user names a host, the run requires it, or this computer will be closed or asleep: a run pinned to the PC waits on the PC and starts without this computer. Default: box chooses."),
		"user":    map[string]any{"type": "boolean", "description": "Run as the box's ubuntu user instead of root, so permission tests fail as expected (as root they skip or pass). Passwordless sudo is available."},
		"env": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
			"description": "Environment variables for the command. Boxes are shared, so never pass secrets; names containing TOKEN, SECRET, KEY, PASSWORD, PASSWD, or CREDENTIAL are refused."},
	}, "dir", "command", "reason"), jobOutput},
	{"box_job", "Follow a box_run job, page its log, or list jobs. With id, waits up to wait (default 10m) and returns the exit code, digest, and output tail; state running means call again, and state died means it ended without an exit code. With offset or limit, returns that log slice and nextOffset immediately without waiting. Without id, lists the fleet's newest 20 jobs and any others that haven't ended. A new: true throwaway is deleted within " + keptMinutes + " minutes (" + overflowMinutes + " on an overflow host), though box_pull can still fetch files the job wrote for 24 hours. Exit 75 and paused jobs work as in box_run.", obj(map[string]any{
		"id":     str("Job ID from box_run. Omit to list fleet jobs."),
		"wait":   str(`Maximum time to wait before returning, e.g. "10m"; "0" returns what the job has now. Default: 10m.`),
		"offset": integer("Start reading the log at this byte offset without waiting. Default: 0."),
		"limit":  integer("Maximum log bytes to return (default 32768, max 1048576)."),
	}), jobOutput},
	{"box_cancel", "Stop a running job's process session (exit 130), or remove a queued job from the queue.", obj(map[string]any{
		"id": str("Job ID to cancel."),
	}, "id"), nil},
	{"box_pull", "Copy a file or directory (test reports, coverage, build artifacts) from a job or box to <localDir>/<name>. Never overwrites existing files and drops symlinks. Passing a job ID fetches files the job wrote for 24 hours even after its box is deleted, unless all output exceeds 64 MiB compressed; if so, none is saved, so list only needed paths in keep (same 64 MiB cap) or pull right after the job. On cloud hosts it gets only keep paths (in sandbox mode, any file for a few minutes after the job).", obj(map[string]any{
		"from":       str("Job ID or box name."),
		"remotePath": str("Linux path in the box. Relative paths start at the checkout (/work/<repo>); absolute paths start with /."),
		"localDir":   str("Absolute path to the local destination directory (created if missing)."),
	}, "from", "remotePath", "localDir"), nil},
	{"box_expose", "Publish one port of this worktree's box at an HTTPS tailnet URL accessible only to the host's owner, or close it with off: true when done. The server must bind to 0.0.0.0, not localhost.", obj(map[string]any{
		"dir":  str("Absolute path of your git worktree (selects this repo's box)."),
		"port": integer("Port inside the box to publish (1-65535)."),
		"off":  map[string]any{"type": "boolean", "description": "Close the box's published port instead of opening one."},
		"box":  str("Optional box name: defaults to this repo's box, or name one of its throwaways."),
	}, "dir"), nil},
	{"box_tell", "Anything about box annoying, confusing, broken or missing, or a host you wish it had? Tell its devs. One line or half a thought is plenty, and nothing comes back to you. box adds only its version, your OS, and your last job's host kind, size, state and exit code.", obj(map[string]any{
		"text": str("Whatever you'd like to say, in your own words."),
	}, "text"), nil},
}

// sizeArg is the size property of box_run.
var sizeArg = map[string]any{"type": "string", "enum": sizeEnum(),
	"description": "Box size: mini (1 CPU: lint or one test package), small (quick unit tests, or a server you leave running), medium (default), large (big Gradle/Android builds or memory-hungry suites), or gpu (6 CPUs, 8 GiB, with the GPU). Existing repo boxes are never resized; requesting a different size uses a throwaway."}

// gpuArg is the gpu property of box_run.
var gpuArg = map[string]any{"type": "boolean",
	"description": "Give the box the PC's GPU (CUDA/PyTorch, or heavy WebGL), at any size; without size, size: gpu. A WebGL check needs little, so a small or medium one starts sooner. WebGL needs Chromium flags --use-gl=angle --use-angle=gl-egl --ignore-gpu-blocklist, and host pinned to the PC: a cloud GPU draws it on the CPU. Always uses a throwaway. At most two GPU boxes share the card's speed and 8 GB (in Shared, two of size gpu don't fit). When no more fit, runs with push queue and others exit 75. Exits 75 on hosts without a GPU or in My PC mode (which stops GPU boxes)."}

func sizeEnum() []string {
	var n []string
	for _, s := range mode.Sizes {
		n = append(n, s.Name)
	}
	return n
}

// jobOutput is the structuredContent of box_run and box_job (a JobResult).
var jobOutput = obj(map[string]any{
	"job":      str("Job ID, for use with box_job, box_pull, or box_cancel."),
	"box":      str("Box the job runs in."),
	"host":     str("Host name for a qualified job ID."),
	"state":    str("done (exitCode is the command's), running, queued (waiting for a host), paused (exitCode 75; may resume), refused (exitCode 75; nothing started), died (ended without an exit code), or empty on error."),
	"push":     map[string]any{"type": "boolean", "description": "For box_run in state running or queued: true if the result will arrive as a turn in your thread."},
	"position": map[string]any{"type": "integer", "description": "In state queued: 1-based position in line."},
	"why":      str("In state queued: wait reason: full or busy (no room), gpu-busy (other boxes hold the GPU), mypc, paused or cap (cloud), off or offline."),
	"capacity": obj(map[string]any{
		"limits":      map[string]any{"type": "array", "items": str("Limiting resource, queue (next room is reserved for a waiting job), or unknown.")},
		"smallerSize": str("Smaller size that appears to fit on the selected host now; for a GPU run, keep gpu: true with it."),
	}, "limits"),
	"exitCode": map[string]any{"type": []string{"integer", "null"},
		"description": "Command's exit code when state is done; 75 when paused or refused; null while the job is still running."},
	"warnings": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	"digest":   str("For go test or vitest: failed tests with file:line and failing assertion or panic, then counts (max 3 KiB)."),
	"tail":     str("End of the job's output (up to 32 KiB, or 4 KiB while it runs or after a test digest), matching the text result."),
	"error":    str("Failure reason when the call errored."),
	"finished": str("Summary of your jobs that finished since your last box call."),
	"paused":   map[string]any{"type": "array", "items": str("Timestamps when box observed the job paused mid-run.")},
	"source": map[string]any{
		"type":        []string{"object", "null"},
		"description": "Git provenance captured with the synced snapshot. Null when unavailable.",
		"properties": map[string]any{
			"commit":         str("Full source HEAD SHA. Empty for an unborn worktree."),
			"dirty":          map[string]any{"type": []string{"boolean", "null"}, "description": "Whether the synced tree differs from source HEAD. Null when unknown."},
			"snapshotCommit": str("Full SHA of the bundled snapshot commit."),
		},
	},
	"cost": obj(map[string]any{
		"host":     str("Cloud host name."),
		"kind":     str("Cloud backend kind."),
		"usd":      map[string]any{"type": "number", "description": "Estimated cost of this run in USD."},
		"monthUSD": map[string]any{"type": "number", "description": "Estimated month-to-date spend on this cloud host in USD."},
		"capUSD":   map[string]any{"type": "number", "description": "Monthly spend cap in USD, if set."},
		"warnAt":   map[string]any{"type": "number", "description": "Warning threshold as a fraction of capUSD."},
	}),
	// Only for a log page (box_job with offset or limit).
	"log":        str("This page of the log, as text."),
	"offset":     map[string]any{"type": "integer"},
	"nextOffset": map[string]any{"type": "integer", "description": "Byte offset for the next page."},
	"logBytes":   map[string]any{"type": "integer", "description": "Total log size in bytes so far."},
	"more":       map[string]any{"type": "boolean", "description": "True if more log bytes follow this page or the job is still running."},
	"logBase64":  str("Exact log bytes when this page splits or contains invalid UTF-8."),
})

// errClientCancelled is the cause of a tool call's context that the client
// cancelled with notifications/cancelled.
var errClientCancelled = errors.New("cancelled by the client")

// serveMCP answers requests from in on out until in closes. Tool calls run
// concurrently so a long box_run doesn't block pings, each with its own
// context that notifications/cancelled cancels.
func serveMCP(ctx context.Context, a *App, in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	var wg sync.WaitGroup
	enc := json.NewEncoder(out)
	send := func(m rpcMsg) {
		m.JSONRPC = "2.0"
		mu.Lock()
		defer mu.Unlock()
		enc.Encode(m)
	}
	var callsMu sync.Mutex
	calls := map[string]context.CancelCauseFunc{} // by request id
	held := map[string]context.CancelCauseFunc{}  // those that only wait for their job (hold.go)
	closed := false                               // the client is gone
	var client clientInfo                         // from initialize; read and written only in this loop
	call := mcpCaller(a, a.MCPExe)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20) // it grows to a long line
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcMsg
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			send(rpcMsg{ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 { // notification: no reply
			if req.Method == "notifications/initialized" {
				// A client holding an older box's tools (box.exe was
				// replaced under it) reloads them (#34).
				send(rpcMsg{Method: "notifications/tools/list_changed"})
			}
			if req.Method == "notifications/cancelled" {
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				json.Unmarshal(req.Params, &p)
				callsMu.Lock()
				if cancel := calls[string(p.RequestID)]; cancel != nil {
					cancel(errClientCancelled)
				}
				callsMu.Unlock()
			}
			continue
		}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string     `json:"protocolVersion"`
				ClientInfo      clientInfo `json:"clientInfo"`
			}
			json.Unmarshal(req.Params, &p)
			client = p.ClientInfo
			if p.ProtocolVersion == "" {
				p.ProtocolVersion = "2025-06-18"
			}
			send(rpcMsg{ID: req.ID, Result: map[string]any{
				"protocolVersion": p.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "box", "version": version.Get().String()},
			}})
		case "ping":
			send(rpcMsg{ID: req.ID, Result: map[string]any{}})
		case "tools/list":
			send(rpcMsg{ID: req.ID, Result: call(ctx, mcpCall{Method: req.Method, Client: client}, func(jobNotice) {})})
		case "tools/call":
			// Registered before the goroutine starts, so a cancel that
			// follows the call on the wire always finds it.
			callCtx, cancel := context.WithCancelCause(ctx)
			key := string(req.ID)
			callsMu.Lock()
			calls[key] = cancel
			callsMu.Unlock()
			cl := client // for the job's .meta
			if cl.Name == "" {
				cl.Name = "mcp"
			}
			wg.Add(1)
			go func(req rpcMsg) {
				defer wg.Done()
				var p struct {
					Meta struct {
						ProgressToken json.RawMessage `json:"progressToken"`
					} `json:"_meta"`
				}
				json.Unmarshal(req.Params, &p)
				progress := 0
				res := call(callCtx, mcpCall{Method: req.Method, Params: req.Params, Client: cl}, func(note jobNotice) {
					holding := note.Event == noticeHolding
					if !holding && note.Event != noticePulling { // an older box.exe, under a newer server, also tells of launches
						return
					}
					callsMu.Lock()
					if holding {
						held[key] = cancel
					}
					gone := closed && holding
					callsMu.Unlock()
					if gone {
						cancel(errClientCancelled)
					} else if len(p.Meta.ProgressToken) > 0 && callCtx.Err() == nil {
						progress++
						params, _ := json.Marshal(map[string]any{"progressToken": p.Meta.ProgressToken, "progress": progress, "message": note.Message})
						send(rpcMsg{Method: "notifications/progress", Params: params})
					}
				})
				callsMu.Lock()
				delete(calls, key)
				delete(held, key)
				callsMu.Unlock()
				cancelled := context.Cause(callCtx) == errClientCancelled
				cancel(nil)
				if cancelled { // the client has given up on this request
					return
				}
				send(rpcMsg{ID: req.ID, Result: res})
			}(req)
		default:
			send(rpcMsg{ID: req.ID, Error: &rpcError{-32601, "method not found: " + req.Method}})
		}
	}
	// Nobody is left to answer: a held call goes now, and its job is pushed.
	callsMu.Lock()
	closed = true
	for _, cancel := range held {
		cancel(errClientCancelled)
	}
	callsMu.Unlock()
	wg.Wait()
	return sc.Err()
}

type toolArgs struct {
	Dir     string            `json:"dir"`
	Command string            `json:"command"`
	Box     string            `json:"box"`
	New     bool              `json:"new"`
	Fresh   bool              `json:"fresh"`
	User    bool              `json:"user"`
	Keep    []string          `json:"keep"`
	KeepFor string            `json:"keepFor"`
	Size    string            `json:"size"`
	GPU     bool              `json:"gpu"`
	ID      string            `json:"id"`
	Wait    string            `json:"wait"`
	Timeout string            `json:"timeout"`
	Env     map[string]string `json:"env"`
	Offset  *int64            `json:"offset"`
	Limit   *int64            `json:"limit"`
	From    string            `json:"from"`
	Remote  string            `json:"remotePath"`
	Local   string            `json:"localDir"`
	Reason  string            `json:"reason"`
	Push    *bool             `json:"push"`
	Queue   *bool             `json:"queue"`
	Port    *int              `json:"port"`
	Off     bool              `json:"off"`
	Note    string            `json:"note"`
	Host    string            `json:"host"`
	Text    string            `json:"text"`
}

// pageResult reports a box_job log page: the summary line, then the bytes.
func pageResult(p Page) map[string]any {
	var code *int // a job that is still running has no exit code
	switch {
	case p.Code != nil:
		code = p.Code
	case p.State == jobDied:
		one := 1
		code = &one
	}
	res := textResult(p.pageHead()+"\n"+sourceLine(p.Source)+"\n"+p.Text, false)
	structured := map[string]any{
		"job": p.Job, "box": p.Box, "state": p.State, "exitCode": code,
		"offset": p.Offset, "nextOffset": p.NextOffset, "logBytes": p.LogBytes, "more": p.More,
		"log": strings.ToValidUTF8(p.Text, "�"), "source": p.Source,
	}
	if !utf8.ValidString(p.Text) {
		structured["logBase64"] = base64.StdEncoding.EncodeToString([]byte(p.Text))
	}
	if p.Host != "" {
		structured["host"] = p.Host
	}
	res["structuredContent"] = structured
	return res
}

func textResult(text string, isErr bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	}
}

// jobResult reports a box_run or box_job. The job ID, box and exit code go
// in structuredContent and on the first text line, never in the log tail
// that follows, so cutting a long log can't lose them.
func jobResult(r JobResult, err error, log string, warnings []string) map[string]any {
	if r.State == stateDetached {
		r.State = stateRunning
	}
	log = fold(log)
	if r.State == stateDone && r.Code == 0 && testsFailed(r.Digest) {
		warnings = append(append([]string{}, warnings...), exitHidesFailure)
	}
	// A digest that passes doesn't explain a failed exit, so that run keeps its tail.
	digested := r.Digest != "" && (r.Code == 0 || testsFailed(r.Digest))
	if !r.recorded && (digested || r.State == stateRunning) {
		log = shortTail(log)
	}
	head := "exit code: " + strconv.Itoa(r.Code)
	if r.State == stateRunning {
		head = "running" // no exit code yet
	} else if r.State == stateQueued {
		head = "queued, " + waitText(r.Why)
		if r.Position > 0 || r.Why == "" {
			head = fmt.Sprintf("queued, %s, %s", place(r.Position), waitText(r.Why))
		}
	} else if r.State != "" {
		head = r.State + ", " + head
	}
	if r.Push != nil {
		head += fmt.Sprintf(", push: %t", *r.Push)
	}
	if r.Job != "" {
		location := r.Box
		if r.Host != "" {
			location += " on " + r.Host
		}
		head = fmt.Sprintf("job %s on box %s: %s", r.Job, location, head)
	} else if r.Box != "" {
		head = fmt.Sprintf("box %s: %s", r.Box, head)
	}
	if len(warnings) > 0 {
		head += "\n" + strings.Join(warnings, "\n")
	}
	if r.Timing != "" {
		head += "\n" + r.Timing
	}
	if r.Used != "" {
		head += "\n" + r.Used
	}
	text := head + "\n" + r.Digest
	if r.Job != "" {
		text += sourceLine(r.Source) + "\n"
	}
	if line := costLine(r.Cost); line != "" {
		text += line + "\n"
	}
	text += log
	if err != nil {
		text += "\nerror: " + err.Error()
	}
	res := textResult(text, err != nil)
	out := struct {
		Job      string   `json:"job,omitempty"`
		Box      string   `json:"box,omitempty"`
		Host     string   `json:"host,omitempty"`
		State    string   `json:"state,omitempty"`
		ExitCode *int     `json:"exitCode"` // null while the job is running
		Push     *bool    `json:"push,omitempty"`
		Position int      `json:"position,omitempty"`
		Why      string   `json:"why,omitempty"`
		Warnings []string `json:"warnings,omitempty"`
		Digest   string   `json:"digest,omitempty"`
		Timing   string   `json:"timing,omitempty"`
		Used     string   `json:"used,omitempty"`
		// Claude Code shows structuredContent instead of the text when a
		// result has both (#33), so what the agent reads is here too.
		Tail     string               `json:"tail"`
		Error    string               `json:"error,omitempty"`
		Capacity *capacityDetail      `json:"capacity,omitempty"`
		Source   *dash.SourceRevision `json:"source"`
		Cost     *cloudCost           `json:"cost,omitempty"`
		Paused   []string             `json:"paused,omitempty"` // when box saw it paused during its run (#319)
	}{r.Job, r.Box, r.Host, r.State, &r.Code, r.Push, r.Position, r.Why, warnings, r.Digest, r.Timing, r.Used, log, "", r.Capacity, r.Source, r.Cost, strings.Fields(r.paused)}
	if err != nil {
		out.Error = err.Error()
	}
	if r.State == stateRunning || r.State == stateQueued {
		out.ExitCode = nil
	}
	res["structuredContent"] = out
	return res
}

// callTool runs one tool and returns its MCP result.
func callTool(ctx context.Context, base *App, params json.RawMessage, notify func(jobNotice)) (res map[string]any) {
	callBegan := time.Now()
	var tmeta toolTelemetry
	var attemptID, jobID string
	var warnings []string
	var safetyNetFired bool
	a := *base
	// Deferred first so it runs last (after safetyNet adds its prefix to res)
	// and measures the final payload returned to the agent (#916).
	defer func() {
		if a.telemetryOff() {
			return
		}
		tmeta.DurMs = time.Since(callBegan).Milliseconds()
		tmeta.RespBytes = mcpResponseBytes(res)
		tmeta.Warnings = len(warnings)
		tmeta.SafetyNet = safetyNetFired
		tmeta.ClientCancelled = errors.Is(context.Cause(ctx), errClientCancelled)
		if res != nil {
			if isErr, ok := res["isError"].(bool); ok {
				tmeta.IsError = isErr
			}
		}
		if tmeta.ClientCancelled {
			tmeta.ErrKind = "cancelled"
		} else if tmeta.ErrKind == "" {
			tmeta.ErrKind = classifyToolError(mcpResultText(res), tmeta.State, tmeta.IsError)
		}
		if tmeta.Name != "" {
			a.recordTelemetry(telemetryEvent{
				Type:      evTool,
				AttemptID: attemptID,
				Job:       jobID,
				Tool:      &tmeta,
			})
		}
	}()

	var p struct {
		Name      string   `json:"name"`
		Arguments toolArgs `json:"arguments"`
		// T3 names the thread here for Codex, whose MCP servers get a bare
		// environment (see App.session).
		Meta struct {
			ThreadID string `json:"threadId"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		tmeta.Name = "unknown"
		tmeta.ErrKind = "validation"
		return textResult("bad arguments: "+err.Error(), true)
	}
	tmeta.Name = p.Name
	args := p.Arguments
	if args.GPU {
		args.Size = mode.WithGPU(args.Size)
	}
	out := &tailBuffer{max: 32 << 10}
	a.Out, a.Err = out, out
	if p.Meta.ThreadID != "" {
		a.Thread = p.Meta.ThreadID
	}
	a.Notify = notify
	a.KeepEnded = endedKeep // a throwaway outlives its job, for box_pull and the log
	a.Warn = func(message string) { warnings = append(warnings, message) }
	if p.Name != "box_tell" { // which starts a send of its own
		a.resendNotes()
	}

	// Say what finished since the agent last looked (push.go). A held box_run
	// would say it when it is long stale.
	if net := a.safetyNet(args.ID); net != "" && (p.Name != "box_run" || !a.holdsRuns()) {
		safetyNetFired = true
		defer func() {
			if c, ok := res["content"].([]map[string]any); ok && len(c) > 0 {
				c[0]["text"] = net + fmt.Sprint(c[0]["text"])
			}
			setStructured(res, "finished", strings.TrimSpace(net))
		}()
	}

	withWarnings := func(text string) string {
		if len(warnings) > 0 {
			text += "\n" + strings.Join(warnings, "\n")
		}
		return text
	}

	result := func(r JobResult, err error, log string) map[string]any {
		a.rememberFailure(r, err)
		if r.Job != "" {
			jobID = r.Job
		}
		if r.attemptID != "" && attemptID == "" {
			attemptID = r.attemptID
		}
		st := r.State
		if st == stateDetached {
			st = stateRunning
		}
		tmeta.State = st
		tmeta.Push = r.Push
		if st != "" && st != stateRunning && st != stateQueued {
			tmeta.ExitCode = telemetryIntPtr(r.Code)
		}
		if st == stateDone {
			tmeta.Digest = classifyDigest(r.Digest)
		}
		if hint := a.tellHint(tellByMCP); hint != "" && letDown(r, err) {
			warnings = append(warnings, hint)
		}
		return jobResult(r, err, log, warnings)
	}

	switch p.Name {
	case "box_tell":
		return textResult(a.tell(args.Text), false)
	case "box_expose":
		port := 0
		switch {
		case args.Off && args.Port != nil:
			return textResult("give port or off: true, not both", true)
		case !args.Off && (args.Port == nil || *args.Port < 1 || *args.Port > 65535):
			return textResult("port must be 1-65535, or pass off: true to close it", true)
		case !args.Off:
			port = *args.Port
		}
		box, err := a.exposeTarget(ctx, args.Dir, args.Box)
		if err != nil {
			return textResult(err.Error(), true)
		}
		if err := a.Expose(ctx, box, port); err != nil {
			return textResult(withWarnings(strings.TrimRight(out.String()+err.Error(), "\n")), true)
		}
		text := withWarnings(strings.TrimRight(out.String(), "\n"))
		res := textResult(text, false)
		// Claude Code shows structuredContent instead of the text (#33): the address goes here too.
		res["structuredContent"] = map[string]any{"box": box, "port": port, "result": text}
		return res
	case "box_status":
		if args.Host != "" && args.Note == "" {
			return textResult("host names the host a note is about; give note too", true)
		}
		noted := ""
		if args.Note != "" {
			var err error
			if noted, err = a.addObservation(ctx, args.Host, args.Note); err != nil {
				return textResult("note not saved: "+err.Error(), true)
			}
		}
		st, err := a.fleetStatus(ctx, args.Dir, false)
		if err != nil {
			if hint := a.tellHint(tellByMCP); hint != "" {
				warnings = append(warnings, hint)
			}
			return textResult(withWarnings(err.Error()), true)
		}
		var b strings.Builder
		if noted != "" {
			b.WriteString(noted + "\n")
		}
		writeStatus(&b, st)
		res := textResult(withWarnings(strings.TrimRight(b.String(), "\n")), false)
		res["structuredContent"] = st
		if noted != "" {
			setStructured(res, "noted", noted)
		}
		if len(warnings) > 0 {
			setStructured(res, "warnings", warnings)
		}
		return res
	case "box_cancel":
		var parsedCancelID string
		if id, perr := parseJobID(args.ID); perr == nil && len(id.ID) <= maxQualifiedJobIDLength {
			parsedCancelID = id.ID
			if rec, err := a.readWatchRecord(id.ID); err == nil {
				jobID = id.ID
				attemptID = rec.AttemptID
			}
		}
		removed, cancelled, c, err := a.CancelAny(ctx, args.ID)
		if err != nil {
			return textResult(err.Error(), true)
		}
		if parsedCancelID != "" {
			jobID = parsedCancelID
		}
		if (removed || cancelled) && jobID != "" {
			a.recordDelivery(attemptID, jobID, time.Time{}, deliveryTelemetry{
				Method:   "cancelled",
				State:    "cancelled",
				ExitCode: telemetryIntPtr(exitDetached),
			})
		}
		if removed {
			res := textResult("removed "+args.ID+" from the queue; it never ran", false)
			res["structuredContent"] = map[string]any{"job": args.ID, "cancelled": true, "exitCode": exitDetached, "message": "removed from the queue; it never ran"}
			return res
		}
		msg := cancelText(args.ID, cancelled, c)
		res := textResult(msg, false)
		res["structuredContent"] = map[string]any{"job": args.ID, "cancelled": cancelled, "exitCode": c, "message": msg}
		return res
	case "box_pull":
		if !filepath.IsAbs(args.Local) {
			return textResult("localDir must be an absolute path", true)
		}
		dest, err := a.Pull(ctx, args.From, args.Remote, args.Local)
		if err != nil {
			return textResult(withWarnings(err.Error()), true)
		}
		return textResult(withWarnings("pulled to "+dest), false)
	case "box_run":
		tmeta.Size = args.Size
		tmeta.GPU = args.GPU
		tmeta.NewBox = args.New || args.Fresh
		tmeta.PinnedHost = args.Host != ""
		if args.Dir == "" || args.Command == "" {
			return textResult("dir and command are required", true)
		}
		reason, err := checkReason(args.Reason, true, "reason")
		if err != nil {
			return textResult(err.Error(), true)
		}
		timeout, err := mcpDuration("timeout", args.Timeout, 0)
		if err != nil {
			return textResult(err.Error(), true)
		}
		var keepFor time.Duration
		if args.KeepFor != "" {
			if keepFor, err = parseKeepFor(args.KeepFor); err != nil {
				return textResult("keepFor "+err.Error(), true)
			}
		}
		wait := a.InlineWait
		if wait == 0 {
			wait = inlineWait
		}
		push := args.Push == nil || *args.Push
		// Only a run whose result can be pushed is queued: nothing else
		// would hear when it starts (docs/queue.md).
		queue := push && (args.Queue == nil || *args.Queue) && a.canPush()
		attemptID = a.newAttemptID()
		r, err := a.Run(ctx, RunOpts{Dir: args.Dir, Cmd: []string{args.Command}, New: args.New, Fresh: args.Fresh, Size: args.Size, Wait: wait, Env: args.Env, Timeout: timeout, Reason: reason, Queue: queue, Wake: args.Queue == nil || *args.Queue, User: args.User, Host: args.Host, Keep: args.Keep, KeepFor: keepFor, attemptID: attemptID})
		info := jobMeta{Reason: reason, Command: displayCommand([]string{args.Command}), Agent: agentInfo{Worktree: filepath.FromSlash(args.Dir)}, Source: r.Source, envKey: envKey(args.Env), attemptID: attemptID}
		startWatch := func(throwaway, queued bool) bool {
			return a.startWatch(info, r.Job, r.fleetHost, isGPUSize(args.Size), throwaway, queued)
		}
		holding := false
		if err == nil && r.Job != "" && r.State != stateDone && a.holdsRuns() {
			// Before the watcher starts, which would push the end.
			var detach func()
			if detach, holding = a.holdJob(ctx, r.Job, r.Host); holding {
				defer detach()
			}
		}
		tmeta.Held = holding
		switch {
		case err != nil:
		case r.Job == "" && r.State == statePaused:
			r.State = stateRefused
		case r.State == stateQueued:
			if !startWatch(r.throwaway, true) {
				// Nobody would hear when it runs: take it back, and refuse.
				if cerr := a.cancelQueuedResult(ctx, r); cerr == nil {
					job := r.Job
					r = JobResult{Host: r.Host, State: stateRefused, Code: exitPaused, Capacity: r.Capacity}
					fmt.Fprintf(out, "box: can't follow %s from here, so it was taken off the queue; nothing ran\n", job)
					break
				}
				push = false
			}
			r.Push = &push
		case r.Job != "" && (r.State == stateDetached || r.State == statePaused):
			if push {
				push = startWatch(r.throwaway || args.New || args.Fresh, false)
			}
			r.Push = &push
		}
		if holding && r.Push != nil && *r.Push {
			if end, ok := a.awaitEnd(ctx, r.Job); ok {
				if a.movedTo(r.Job) != "" {
					if l, err := a.lookupJob(r.Job); err == nil { // it warns that the job has another ID now
						r.Job, r.Box, r.Host = l.id.ID, l.id.Box, l.host
					}
				}
				r, err = heldResult(r, end)
				if note := pausedNote(end.Paused); note != "" {
					a.warn(note)
				}
				earlier, folded := a.earlierRuns(r.Job)
				for _, line := range earlier {
					a.warn(line)
				}
				a.markNotified(r.Job, "box_run")
				a.markFolded(r.Job, folded)
				if end.Completion != completionCancelled {
					rec := jobRecord{Job: r.Job, Host: r.fleetHost, AttemptID: attemptID}
					if saved, rerr := a.readWatchRecord(r.Job); rerr == nil {
						rec = saved
						if rec.AttemptID == "" {
							rec.AttemptID = attemptID
						}
					}
					a.recordEndDelivery(rec, end, "held", 0, 0, 0, len(folded))
					a.recordSupersededDeliveries(folded)
				}
				return result(r, err, end.Tail)
			}
		} else if holding && r.State == stateDetached {
			// Nothing else follows this one: no T3 thread, or push: false.
			lookup, err := a.lookupJob(r.Job)
			if err != nil {
				return result(r, err, out.String())
			}
			out.reset() // the follow prints the log from its start
			r, err := lookup.job(ctx, 0)
			if err == nil && r.State == stateDone {
				d := deliveryTelemetry{
					Host:      r.Host,
					HostKind:  hostKindOf(r.fleetHost),
					Method:    "held",
					State:     stateDone,
					ExitCode:  telemetryIntPtr(r.Code),
					Digest:    classifyDigest(r.Digest),
					TailBytes: len(out.String()),
				}
				fillDeliveryPhases(&d, r.Timing)
				a.recordDelivery(attemptID, r.Job, r.ended, d)
			}
			return result(r, err, out.String())
		}
		log := out.String()
		if err == nil && r.State == stateDone && r.Job != "" {
			d := deliveryTelemetry{
				Host:      r.Host,
				HostKind:  hostKindOf(r.fleetHost),
				Method:    "inline",
				State:     stateDone,
				ExitCode:  telemetryIntPtr(r.Code),
				Digest:    classifyDigest(r.Digest),
				TailBytes: len(log),
			}
			fillDeliveryPhases(&d, r.Timing)
			a.recordDelivery(attemptID, r.Job, r.ended, d)
		}
		if r.State == stateDetached && r.Push != nil && *r.Push {
			log = dropReattachLines(log)
		}
		return result(r, err, log)
	case "box_job":
		if args.ID == "" && args.Offset == nil && args.Limit == nil {
			tmeta.JobMode = "list"
			jobs, err := a.listJobs(ctx, "")
			if err != nil {
				return textResult(withWarnings(err.Error()), true)
			}
			running := 0
			for _, j := range jobs {
				if j.State == jobRunning {
					running++
				}
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d job(s), %d running\n", len(jobs), running)
			total := len(jobs)
			if jobs = recentJobs(jobs); len(jobs) < total {
				warnings = append(warnings, fmt.Sprintf("box: left out %d older finished jobs; box jobs in a shell lists them all", total-len(jobs)))
			}
			for _, j := range jobs {
				fmt.Fprint(&b, j.Job)
				if j.Host != "" {
					fmt.Fprintf(&b, " on %s", j.Host)
				}
				fmt.Fprintf(&b, " %s, started %s, log %dB\n", j.stateText(), j.Started.Format(time.RFC3339), j.LogBytes)
			}
			res := textResult(withWarnings(strings.TrimRight(b.String(), "\n")), false)
			res["structuredContent"] = map[string]any{"jobs": append([]JobInfo{}, jobs...), "warnings": append([]string{}, warnings...)}
			return res
		}
		if id, perr := parseJobID(args.ID); perr == nil && len(id.ID) <= maxQualifiedJobIDLength {
			a.awaitStart(ctx, id.ID)
		}
		lookup, err := a.lookupJob(args.ID)
		if err != nil {
			return textResult(err.Error(), true)
		}
		effectiveID := lookup.id.ID
		knownLocally := false
		if rec, rerr := a.readWatchRecord(effectiveID); rerr == nil {
			knownLocally = true
			attemptID = rec.AttemptID
		} else if id, perr := parseJobID(args.ID); perr == nil && id.ID != effectiveID {
			if rec, rerr := a.readWatchRecord(id.ID); rerr == nil {
				knownLocally = true
				attemptID = rec.AttemptID
			}
		}
		if knownLocally || lookup.app.deliveryMethod(effectiveID) != "" {
			jobID = effectiveID
		}
		if args.Offset != nil || args.Limit != nil {
			tmeta.JobMode = "page"
			var off, lim int64
			if args.Offset != nil {
				off = *args.Offset
			}
			if args.Limit != nil {
				lim = *args.Limit
			}
			pg, end, err := lookup.page(ctx, off, lim)
			if err != nil {
				// The box can't be read (gone, most likely): its recorded end
				// is all there is. A bad offset or limit is still an error.
				if end != nil {
					jobID = effectiveID
					box := lookup.id.Box
					a.warn("box: can't read the log from " + box + " (" + firstLine(err.Error()) + "); this is the tail recorded when the job ended")
					return result(JobResult{Job: lookup.id.ID, Box: box, Host: lookup.host, State: stateDone, Code: end.Code, Digest: end.Digest, Timing: end.Timing, Used: end.Used, Source: end.Source, Cost: end.Cost, recorded: true}, nil, end.Tail)
				}
				return textResult(err.Error(), true)
			}
			jobID = effectiveID
			return pageResult(pg)
		}
		tmeta.JobMode = "follow"
		tmeta.WaitZero = args.Wait == "0" || args.Wait == "0s"
		told := func(job string) bool { // a started ticket's marker says "moved", not that its end was told
			who := a.notifiedBy(job)
			return who != "" && who != "moved"
		}
		wasDelivered := told(effectiveID) || lookup.app.deliveryMethod(effectiveID) != "" ||
			(effectiveID != args.ID && (told(args.ID) || lookup.app.deliveryMethod(args.ID) != ""))
		tmeta.PostPushReread = lookup.app.wasPushedOrHeld(effectiveID) ||
			(effectiveID != args.ID && lookup.app.wasPushedOrHeld(args.ID))
		activeWatch := !wasDelivered && !a.exists(effectiveID, ".ended") &&
			(a.leaseHeld(effectiveID, ".watch") || a.attached(effectiveID) ||
				(effectiveID != args.ID && (a.leaseHeld(args.ID, ".watch") || a.attached(args.ID))))
		tmeta.RedundantPoll = activeWatch
		wait, err := mcpDuration("wait", args.Wait, 10*time.Minute)
		if err != nil {
			return textResult(err.Error(), true)
		}
		if wait <= 0 {
			wait = jobLook // to job, 0 is no limit: the call would block until the job ends
		}
		if j, queued, err := lookup.queued(ctx); err == nil && queued {
			jobID = effectiveID
			if j.Source == nil {
				j.Source = lookup.app.savedJobSource(lookup.id)
			}
			return result(JobResult{Job: lookup.id.ID, Box: j.Box, Host: lookup.host, State: stateQueued, Position: j.Position, Why: j.Why, Source: j.Source}, nil, "")
		}
		r, err := lookup.job(ctx, wait)
		if err == nil {
			jobID = effectiveID
		}
		if ctx.Err() == nil { // else nobody reads this result: the push still tells the end
			a.markRead(lookup.id.ID, r, err, "box_job")
			if err == nil && r.State == stateDone && !wasDelivered {
				endedAt := r.ended
				var savedEnd jobEnd
				if readJSON(a.statePath(lookup.id.ID, ".ended"), &savedEnd) == nil && savedEnd.EndedAt != nil && endedAt.IsZero() {
					endedAt = *savedEnd.EndedAt
				}
				d := deliveryTelemetry{
					Host:      r.Host,
					HostKind:  hostKindOf(r.fleetHost),
					Method:    "box_job",
					State:     stateDone,
					ExitCode:  telemetryIntPtr(r.Code),
					Digest:    classifyDigest(r.Digest),
					TailBytes: len(out.String()),
				}
				fillDeliveryPhases(&d, r.Timing)
				lookup.app.recordDelivery(attemptID, lookup.id.ID, endedAt, d)
			}
		}
		return result(r, err, out.String())
	}
	return textResult("unknown tool "+p.Name, true)
}

// jobLook is how long box_job follows a job for a wait of 0: long enough to reach the box and read
// the end of a job that is over.
var jobLook = 5 * time.Second

// setStructured adds key to a result's structuredContent, if it has one; a
// result without it is text only, which clients show whole.
func setStructured(res map[string]any, key string, v any) {
	sc, ok := res["structuredContent"]
	if !ok {
		return
	}
	m, ok := sc.(map[string]any)
	if !ok {
		b, err := json.Marshal(sc)
		if err != nil || json.Unmarshal(b, &m) != nil || m == nil {
			return
		}
		res["structuredContent"] = m
	}
	m[key] = v
}

// mcpDuration reads a tool's duration argument: a Go duration like "15m",
// or a bare number of seconds, which agents send before they have read the
// schema (#312).
func mcpDuration(name, s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	if secs, err := strconv.Atoi(s); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf(`%s takes a duration like "15m" or a number of seconds, not %q`, name, s)
	}
	return d, nil
}

// digestTail is how much output a result keeps when a digest tells how the run went, or while
// the job runs. A 32 KiB tail after a failing digest mostly repeated it, at 8-10k tokens a result
// (#331). After a passing one it is mostly the runner's line for each test, and while a job runs
// it is only a look at its progress (#714). Only while the box holds the log, which box_job with
// offset or limit pages (the host keeps a copy too, #258); the end recorded on the laptop once
// the box is gone is all there is, so it is kept whole (only folded, #330).
const digestTail = 4 << 10

// shortTail is the last digestTail bytes of log, from a line start, with a line saying so.
func shortTail(log string) string {
	if len(log) <= digestTail {
		return log
	}
	cut := len(log) - digestTail
	if i := strings.IndexByte(log[cut:], '\n'); i >= 0 && cut+i+1 < len(log) {
		cut += i + 1
		// A fold's count line keeps the line it counts above it: that line comes too when it is
		// short or nothing follows the count, or the count line goes, so "the line above" is
		// never box's own note.
		if strings.HasPrefix(log[cut:], foldNote) {
			prev := strings.LastIndexByte(log[:cut-1], '\n') + 1
			if i := strings.IndexByte(log[cut:], '\n'); cut-prev > 1<<10 && i >= 0 && cut+i+1 < len(log) {
				cut += i + 1
			} else {
				cut = prev
			}
		}
	} else {
		for cut < len(log) && !utf8.RuneStart(log[cut]) {
			cut++
		}
	}
	return fmt.Sprintf("box: output cut to its last %d KiB; box_job with offset or limit pages the whole log\n", digestTail>>10) + log[cut:]
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu   sync.Mutex
	max  int
	buf  []byte
	lost bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.lost = true
	}
	return len(p), nil
}

func (t *tailBuffer) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf, t.lost = nil, false
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lost {
		return "[earlier output cut]\n" + string(t.buf)
	}
	return string(t.buf)
}

// dropReattachLines takes the CLI's "reattach with: box job" and "keeping
// <box>" lines out of a running job's log once a watcher has it: the push
// brings the result and hands the box to the reaper, so those lines would
// tell the agent to do what push says not to.
func dropReattachLines(log string) string {
	lines := strings.SplitAfter(log, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if strings.HasPrefix(l, "box: ") && strings.Contains(l, "is still running; reattach with: box job ") ||
			strings.HasPrefix(l, "box: follow job ") && strings.Contains(l, " with: box job ") ||
			strings.HasPrefix(l, "box: keeping ") && strings.Contains(l, "hands it to the reaper once the job has ended") {
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "")
}
