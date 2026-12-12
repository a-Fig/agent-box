package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

func TestQueueFrontPostsTheControl(t *testing.T) {
	setupConfigDir(t) // no hosts.json: the default host
	a, out := testApp(&fakePC{t: t})
	a.dashboardURL = "https://pc.example.ts.net"
	code := 200
	var asked []string
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.Method+" "+r.URL.String())
		if r.Header.Get(dash.ControlHeader) != "1" || r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("headers %v", r.Header)
		}
		body := `{"box":"my-repo-ab12","state":"queued","position":1}`
		if code != 200 {
			body = `{"error":"the job isn't waiting: it has started or gone","code":"not-running"}`
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if c := run(context.Background(), a, []string{"queue", "front", queuedJobName}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, out)
	}
	if len(asked) != 1 || asked[0] != "POST https://pc.example.ts.net/api/queue/"+queuedJobName+"/front" {
		t.Fatalf("asked %v", asked)
	}
	if out.String() != queuedJobName+" is first in the queue; a session with fewer jobs running can still start first\n" {
		t.Fatalf("said %q", out)
	}

	code = 409
	out.Reset()
	if c := run(context.Background(), a, []string{"queue", "front", queuedJobName}, nil); c != 1 || !strings.Contains(out.String(), "isn't waiting in the queue") {
		t.Fatalf("started: exit %d: %s", c, out)
	}
	out.Reset()
	if c := run(context.Background(), a, []string{"queue", queuedJobName}, nil); c != 2 {
		t.Fatalf("no subcommand: exit %d: %s", c, out)
	}
}
