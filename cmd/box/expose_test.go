package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

func TestExposeSetsThePortAndPrintsTheAddressBoxdGives(t *testing.T) {
	cfg := map[string]string{}
	f := &fakePC{t: t, insts: []instance{{Name: "web", Status: "Running", Config: cfg}}}
	a, out := testApp(f)
	a.dashboardURL = "https://pc.example.ts.net"
	asked := 0
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://pc.example.ts.net/api/state" {
			t.Fatalf("asked %s", r.URL)
		}
		asked++
		body := `{"boxes":[{"name":"web","port":5173}]}` // boxd has seen the key, not opened the port yet
		if asked > 1 {
			body = `{"boxes":[{"name":"other","port":5173,"publicPort":7800},{"name":"web","port":5173,"publicPort":7801}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if err := a.Expose(context.Background(), "web", 5173); err != nil {
		t.Fatal(err)
	}
	if cfg[jobrun.PortKey] != "5173" || !strings.HasPrefix(out.String(), "https://pc.example.ts.net:7801/ -> port 5173 of web") {
		t.Fatalf("key %q, said %q", cfg[jobrun.PortKey], out)
	}

	out.Reset()
	asked = 0
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		asked++
		body := `{"boxes":[{"name":"web","publicPort":7801}]}` // the key is gone, the port still open
		if asked > 1 {
			body = `{"boxes":[{"name":"web"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if err := a.Expose(context.Background(), "web", 0); err != nil || cfg[jobrun.PortKey] != "" || asked != 2 {
		t.Fatalf("off: %v, key %q", err, cfg[jobrun.PortKey])
	}
	if out.String() != "web publishes no port now\n" {
		t.Fatalf("off said %q", out)
	}
}

func TestExposeSaysWhenTheHostNeverOpensThePort(t *testing.T) {
	cfg := map[string]string{}
	f := &fakePC{t: t, insts: []instance{{Name: "web", Status: "Running", Config: cfg}}}
	a, _ := testApp(f)
	a.dashboardURL = "https://pc.example.ts.net"
	a.HTTP = func(r *http.Request) (*http.Response, error) { // a boxd from before published ports
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"boxes":[{"name":"web"}]}`))}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := a.Expose(ctx, "web", 5173)
	if err == nil || !strings.Contains(err.Error(), "hasn't done it yet") || cfg[jobrun.PortKey] != "5173" {
		t.Fatalf("err %v, key %q", err, cfg[jobrun.PortKey])
	}
}

func exposeTool(a *App, args string) map[string]any {
	return callTool(context.Background(), a, json.RawMessage(`{"name":"box_expose","arguments":`+args+`}`), nil)
}

func toolText(res map[string]any) (string, bool) {
	c := res["content"].([]map[string]any)
	isErr, _ := res["isError"].(bool)
	return c[0]["text"].(string), isErr
}

// box_expose publishes only this worktree's boxes: the repo's box or one of
// its throwaways, by what each box records (#190).
func TestBoxExposeTargetsOnlyThisReposBoxes(t *testing.T) {
	origin := "https://example.com/me/my-repo.git"
	dir := newRepoWithOrigin(t, "my-repo", origin)
	rp, err := openRepo(context.Background(), execRunner{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	mine := throwawayRepoKey(rp.Origin, mode.Sizes[0])
	f := &fakePC{t: t, insts: []instance{
		{Name: "my-repo", Status: "Running", Config: map[string]string{jobrun.RepoOriginKey: rp.OriginKey}},
		{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true", jobrun.ThrowawayRepoKey: mine}},
		{Name: "my-repo-cd34", Status: "Running", Config: map[string]string{throwawayKey: "true"}}, // unpooled: no repo key
		{Name: "my-repo-ef56", Status: "Running", Config: map[string]string{throwawayKey: "true", jobrun.ThrowawayRepoKey: "another"}},
		{Name: "my-repo-cafe", Status: "Running", Config: map[string]string{}}, // repo "my-repo-cafe"'s box, not a throwaway
		{Name: "my-repo-next", Status: "Running", Config: map[string]string{}},
		{Name: "other", Status: "Running", Config: map[string]string{}},
	}}
	a, _ := testApp(f)
	for box, ok := range map[string]bool{
		"": true, "my-repo": true, "my-repo-ab12": true, "my-repo-cd34": true,
		"my-repo-ef56": false, "my-repo-cafe": false, "my-repo-next": false, "other": false, "my-repo-ab12x": false,
	} {
		got, err := a.exposeTarget(context.Background(), dir, box)
		if (err == nil) != ok {
			t.Errorf("box %q: %q, %v", box, got, err)
		}
	}
	// A box of this name that records another repo's origin is that repo's.
	f.insts[0].Config[jobrun.RepoOriginKey] = "another"
	if _, err := a.exposeTarget(context.Background(), dir, ""); err == nil || !strings.Contains(err.Error(), "another repo") {
		t.Errorf("another origin: %v", err)
	}
	// So is it from a worktree with no origin, as box run's reuse check has it.
	local := newRepoWithOrigin(t, "my-repo", "")
	if _, err := a.exposeTarget(context.Background(), local, ""); err == nil || !strings.Contains(err.Error(), "another repo") {
		t.Errorf("no origin here, one on the box: %v", err)
	}
	if _, err := a.exposeTarget(context.Background(), "", ""); err == nil {
		t.Error("no dir was accepted")
	}
}

// The tool takes a port or off, and publishes through the CLI's own path.
func TestBoxExposeTool(t *testing.T) {
	dir := newRepoWithOrigin(t, "my-repo", "")
	cfg := map[string]string{}
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running", Config: cfg}}}
	a, _ := testApp(f)
	a.dashboardURL = "https://pc.example.ts.net"
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		body := `{"boxes":[{"name":"my-repo","port":8000,"publicPort":7801}]}`
		if cfg[jobrun.PortKey] == "" {
			body = `{"boxes":[{"name":"my-repo"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	for args, want := range map[string]string{
		`{"dir":` + jsonQuote(dir) + `}`:                           "port must be 1-65535",
		`{"dir":` + jsonQuote(dir) + `,"port":70000}`:              "port must be 1-65535",
		`{"dir":` + jsonQuote(dir) + `,"port":8000,"off":true}`:    "not both",
		`{"dir":` + jsonQuote(dir) + `,"port":8000,"box":"other"}`: "isn't this repo's box",
	} {
		if text, isErr := toolText(exposeTool(a, args)); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s: %q", args, text)
		}
	}
	if cfg[jobrun.PortKey] != "" {
		t.Fatalf("a refused call set the port: %q", cfg[jobrun.PortKey])
	}
	text, isErr := toolText(exposeTool(a, `{"dir":`+jsonQuote(dir)+`,"port":8000}`))
	if isErr || cfg[jobrun.PortKey] != "8000" || !strings.Contains(text, "https://pc.example.ts.net:7801/ -> port 8000 of my-repo (your tailnet login only") {
		t.Fatalf("publish: %q, key %q", text, cfg[jobrun.PortKey])
	}
	// Claude Code shows structuredContent, not the text (#33): the address is there too.
	if res := exposeTool(a, `{"dir":`+jsonQuote(dir)+`,"port":8000}`); !strings.Contains(res["structuredContent"].(map[string]any)["result"].(string), "https://pc.example.ts.net:7801/") {
		t.Fatalf("publish: %q, key %q", text, cfg[jobrun.PortKey])
	}
	text, isErr = toolText(exposeTool(a, `{"dir":`+jsonQuote(dir)+`,"off":true}`))
	if isErr || cfg[jobrun.PortKey] != "" || !strings.Contains(text, "publishes no port now") {
		t.Fatalf("off: %q, key %q", text, cfg[jobrun.PortKey])
	}
}

func jsonQuote(s string) string { b, _ := json.Marshal(s); return string(b) }
