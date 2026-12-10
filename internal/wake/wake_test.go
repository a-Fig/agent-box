package wake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, status int, body any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/state" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		if s, ok := body.(string); ok {
			w.Write([]byte(s))
			return
		}
		json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestClientState(t *testing.T) {
	since := time.Date(2026, 12, 10, 1, 50, 0, 0, time.UTC)
	want := State{Runtime: Off, Since: since, Machine: &Machine{At: since, CPUPct: 3.5, MemTotal: 32 << 30, MemFree: 20 << 30, DiskFree: 100 << 30}}
	got, err := Client{URL: serve(t, 200, want).URL + "/"}.State(context.Background())
	if err != nil || got.Runtime != Off || !got.Since.Equal(since) || got.Machine == nil || got.Machine.MemFree != 20<<30 || !got.Asleep() {
		t.Fatalf("State = %+v, %v", got, err)
	}
	if got, err := (Client{URL: serve(t, 200, State{Runtime: Ready, Since: since}).URL}).State(context.Background()); err != nil || got.Asleep() {
		t.Fatalf("ready: %+v, %v", got, err)
	}
}

func TestClientStateRefusesBadAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   any
		want   string
	}{
		"not the owner":   {403, "this tailnet login may not use the waker", "403"},
		"unknown runtime": {200, State{Runtime: "dozing"}, "unknown runtime state"},
		"failed, no why":  {200, State{Runtime: Failed}, "no reason"},
		"not JSON":        {200, "<html>", "waker's state"},
	} {
		if _, err := (Client{URL: serve(t, c.status, c.body).URL}).State(context.Background()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}
