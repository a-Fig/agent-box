package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCommandFixtures(t *testing.T) {
	var want CommandsResponse
	if err := json.Unmarshal(readFixture(t, "commands.json"), &want); err != nil {
		t.Fatal(err)
	}
	if want.PollSec != 3 || len(want.Commands) != 1 {
		t.Fatalf("unexpected commands fixture: %+v", want)
	}
	cmd := want.Commands[0]
	if cmd.ID != "c-7f3a9e12d4b8" || cmd.Method != "POST" || cmd.Path != "/api/mode" || cmd.By != "owner@example.com" || string(cmd.Body) != `{"mode": "shared"}` {
		t.Fatalf("unexpected command: %+v (body %s)", cmd, cmd.Body)
	}

	var wantRes CommandResult
	if err := json.Unmarshal(readFixture(t, "command-result.json"), &wantRes); err != nil {
		t.Fatal(err)
	}
	if wantRes.Status != 200 || !strings.Contains(string(wantRes.Body), `"mode": "shared"`) {
		t.Fatalf("unexpected command-result fixture: %+v", wantRes)
	}

	now := cmd.CreatedAt.Add(5 * time.Second)
	ms := &MemServer{HostToken: "host-secret", ClientToken: "client-secret", PollSec: 3, Now: func() time.Time { return now }}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	ms.QueueCommand("pc", cmd)

	host := &Client{URL: srv.URL, Token: "host-secret"}
	got, err := host.Commands(context.Background(), "pc")
	if err != nil {
		t.Fatal(err)
	}
	if got.PollSec != 3 || len(got.Commands) != 1 || got.Commands[0].ID != cmd.ID || !got.Commands[0].CreatedAt.Equal(cmd.CreatedAt) {
		t.Fatalf("Commands() = %+v", got)
	}
	// Collected commands are gone from the queue; the list is [] not null.
	again, err := host.Commands(context.Background(), "pc")
	if err != nil || again.Commands == nil || len(again.Commands) != 0 {
		t.Fatalf("second Commands() = %+v, %v", again, err)
	}

	if err := host.PostResult(context.Background(), "pc", cmd.ID, wantRes); err != nil {
		t.Fatalf("PostResult() = %v", err)
	}
	stored, ok := ms.Result(cmd.ID)
	if !ok || stored.Status != 200 {
		t.Fatalf("stored result = %+v, %v", stored, ok)
	}
	var body map[string]string
	if err := json.Unmarshal(stored.Body, &body); err != nil || body["mode"] != "shared" {
		t.Fatalf("stored body = %s", stored.Body)
	}

	// A command another host collected, or none at all, is 404.
	var ae *APIError
	if err := host.PostResult(context.Background(), "lab", cmd.ID, wantRes); !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("result for another host = %v", err)
	}
	if err := host.PostResult(context.Background(), "pc", "c-nope", wantRes); !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("result for unknown command = %v", err)
	}
	// The client token can't collect or answer controls.
	client := &Client{URL: srv.URL, Token: "client-secret"}
	if _, err := client.Commands(context.Background(), "pc"); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client token Commands() = %v", err)
	}
}

func TestCommandsExpireUncollected(t *testing.T) {
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	ms := &MemServer{HostToken: "h", Now: func() time.Time { return now }}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	ms.QueueCommand("pc", Command{Method: "POST", Path: "/api/mode", By: "owner@example.com"})
	now = now.Add(CommandTTL + time.Second)
	fresh := ms.QueueCommand("pc", Command{Method: "POST", Path: "/api/mode", By: "owner@example.com"})

	got, err := (&Client{URL: srv.URL, Token: "h"}).Commands(context.Background(), "pc")
	if err != nil || len(got.Commands) != 1 || got.Commands[0].ID != fresh || got.PollSec != defaultPollSec {
		t.Fatalf("Commands() = %+v, %v; want only %s", got, err, fresh)
	}
}

func TestCommandResultCap(t *testing.T) {
	ms := &MemServer{HostToken: "h"}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	id := ms.QueueCommand("pc", Command{Method: "POST", Path: "/api/mode"})
	c := &Client{URL: srv.URL, Token: "h"}
	if _, err := c.Commands(context.Background(), "pc"); err != nil {
		t.Fatal(err)
	}
	big, _ := json.Marshal(strings.Repeat("x", MaxResultBodyBytes))
	var ae *APIError
	if err := c.PostResult(context.Background(), "pc", id, CommandResult{Status: 200, Body: big}); !errors.As(err, &ae) || ae.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized result = %v, want 413", err)
	}
	if err := c.PostResult(context.Background(), "pc", id, CommandResult{Status: 42}); !errors.As(err, &ae) || ae.Status != 400 {
		t.Fatalf("bad status = %v, want 400", err)
	}
	if err := c.PostResult(context.Background(), "pc", id, CommandResult{Status: 204}); err != nil {
		t.Fatalf("empty-body result = %v", err)
	}
}

func TestCloudPauseFixture(t *testing.T) {
	var want CloudPause
	if err := json.Unmarshal(readFixture(t, "cloud-pause.json"), &want); err != nil {
		t.Fatal(err)
	}
	if !want.Paused || want.By != "owner@example.com" || want.At == nil {
		t.Fatalf("unexpected cloud-pause fixture: %+v", want)
	}

	now := *want.At
	ms := &MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: func() time.Time { return now }}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	host := &Client{URL: srv.URL, Token: "host-secret"}
	client := &Client{URL: srv.URL, Token: "client-secret"}

	// Never set: not paused.
	if p, err := client.CloudPause(context.Background()); err != nil || p.Paused || p.At != nil {
		t.Fatalf("initial CloudPause() = %+v, %v", p, err)
	}
	set, err := host.SetCloudPause(context.Background(), true, want.By)
	if err != nil || set.Paused != want.Paused || set.By != want.By || set.At == nil || !set.At.Equal(*want.At) {
		t.Fatalf("SetCloudPause() = %+v, %v; want %+v", set, err, want)
	}
	// Both tokens read it; only the host token sets it.
	for _, c := range []*Client{host, client} {
		if p, err := c.CloudPause(context.Background()); err != nil || !p.Paused || p.By != want.By {
			t.Fatalf("CloudPause() = %+v, %v", p, err)
		}
	}
	var ae *APIError
	if _, err := client.SetCloudPause(context.Background(), false, ""); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client SetCloudPause() = %v, want 403", err)
	}
	if _, err := (&Client{URL: srv.URL}).CloudPause(context.Background()); !errors.As(err, &ae) || ae.Status != 401 {
		t.Fatalf("anonymous CloudPause() = %v, want 401", err)
	}
}
