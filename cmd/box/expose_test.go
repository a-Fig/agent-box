package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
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
