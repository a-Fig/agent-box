package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type notesStep struct {
	Name         string         `json:"name"`
	Token        string         `json:"token"`
	Method       string         `json:"method"`
	Path         string         `json:"path"`
	Body         map[string]any `json:"body"`
	Fill         map[string]int `json:"fill"`
	Times        int            `json:"times"`
	Status       int            `json:"status"`
	Expect       any            `json:"expect"`
	LogLength    *int           `json:"logLength"`
	FirstLogText *string        `json:"firstLogText"`
	FirstLogFrom *string        `json:"firstLogStart"`
	LastLogFrom  *string        `json:"lastLogStart"`
	SpecCount    *int           `json:"specCount"`
}

// assertSubset checks want is a subset of got, as notes.test.mjs does.
func assertSubset(t *testing.T, got, want any, where string) {
	t.Helper()
	switch w := want.(type) {
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			t.Fatalf("%s: got %v, want %d elements", where, got, len(w))
		}
		for i := range w {
			assertSubset(t, g[i], w[i], fmt.Sprintf("%s[%d]", where, i))
		}
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("%s: got %v, want an object", where, got)
		}
		for k, v := range w {
			assertSubset(t, g[k], v, where+"."+k)
		}
	default:
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v, want %v", where, got, want)
		}
	}
}

func runNotesScenario(t *testing.T, s *MemServer) {
	t.Helper()
	var scenario struct {
		Now   time.Time   `json:"now"`
		Steps []notesStep `json:"steps"`
	}
	if err := json.Unmarshal(readFixture(t, "notes-scenario.json"), &scenario); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return scenario.Now }
	tokens := map[string]string{"host": s.HostToken, "client": s.ClientToken}
	var rev float64
	for _, step := range scenario.Steps {
		var got map[string]any
		for i := range max(step.Times, 1) {
			var body []byte
			if step.Body != nil {
				b := map[string]any{}
				raw, _ := json.Marshal(step.Body)
				json.Unmarshal(raw, &b)
				if b["rev"] == "$rev" {
					b["rev"] = rev
				}
				for k, v := range b {
					if s, ok := v.(string); ok {
						b[k] = strings.ReplaceAll(s, "$i", strconv.Itoa(i))
					}
				}
				for field, n := range step.Fill {
					obj := b
					parts := strings.Split(field, ".")
					for _, p := range parts[:len(parts)-1] {
						next, ok := obj[p].(map[string]any)
						if !ok {
							next = map[string]any{}
							obj[p] = next
						}
						obj = next
					}
					last := parts[len(parts)-1]
					s, _ := obj[last].(string)
					obj[last] = s + strings.Repeat("x", max(0, n-len(s)))
				}
				body, _ = json.Marshal(b)
			}
			req := httptest.NewRequest(step.Method, step.Path, bytes.NewReader(body))
			if tok := tokens[step.Token]; tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			got = nil
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s: body %q: %v", step.Name, rec.Body.String(), err)
			}
			if rec.Code != step.Status {
				t.Fatalf("%s: status %d, want %d: %v", step.Name, rec.Code, step.Status, got)
			}
			if r, ok := got["rev"].(float64); ok && rec.Code == http.StatusOK && !strings.Contains(step.Path, "?") {
				rev = r
			}
		}
		if step.Expect != nil {
			assertSubset(t, any(got), step.Expect, step.Name)
		}
		log, _ := got["log"].([]any)
		if step.LogLength != nil && len(log) != *step.LogLength {
			t.Fatalf("%s: log length %d, want %d", step.Name, len(log), *step.LogLength)
		}
		if step.FirstLogText != nil && (len(log) == 0 || log[0].(map[string]any)["text"] != *step.FirstLogText) {
			t.Fatalf("%s: first entry %v, want %q", step.Name, log, *step.FirstLogText)
		}
		logText := func(at int) string {
			if at < 0 || at >= len(log) {
				return ""
			}
			s, _ := log[at].(map[string]any)["text"].(string)
			return s
		}
		if step.FirstLogFrom != nil && !strings.HasPrefix(logText(0), *step.FirstLogFrom) {
			t.Fatalf("%s: first entry %.20q, want it to start %q", step.Name, logText(0), *step.FirstLogFrom)
		}
		if step.LastLogFrom != nil && !strings.HasPrefix(logText(len(log)-1), *step.LastLogFrom) {
			t.Fatalf("%s: last entry %.20q, want it to start %q", step.Name, logText(len(log)-1), *step.LastLogFrom)
		}
		if specs, _ := got["specs"].(map[string]any); step.SpecCount != nil && len(specs) != *step.SpecCount {
			t.Fatalf("%s: %d specs, want %d", step.Name, len(specs), *step.SpecCount)
		}
	}
}

func TestMemServerFollowsTheNotesScenario(t *testing.T) {
	runNotesScenario(t, &MemServer{HostToken: "host-secret-token", ClientToken: "client-secret-token"})
}

// The same scenario with a notes file, which then holds what was written and
// is read back by a new server, as after boxd restarts.
func TestNotesFileKeepsNotesAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.json")
	s := &MemServer{HostToken: "h", ClientToken: "c", NotesFile: path}
	runNotesScenario(t, s)
	again := &MemServer{HostToken: "h", ClientToken: "c", NotesFile: path}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/hosts/example-pc/notes?rev=40", nil)
	req.Header.Set("Authorization", "Bearer c")
	again.ServeHTTP(rec, req)
	var n HostNotes
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &n) != nil || n.Rev != 40 {
		t.Fatalf("after a restart, rev 40 = %d %s", rec.Code, rec.Body)
	}
	srv := httptest.NewServer(again)
	defer srv.Close()
	client := &Client{URL: srv.URL, Token: "c"}
	all, err := client.Notes(t.Context())
	if err != nil || len(all.Notes) != 3 || all.Notes[1].ID != "example-pc" || all.Notes[1].Rev != 54 || all.Notes[1].Specs["gpu"].By != "owner" {
		t.Fatalf("after a restart, notes = %+v, %v", all, err)
	}
	if _, err := client.AppendNote(t.Context(), "example-pc", AppendNoteRequest{By: "agent", Text: "back"}); err != nil {
		t.Fatal(err)
	}
	_, err = client.PutNotes(t.Context(), "example-pc", PutNotesRequest{Rev: 54, By: "owner"})
	if apiErr, ok := err.(*APIError); !ok || apiErr.Status != http.StatusConflict {
		t.Fatalf("a put from an old revision = %v", err)
	}
}

// A notes file that can't be written refuses the change, and the notes stay
// as they were.
func TestNotesFileThatCantBeWrittenChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-dir", "notes.json")
	s := &MemServer{HostToken: "h", ClientToken: "c", NotesFile: path}
	srv := httptest.NewServer(s)
	defer srv.Close()
	client := &Client{URL: srv.URL, Token: "c"}
	if _, err := client.AppendNote(t.Context(), "example-pc", AppendNoteRequest{By: "agent", Text: "x"}); err == nil {
		t.Fatal("a note that couldn't be saved was accepted")
	}
	all, err := client.Notes(t.Context())
	if err != nil || len(all.Notes) != 0 {
		t.Fatalf("notes after a failed save = %+v, %v", all, err)
	}
}
