package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

func TestUsedLine(t *testing.T) {
	wait, low := 52.0, 10.0
	for _, tc := range []struct {
		u    *dash.Usage
		want string
	}{
		{nil, ""},
		{&dash.Usage{CPUs: 4}, ""}, // no readings
		{&dash.Usage{CPUs: 4, CPUSeconds: 60, CPUPct: 35.4, MemSeconds: 60, MemMax: 1181116006, MemLimit: 4 << 30, CPUWaitPct: &low},
			"used: CPU avg 35% of 4 CPUs, memory peak 1.1 GiB of 4.0 GiB"},
		{&dash.Usage{CPUs: 1, CPUSeconds: 5, CPUPct: 12, MemSeconds: 5, MemMax: 25 << 20, MemLimit: 2 << 30}, "used: CPU avg 12% of 1 CPU, memory peak 25 MiB of 2.0 GiB"},
		{&dash.Usage{CPUs: 2, OOMKills: 1}, "used: out of memory (1 killed)"}, // killed before any reading
		{&dash.Usage{CPUs: 2, CPUSeconds: 60, CPUPct: 99, MemSeconds: 60, MemMax: 4 << 30, MemLimit: 4 << 30, OOMKills: 2, CPUWaitPct: &wait, Shared: true},
			"used: CPU avg 99% of 2 CPUs, memory peak 4.0 GiB of 4.0 GiB, out of memory (2 killed), waited for CPU 52% of the time (shared with another job on the box)"},
	} {
		if got := usedLine(tc.u); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.u, got, tc.want)
		}
	}
}

func TestJobUsedAsksBoxdForTheEndedJob(t *testing.T) {
	a, _ := testApp(&fakePC{t: t})
	a.dashboardURL = "https://pc.example.ts.net"
	var asked string
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		asked = r.Method + " " + r.URL.String()
		body := `{"box":"web","id":"20261211-120000-ab12","state":"done","usage":{"cpus":4,"cpuSeconds":30,"cpuPct":50,"memSeconds":30,"memMax":1073741824,"memLimit":4294967296}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if got := a.jobUsed(context.Background(), "web.20261211-120000-ab12"); got != "used: CPU avg 50% of 4 CPUs, memory peak 1.0 GiB of 4.0 GiB" {
		t.Fatalf("used %q", got)
	}
	if asked != "GET https://pc.example.ts.net/api/queue/web.20261211-120000-ab12" {
		t.Fatalf("asked %q", asked)
	}
	a.Project = "custom" // boxd reads only the agents project
	if got := a.jobUsed(context.Background(), "web.20261211-120000-ab12"); got != "" {
		t.Fatalf("custom project: %q", got)
	}
}
