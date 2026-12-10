package boxd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

func notesRig(t *testing.T, st HostNotesStore) func(method, body string) (int, NotesView, string) {
	t.Helper()
	srv := httptest.NewServer((&Server{W: &Watcher{}, Notes: st}).Handler())
	t.Cleanup(srv.Close)
	return func(method, body string) (int, NotesView, string) {
		req, _ := http.NewRequest(method, srv.URL+"/api/notes", strings.NewReader(body))
		if method == http.MethodPost {
			req.Header.Set(dash.ControlHeader, "1")
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var v NotesView
		json.Unmarshal(raw, &v)
		return resp.StatusCode, v, string(raw)
	}
}

// A boxd that is the fleet manager edits its own notes on its page (#499).
func TestNotesOnTheManager(t *testing.T) {
	mgr := &controller.MemServer{HostToken: "h", ClientToken: "c", Now: func() time.Time { return time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC) }}
	call := notesRig(t, HostNotesStore{Client: ManagerNotesClient(mgr, "c"), ID: "example-pc", Editable: true})

	code, v, raw := call("GET", "")
	if code != 200 || !v.Editable || v.Notes.ID != "example-pc" || v.Notes.Rev != 0 {
		t.Fatalf("get: %d %s", code, raw)
	}
	code, v, raw = call("POST", `{"rev":0,"prose":"Old gaming PC.","specs":{"gpu":"Example GPU"}}`)
	if code != 200 || v.Notes.Rev != 1 || v.Notes.Prose == nil || v.Notes.Prose.Text != "Old gaming PC." || v.Notes.Specs["gpu"].Value != "Example GPU" {
		t.Fatalf("save: %d %s", code, raw)
	}
	if code, _, raw = call("POST", `{"rev":0,"prose":"Mine."}`); code != 409 || !strings.Contains(raw, `"code":"conflict"`) {
		t.Fatalf("stale save: %d %s", code, raw)
	}
	if code, _, raw = call("POST", `{"rev":1,"specs":{"bad key":"x"}}`); code != 400 {
		t.Fatalf("bad spec: %d %s", code, raw)
	}
}

// Any other boxd reads with its host token and can't save: that token can't write notes (#482).
func TestNotesReadOnlyElsewhere(t *testing.T) {
	mgr := httptest.NewServer(&controller.MemServer{HostToken: "h", ClientToken: "c"})
	t.Cleanup(mgr.Close)
	if _, err := (&controller.Client{URL: mgr.URL, Token: "c"}).PutNotes(t.Context(), "example-pc", controller.PutNotesRequest{By: "owner", Prose: "Lent PC."}); err != nil {
		t.Fatal(err)
	}
	call := notesRig(t, HostNotesStore{Client: &controller.Client{URL: mgr.URL, Token: "h"}, ID: "example-pc"})
	code, v, raw := call("GET", "")
	if code != 200 || v.Editable || v.Notes.Prose == nil || v.Notes.Prose.Text != "Lent PC." {
		t.Fatalf("get: %d %s", code, raw)
	}
	if code, _, raw = call("POST", `{"rev":1,"prose":"Mine."}`); code != 403 || !strings.Contains(raw, `"code":"read-only"`) {
		t.Fatalf("save: %d %s", code, raw)
	}

	// No manager at all, and one that doesn't answer.
	if code, _, raw = notesRig(t, HostNotesStore{ID: "example-pc"})("GET", ""); code != 404 || !strings.Contains(raw, `"code":"no-manager"`) {
		t.Fatalf("no manager: %d %s", code, raw)
	}
	mgr.Close()
	if code, _, raw = call("GET", ""); code != 502 {
		t.Fatalf("manager down: %d %s", code, raw)
	}
}

func TestNewHostNotesStore(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "client")
	os.WriteFile(tok, []byte("c\n"), 0o600)
	cfg := Config{MachineID: "Example PC", Manager: &ManagerConfig{ClientTokenFile: tok}}
	if st := NewHostNotesStore(cfg, nil, nil); st.Client != nil || st.ID != "example-pc" {
		t.Errorf("nothing configured: %+v", st)
	}
	pub := &Publisher{Client: &controller.Client{URL: "https://ctl.example", Token: "h"}}
	cfg.Controller = &ControllerConfig{ID: "main-pc"}
	if st := NewHostNotesStore(cfg, nil, pub); st.Client != pub.Client || st.Editable || st.ID != "main-pc" {
		t.Errorf("publisher only: %+v", st)
	}
	if st := NewHostNotesStore(cfg, &controller.MemServer{}, pub); st.Client == pub.Client || !st.Editable {
		t.Errorf("manager: %+v", st)
	}
}
