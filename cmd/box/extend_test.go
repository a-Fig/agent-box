package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

func TestExtendPostsTheBoxsCreatedAtAndHours(t *testing.T) {
	a, out := testApp(&fakePC{t: t})
	a.dashboardURL = "https://pc.example.ts.net"
	created := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	expires := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	var sent dash.ExtendBody
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		reply := func(code int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		switch r.Method + " " + r.URL.String() {
		case "GET https://pc.example.ts.net/api/state":
			return reply(200, `{"boxes":[{"name":"other","createdAt":"2026-12-01T00:00:00Z"},{"name":"web","createdAt":"2026-12-10T09:00:00Z"}]}`)
		case "POST https://pc.example.ts.net/api/boxes/web/extend":
			if r.Header.Get(dash.ControlHeader) != "1" || r.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("headers %v", r.Header)
			}
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(dash.Box{Name: "web", ExpiresAt: &expires})
			return reply(200, string(b))
		}
		t.Fatalf("asked %s %s", r.Method, r.URL)
		return nil, nil
	}
	if c := run(context.Background(), a, []string{"extend", "web", "4h"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, out)
	}
	if sent.Hours != 4 || !sent.CreatedAt.Equal(created) {
		t.Fatalf("sent %+v", sent)
	}
	if want := "web now expires " + expires.Local().Format(time.DateTime) + "\n"; out.String() != want {
		t.Fatalf("said %q, want %q", out, want)
	}
}

func TestExtendSaysWhatBoxdRefused(t *testing.T) {
	a, out := testApp(&fakePC{t: t})
	a.dashboardURL = "https://pc.example.ts.net"
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		body, code := `{"boxes":[{"name":"svc","createdAt":"2026-12-10T09:00:00Z"}]}`, 200
		if r.Method == http.MethodPost {
			body, code = `{"error":"svc is a service and never expires","code":"conflict"}`, 409
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if c := run(context.Background(), a, []string{"extend", "svc", "1h"}, nil); c != 1 || !strings.Contains(out.String(), "never expires") {
		t.Fatalf("exit %d: %s", c, out)
	}
	out.Reset()
	if c := run(context.Background(), a, []string{"extend", "gone", "1h"}, nil); c != 1 || !strings.Contains(out.String(), "no box gone") {
		t.Fatalf("missing box: exit %d: %s", c, out)
	}
}

func TestExtendTakesOnlyThePagesHours(t *testing.T) {
	for _, s := range []string{"2h", "90m", "1", "24h0m1s", "-1h"} {
		if _, err := parseExtendHours(s); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	for s, want := range map[string]int{"1h": 1, "4h": 4, "24h": 24, "60m": 1} {
		if h, err := parseExtendHours(s); err != nil || h != want {
			t.Errorf("%s: %d, %v", s, h, err)
		}
	}
	a, out := testApp(&fakePC{t: t})
	if c := run(context.Background(), a, []string{"extend", "web", "2h"}, nil); c != 2 || !strings.Contains(out.String(), "1h, 4h or 24h") {
		t.Fatalf("exit %d: %s", c, out)
	}
}
