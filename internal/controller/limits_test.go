package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestHostLimitsFixtures(t *testing.T) {
	var want Fleet
	var set HostLimits
	if err := json.Unmarshal(readFixture(t, "fleet-limits.json"), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readFixture(t, "host-limits.json"), &set); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", Now: func() time.Time { return *set.At }})
	defer srv.Close()
	host, client := &Client{URL: srv.URL, Token: "h"}, &Client{URL: srv.URL, Token: "c"}
	ctx := context.Background()

	// Agents hold the client token, and it can't raise a cap.
	var ae *APIError
	if _, err := client.SetHostLimits(ctx, "daytona", HostLimits{CapUSD: ptr(1e5)}); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client SetHostLimits = %v, want 403", err)
	}
	// Each change sets what it gives and keeps the rest.
	if _, err := host.SetHostLimits(ctx, "daytona", HostLimits{CapUSD: ptr(10.0), MaxConcurrent: ptr(8), SpentAdjust: set.SpentAdjust, By: "someone"}); err != nil {
		t.Fatal(err)
	}
	got, err := host.SetHostLimits(ctx, "daytona", HostLimits{CapUSD: set.CapUSD, By: " " + set.By + " "})
	if err != nil || !reflect.DeepEqual(got, set) {
		t.Fatalf("SetHostLimits = %+v, %v; want %+v", got, err, set)
	}
	if f, err := client.Fleet(ctx); err != nil || !reflect.DeepEqual(f, want) {
		t.Fatalf("Fleet() = %+v, %v; want %+v", f, err, want)
	}
}

func TestHostLimitsValidation(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c"})
	defer srv.Close()
	put := func(id, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/hosts/"+id+"/limits", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer h")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var er ErrorResponse
		json.NewDecoder(resp.Body).Decode(&er)
		return resp.StatusCode, er.Message
	}
	// controller/test/limits.test.mjs has the same cases.
	for _, tc := range []struct {
		id, body string
		status   int
		msg      string
	}{
		{"m", `{"capUSD": 0, "maxConcurrent": 1, "maxTimeoutSec": 86400, "keepSec": 0}`, 200, ""},
		{"m", `{"capUSD": 12.5, "maxConcurrent": null, "extra": true}`, 200, ""},
		{"m", `{`, 400, "needs numbers"},
		{"m", `{"capUSD": "40"}`, 400, "needs numbers"},
		{"m", `{"capUSD": 40, "by": 7}`, 400, "needs numbers"},
		{"m", `{}`, 400, "at least one"},
		{"m", `{"capUSD": null}`, 400, "at least one"},
		{"m", `{"capUSD": -1}`, 400, "capUSD must be from 0"},
		{"m", `{"capUSD": 1000001}`, 400, "from 0 to 1000000"},
		{"m", `{"maxConcurrent": 0}`, 400, "whole number from 1 to 100"},
		{"m", `{"maxConcurrent": 1.5}`, 400, "whole number"},
		{"m", `{"maxTimeoutSec": 86401}`, 400, "maxTimeoutSec"},
		{"m", `{"keepSec": -1}`, 400, "keepSec"},
		{"m", `{"queueWaitSec": 0}`, 200, ""},
		{"m", `{"queueWaitSec": 86401}`, 400, "queueWaitSec must be a whole number from 0 to 86400"},
		{"m", `{"queueWaitSec": 1.5}`, 400, "queueWaitSec"},
		{"m", `{"spentAdjust": {"month": "2026-12", "usd": -3.5, "extra": 1}}`, 200, ""},
		{"m", `{"spentAdjust": 5}`, 400, "needs numbers"},
		{"m", `{"spentAdjust": {"month": "2026-12", "usd": "5"}}`, 400, "needs numbers"},
		{"m", `{"spentAdjust": {"month": "2026-12"}}`, 400, "spentAdjust must be"},
		{"m", `{"spentAdjust": {"month": "December", "usd": 5}}`, 400, "spentAdjust must be"},
		{"m", `{"spentAdjust": {"month": "2026-12", "usd": 1000001}}`, 400, "spentAdjust must be"},
		{"m", `{"capUSD": 1, "by": "` + strings.Repeat("é", 101) + `"}`, 400, "by is at most 100"},
		{"m", `{"capUSD": 1, "by": "` + strings.Repeat(" ", 5000) + `"}`, 413, "limit"},
		{"M", `{"capUSD": 1}`, 400, "host ID"},
	} {
		if status, msg := put(tc.id, tc.body); status != tc.status || !strings.Contains(msg, tc.msg) {
			t.Errorf("PUT %s %.40s = %d %q, want %d %q", tc.id, tc.body, status, msg, tc.status, tc.msg)
		}
	}
	for i := range MaxLimitHosts - 1 { // m has some
		if status, msg := put(fmt.Sprintf("h%d", i), `{"capUSD": 1}`); status != 200 {
			t.Fatalf("host %d: %d %s", i, status, msg)
		}
	}
	if status, msg := put("one-more", `{"capUSD": 1}`); status != 400 || !strings.Contains(msg, "64 hosts have limits") {
		t.Errorf("a 65th host = %d %q", status, msg)
	}
	if status, _ := put("m", `{"capUSD": 2}`); status != 200 {
		t.Errorf("a change at the limit = %d", status)
	}
}

func TestLimitsFile(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "limits.json")
	serve := func() *Client { // a restart
		srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", LimitsFile: path})
		t.Cleanup(srv.Close)
		return &Client{URL: srv.URL, Token: "h"}
	}
	if _, err := serve().SetHostLimits(ctx, "modal", HostLimits{CapUSD: ptr(5.0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := serve().SetHostLimits(ctx, "modal", HostLimits{KeepSec: ptr(60)}); err != nil {
		t.Fatal(err)
	}
	if f, err := serve().Fleet(ctx); err != nil || *f.Limits["modal"].CapUSD != 5 || *f.Limits["modal"].KeepSec != 60 {
		t.Fatalf("after restarts: %+v, %v", f, err)
	}
	// One that can't be read is an error, and isn't written over: it may hold a lowered cap.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if _, err := serve().Fleet(ctx); !errors.As(err, &ae) || ae.Status != 500 {
		t.Errorf("Fleet with a bad file = %v, want 500", err)
	}
	if _, err := serve().SetHostLimits(ctx, "modal", HostLimits{CapUSD: ptr(9.0)}); !errors.As(err, &ae) || ae.Status != 500 {
		t.Errorf("SetHostLimits with a bad file = %v, want 500", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Errorf("the bad file was replaced with %s", b)
	}
}
