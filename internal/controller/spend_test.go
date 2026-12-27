package controller

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// The same steps the Worker's test runs (#874).
func TestSpendScenario(t *testing.T) { runScenario(t, "spend-scenario.json") }

func TestSpendOutlivesRestart(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	serve := func() *Client {
		s := &MemServer{HostToken: "host-tok", ClientToken: "client-tok", Now: func() time.Time { return now },
			QueueFile: filepath.Join(dir, "queue.json"), SpendFile: filepath.Join(dir, "spend.json")}
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		return &Client{URL: srv.URL, Token: "client-tok"}
	}
	r := SpendReport{Source: "aaaa", Laptop: "laptop-a", Month: "2026-12", SpentUSD: 2, CapUSD: 10, MaxConcurrent: 4}
	box := serve()
	if _, err := box.ReportSpend(ctx, "cloud-one", r); err != nil {
		t.Fatal(err)
	}
	r.RateUSD, r.MaxSec = 0.001, 600
	for _, job := range []string{"a.1", "a.2"} {
		if _, err := box.AddTicket(ctx, TicketRequest{Job: job, Size: "medium", Hosts: []TicketHost{{ID: "cloud-one", Cloud: true}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := box.StartTicket(ctx, job, "cloud-one", &r); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(100 * time.Second)
	if _, err := box.DropTicket(ctx, "a.1"); err != nil {
		t.Fatal(err)
	}
	f, err := serve().Fleet(ctx)
	if got := f.Spend["cloud-one"]; err != nil || got.SpentUSD != 2.1 || got.RunningUSD != 0.1 || got.Running != 1 || got.CapUSD != 10 {
		t.Fatalf("after a restart the month is %+v, %v", got, err)
	}
}
