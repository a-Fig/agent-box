package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

// Host notes (#478): what box's numbers don't say about a host, kept on the
// fleet manager so they can be read while the host is down. The Worker
// (controller/src/notes.js) applies the same rules; both are tested against
// docs/protocol/controller-v1/notes-scenario.json.
const (
	// MaxNotesBytes caps a host's notes: the UTF-8 bytes of its prose, spec
	// keys and values, log entries and every by.
	MaxNotesBytes = 16 << 10
	// MaxNotesRequestBytes caps a notes write's request body.
	MaxNotesRequestBytes = 32 << 10
	// MaxNoteLog is how many log entries a host keeps; the oldest go first,
	// and also go to keep the notes within MaxNotesBytes.
	MaxNoteLog = 50
	// MaxNoteEntry caps one log entry's text, in characters.
	MaxNoteEntry = 500
	// MaxNoteSpecs caps how many specs a host has.
	MaxNoteSpecs = 32
	// MaxNoteSpecValue caps a spec's value, in characters.
	MaxNoteSpecValue = 200
	// MaxNoteBy caps who a change is recorded as, in characters.
	MaxNoteBy = 100
	// NotesHistory is how many earlier versions of a host's notes are kept.
	NotesHistory = 20
)

// NoteText is a host's prose: the owner's free text, who wrote it and when.
type NoteText struct {
	Text string    `json:"text"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// NoteSpec is one structured spec, such as gpu or reliability.
type NoteSpec struct {
	Value string    `json:"value"`
	By    string    `json:"by"`
	At    time.Time `json:"at"`
}

// NoteEntry is one dated observation in a host's log.
type NoteEntry struct {
	Text string    `json:"text"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// HostNotes is one host's notes (GET /v1/hosts/{id}/notes). Rev goes up on
// every change; a host with none has Rev 0.
type HostNotes struct {
	ID    string              `json:"id"`
	Rev   int64               `json:"rev"`
	Prose *NoteText           `json:"prose,omitempty"`
	Specs map[string]NoteSpec `json:"specs,omitempty"`
	Log   []NoteEntry         `json:"log,omitempty"`
}

// NotesResponse is GET /v1/notes: every host with notes, by ID.
type NotesResponse struct {
	Notes []HostNotes `json:"notes"`
}

// PutNotesRequest replaces a host's prose and specs (PUT /v1/hosts/{id}/notes).
// Rev is the revision it was read at; a spec left out is removed. It adds
// nothing to the log, but the oldest entries go if the new prose and specs
// need their room under the size cap.
type PutNotesRequest struct {
	Rev   int64             `json:"rev"`
	By    string            `json:"by"`
	Prose string            `json:"prose"`
	Specs map[string]string `json:"specs"`
}

// AppendNoteRequest adds an observation, sets specs, or both
// (POST /v1/hosts/{id}/notes/log). It never changes the prose, and needs no
// revision. An empty spec value removes the spec.
type AppendNoteRequest struct {
	By    string            `json:"by"`
	Text  string            `json:"text"`
	Specs map[string]string `json:"specs"`
}

// noteError is a write the rules refuse: its HTTP status, code and message.
type noteError struct {
	status    int
	code, msg string
}

func (e *noteError) Error() string { return e.msg }

func badNote(msg string) *noteError { return &noteError{http.StatusBadRequest, "bad_request", msg} }

func validSpecKey(k string) bool {
	if len(k) < 1 || len(k) > 32 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func checkBy(by string) *noteError {
	if by == "" || utf8.RuneCountInString(by) > MaxNoteBy || !utf8.ValidString(by) {
		return badNote(fmt.Sprintf("by must name who made the change, in at most %d characters.", MaxNoteBy))
	}
	return nil
}

func checkSpecs(specs map[string]string, allowEmpty bool) *noteError {
	for k, v := range specs {
		if !validSpecKey(k) {
			return badNote("A spec's name must match ^[a-z0-9-]{1,32}$.")
		}
		if (v == "" && !allowEmpty) || utf8.RuneCountInString(v) > MaxNoteSpecValue || !utf8.ValidString(v) {
			return badNote(fmt.Sprintf("A spec's value must be 1 to %d characters.", MaxNoteSpecValue))
		}
	}
	return nil
}

// notesBytes is what counts toward MaxNotesBytes.
func notesBytes(n HostNotes) int {
	total := 0
	if n.Prose != nil {
		total += len(n.Prose.Text) + len(n.Prose.By)
	}
	for k, s := range n.Specs {
		total += len(k) + len(s.Value) + len(s.By)
	}
	for _, e := range n.Log {
		total += len(e.Text) + len(e.By)
	}
	return total
}

// finishNotes checks n and counts the revision. keep is how many of the
// newest log entries must stay: an append's own entry is refused with 413
// rather than trimmed away behind a 200.
func finishNotes(n HostNotes, keep int) (HostNotes, *noteError) {
	if len(n.Specs) > MaxNoteSpecs {
		return HostNotes{}, badNote(fmt.Sprintf("A host has at most %d specs.", MaxNoteSpecs))
	}
	if len(n.Specs) == 0 {
		n.Specs = nil
	}
	if len(n.Log) > MaxNoteLog {
		n.Log = slices.Clone(n.Log[len(n.Log)-MaxNoteLog:])
	}
	// The log gives way to the cap, oldest first, so it can't fill the notes
	// and lock out the owner's prose and newer observations.
	for len(n.Log) > keep && notesBytes(n) > MaxNotesBytes {
		n.Log = n.Log[1:]
	}
	if notesBytes(n) > MaxNotesBytes {
		return HostNotes{}, &noteError{http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("A host's notes are at most %d bytes.", MaxNotesBytes)}
	}
	n.Rev++
	return n, nil
}

// noteTime is now to the second, as the Worker records it.
func noteTime(now time.Time) time.Time { return now.UTC().Truncate(time.Second) }

// applyPutNotes is cur with req's prose and specs. A field that changed is
// recorded as by req.By now; one that didn't keeps who set it.
func applyPutNotes(cur HostNotes, req PutNotesRequest, now time.Time) (HostNotes, *noteError) {
	if err := checkBy(req.By); err != nil {
		return HostNotes{}, err
	}
	if !utf8.ValidString(req.Prose) {
		return HostNotes{}, badNote("The prose must be UTF-8.")
	}
	if err := checkSpecs(req.Specs, false); err != nil {
		return HostNotes{}, err
	}
	if req.Rev != cur.Rev {
		return HostNotes{}, &noteError{http.StatusConflict, "conflict", fmt.Sprintf("The notes are at revision %d, not %d: read them again.", cur.Rev, req.Rev)}
	}
	at := noteTime(now)
	next := HostNotes{ID: cur.ID, Rev: cur.Rev, Log: cur.Log}
	switch {
	case req.Prose == "":
	case cur.Prose != nil && cur.Prose.Text == req.Prose:
		next.Prose = cur.Prose
	default:
		next.Prose = &NoteText{Text: req.Prose, By: req.By, At: at}
	}
	if len(req.Specs) > 0 {
		next.Specs = make(map[string]NoteSpec, len(req.Specs))
	}
	for k, v := range req.Specs {
		if old, ok := cur.Specs[k]; ok && old.Value == v {
			next.Specs[k] = old
		} else {
			next.Specs[k] = NoteSpec{Value: v, By: req.By, At: at}
		}
	}
	return finishNotes(next, 0)
}

// applyAppendNote is cur with req's entry added to the log and its specs set.
func applyAppendNote(cur HostNotes, req AppendNoteRequest, now time.Time) (HostNotes, *noteError) {
	if err := checkBy(req.By); err != nil {
		return HostNotes{}, err
	}
	if req.Text == "" && len(req.Specs) == 0 {
		return HostNotes{}, badNote("An observation needs text, specs, or both.")
	}
	if utf8.RuneCountInString(req.Text) > MaxNoteEntry || !utf8.ValidString(req.Text) {
		return HostNotes{}, badNote(fmt.Sprintf("An observation is at most %d characters.", MaxNoteEntry))
	}
	if err := checkSpecs(req.Specs, true); err != nil {
		return HostNotes{}, err
	}
	at := noteTime(now)
	next := HostNotes{ID: cur.ID, Rev: cur.Rev, Prose: cur.Prose, Log: slices.Clone(cur.Log)}
	next.Specs = make(map[string]NoteSpec, len(cur.Specs)+len(req.Specs))
	for k, s := range cur.Specs {
		next.Specs[k] = s
	}
	for k, v := range req.Specs {
		switch old, ok := next.Specs[k]; {
		case v == "":
			delete(next.Specs, k)
		case ok && old.Value == v:
		default:
			next.Specs[k] = NoteSpec{Value: v, By: req.By, At: at}
		}
	}
	keep := 0
	if req.Text != "" {
		next.Log = append(next.Log, NoteEntry{Text: req.Text, By: req.By, At: at})
		keep = 1
	}
	return finishNotes(next, keep)
}

// storedNotes is a host's notes and its earlier versions, newest last.
type storedNotes struct {
	Notes   HostNotes   `json:"notes"`
	History []HostNotes `json:"history,omitempty"`
}

type notesFile struct {
	Hosts map[string]storedNotes `json:"hosts"`
}

// loadNotesLocked reads NotesFile once. A missing file is no notes.
func (s *MemServer) loadNotesLocked() error {
	if s.notesLoaded {
		return nil
	}
	s.notes = map[string]storedNotes{}
	if s.NotesFile != "" {
		b, err := os.ReadFile(s.NotesFile)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil {
			var f notesFile
			if err := json.Unmarshal(b, &f); err != nil {
				return fmt.Errorf("%s: %w", s.NotesFile, err)
			}
			if f.Hosts != nil {
				s.notes = f.Hosts
			}
		}
	}
	s.notesLoaded = true
	return nil
}

func (s *MemServer) handleAllNotes(w http.ResponseWriter) {
	s.mu.Lock()
	err := s.loadNotesLocked()
	out := NotesResponse{Notes: []HostNotes{}}
	for _, st := range s.notes {
		out.Notes = append(out.Notes, st.Notes)
	}
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved notes.")
		return
	}
	slices.SortFunc(out.Notes, func(a, b HostNotes) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	writeJSON(w, http.StatusOK, out)
}

// handleGetNotes is a host's notes, or with ?rev=N an earlier version of them.
func (s *MemServer) handleGetNotes(w http.ResponseWriter, r *http.Request, id string) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	s.mu.Lock()
	err := s.loadNotesLocked()
	st := s.notes[id]
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved notes.")
		return
	}
	cur := st.Notes
	cur.ID = id
	raw := r.URL.Query().Get("rev")
	if raw == "" {
		writeJSON(w, http.StatusOK, cur)
		return
	}
	rev, perr := strconv.ParseInt(raw, 10, 64)
	if perr != nil || rev < 1 {
		writeError(w, http.StatusBadRequest, "bad_request", "rev must be a revision number.")
		return
	}
	if rev == cur.Rev {
		writeJSON(w, http.StatusOK, cur)
		return
	}
	for _, old := range st.History {
		if old.Rev == rev {
			writeJSON(w, http.StatusOK, old)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("Revision %d isn't kept; the last %d are.", rev, NotesHistory+1))
}

// handleWriteNotes applies a PUT (replace) or POST (append) to a host's notes
// and saves them, keeping the version it replaces.
func (s *MemServer) handleWriteNotes(w http.ResponseWriter, r *http.Request, id string, appendOnly bool, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxNotesRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Request body exceeds the %d-byte limit.", MaxNotesRequestBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "Unable to read request body.")
		return
	}
	var put PutNotesRequest
	var add AppendNoteRequest
	target := any(&put)
	if appendOnly {
		target = &add
	}
	if err := json.Unmarshal(body, target); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Malformed JSON body.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadNotesLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved notes.")
		return
	}
	st := s.notes[id]
	cur := st.Notes
	cur.ID = id
	var next HostNotes
	var nerr *noteError
	if appendOnly {
		next, nerr = applyAppendNote(cur, add, now)
	} else {
		next, nerr = applyPutNotes(cur, put, now)
	}
	if nerr != nil {
		writeError(w, nerr.status, nerr.code, nerr.msg)
		return
	}
	updated := storedNotes{Notes: next, History: st.History}
	if cur.Rev > 0 {
		updated.History = append(slices.Clone(st.History), cur)
		if len(updated.History) > NotesHistory {
			updated.History = updated.History[len(updated.History)-NotesHistory:]
		}
	}
	all := make(map[string]storedNotes, len(s.notes)+1)
	for k, v := range s.notes {
		all[k] = v
	}
	all[id] = updated
	if s.NotesFile != "" {
		if err := writeFileAtomic(s.NotesFile, notesFile{Hosts: all}); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't save the notes, so they didn't change.")
			return
		}
	}
	s.notes = all
	writeJSON(w, http.StatusOK, next)
}
