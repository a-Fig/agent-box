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

	// A controller that queues controls, as the Worker does.
	var stored CommandResult
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/hosts/pc/commands":
			writeJSON(w, http.StatusOK, want)
		case "POST /v1/hosts/pc/commands/" + cmd.ID + "/result":
			if err := json.NewDecoder(r.Body).Decode(&stored); err != nil {
				t.Errorf("posted result: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	host := &Client{URL: srv.URL, Token: "host-secret"}
	got, err := host.Commands(context.Background(), "pc")
	if err != nil {
		t.Fatal(err)
	}
	if got.PollSec != 3 || len(got.Commands) != 1 || got.Commands[0].ID != cmd.ID || !got.Commands[0].CreatedAt.Equal(cmd.CreatedAt) {
		t.Fatalf("Commands() = %+v", got)
	}
	if err := host.PostResult(context.Background(), "pc", cmd.ID, wantRes); err != nil {
		t.Fatalf("PostResult() = %v", err)
	}
	var body map[string]string
	if err := json.Unmarshal(stored.Body, &body); err != nil || stored.Status != 200 || body["mode"] != "shared" {
		t.Fatalf("stored result = %d %s", stored.Status, stored.Body)
	}
}

// A host-run manager never has a control waiting: the list is [], not null.
func TestMemServerHasNoCommands(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "host-secret", ClientToken: "client-secret"})
	defer srv.Close()
	got, err := (&Client{URL: srv.URL, Token: "host-secret"}).Commands(context.Background(), "pc")
	if err != nil || got.PollSec != 30 || got.Commands == nil || len(got.Commands) != 0 {
		t.Fatalf("Commands() = %+v, %v", got, err)
	}
	// The client token can't collect controls.
	var ae *APIError
	if _, err := (&Client{URL: srv.URL, Token: "client-secret"}).Commands(context.Background(), "pc"); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client token Commands() = %v", err)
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
