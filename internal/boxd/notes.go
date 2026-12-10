package boxd

import (
	"cmp"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// A host's notes on its page (#499, docs/ui.md "A host's page"). They live on the fleet manager
// (#478), not on the host. A host's token reads them but can't write them (#482), so a lent
// machine's boxd can't rewrite the fleet's notes: this page edits them only when this boxd is
// the manager. Elsewhere it shows them read-only, and box app (the laptop's client token), the
// Cloudflare dashboard (Access) and box hosts notes edit change them.

// NotesView is GET /api/notes: this host's notes, and whether this page can change them.
type NotesView struct {
	Notes    controller.HostNotes `json:"notes"`
	Editable bool                 `json:"editable"`
}

// NotesBody is POST /api/notes: the prose and specs, from the revision they were read at.
type NotesBody struct {
	Rev   int64             `json:"rev"`
	Prose string            `json:"prose"`
	Specs map[string]string `json:"specs"`
}

// HostNotesStore is where boxd reads and writes its host's notes.
type HostNotesStore struct {
	Client   *controller.Client // the manager; nil: no manager configured
	ID       string             // the host's ID there
	Editable bool               // Client holds the client token: this boxd is the manager
}

// ManagerNotesClient reaches manager, served in this process, with the client token, without
// going over the network.
func ManagerNotesClient(manager http.Handler, clientToken string) *controller.Client {
	return &controller.Client{URL: "http://manager.invalid", Token: clientToken, HTTP: &http.Client{Transport: handlerTransport{manager}}}
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func (s *Server) notesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/notes", s.getNotes)
	mux.Handle("POST /api/notes", control(http.HandlerFunc(s.putNotes)))
}

func (s *Server) getNotes(w http.ResponseWriter, r *http.Request) {
	st := s.Notes
	if st.Client == nil {
		writeError(w, http.StatusNotFound, dash.CodeNoManager, "Notes are kept on the fleet manager, and this host has none: box setup cloudflare sets one up.")
		return
	}
	n, err := st.Client.HostNotes(r.Context(), st.ID)
	if err != nil {
		writeNotesError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NotesView{Notes: n, Editable: st.Editable})
}

func (s *Server) putNotes(w http.ResponseWriter, r *http.Request) {
	st := s.Notes
	if st.Client == nil || !st.Editable {
		writeError(w, http.StatusForbidden, dash.CodeReadOnly, "notes are changed on the fleet manager's dashboard, in box app, or with box hosts notes edit")
		return
	}
	var b NotesBody
	if !decode(w, r, &b) {
		return
	}
	// Who saved them: the tailnet device or login, as a mode request records it.
	by := []rune(cmp.Or(s.device(r), "owner"))
	n, err := st.Client.PutNotes(r.Context(), st.ID, controller.PutNotesRequest{Rev: b.Rev, By: string(by[:min(len(by), controller.MaxNoteBy)]), Prose: b.Prose, Specs: b.Specs})
	if err != nil {
		writeNotesError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NotesView{Notes: n, Editable: true})
}

// writeNotesError passes on what the manager refused (a conflict, a bad spec, too large) with its
// message, and calls anything else the manager not answering.
func writeNotesError(w http.ResponseWriter, err error) {
	var api *controller.APIError
	if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != http.StatusUnauthorized && api.Status != http.StatusForbidden {
		code := dash.CodeBadRequest
		switch api.Status {
		case http.StatusConflict:
			code = dash.CodeConflict
		case http.StatusNotFound:
			code, api.Message = dash.CodeNoManager, "The fleet manager has no host notes yet: redeploy it (box setup cloudflare --redeploy, or update the managing host's boxd)."
		}
		writeError(w, api.Status, code, api.Message)
		return
	}
	writeError(w, http.StatusBadGateway, dash.CodeController, "the fleet manager didn't answer: "+err.Error())
}

// ControllerHostID is the ID this host has on the fleet manager: controller.id, else its
// machine ID cleaned up, as the publisher files it.
func ControllerHostID(cfg Config) string {
	if cfg.Controller != nil && strings.TrimSpace(cfg.Controller.ID) != "" {
		return strings.TrimSpace(cfg.Controller.ID)
	}
	return controller.SanitizeHostID(cfg.MachineID)
}

// NewHostNotesStore is this host's notes: through manager when this boxd serves it, read-only
// through pub's controller (its host token) otherwise, and none without either. The ID is the one
// the publisher files this host under.
func NewHostNotesStore(cfg Config, manager http.Handler, pub *Publisher) HostNotesStore {
	st := HostNotesStore{ID: ControllerHostID(cfg)}
	if pub != nil {
		st.Client = pub.Client
	}
	if manager != nil && cfg.Manager != nil {
		if tok, err := readTokenFile("client_token_file", cfg.Manager.ClientTokenFile); err == nil {
			st.Client, st.Editable = ManagerNotesClient(manager, tok), true
		}
	}
	return st
}
