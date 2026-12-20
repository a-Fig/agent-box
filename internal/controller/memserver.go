package controller

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultDailyLimit = 100000
	defaultPollSec    = 30
)

// MemServer is an in-memory implementation of the controller-v1 protocol
// (docs/controller-protocol.md). Go tests use it, and boxd serves it when its
// host is the fleet manager (#357).
type MemServer struct {
	HostToken   string
	ClientToken string
	Now         func() time.Time
	DailyLimit  int
	// PollSec is the pollSec GET /v1/hosts/{id}/commands answers (default 30).
	PollSec int
	// PauseFile, when set, keeps the cloud pause across restarts: it is read
	// on first use and written on each PUT. Hosts push their state again within
	// about five minutes (the publisher's longest backoff), so only the pause
	// needs keeping. A file that can't be read
	// answers 500, which box takes as paused (#308 fails closed).
	PauseFile string
	// NotesFile, when set, keeps host notes (#478) across restarts, written
	// on each change. Unset, they live in memory.
	NotesFile string
	// PrioritiesFile, when set, keeps the fleet's tier list (#537) as
	// PauseFile keeps the pause: read on first use, written on each PUT. A
	// file that can't be read answers 500 rather than an empty list.
	PrioritiesFile string
	// OffFile, when set, keeps which hosts are off (#567), as PrioritiesFile
	// keeps the tier list.
	OffFile string

	mu        sync.Mutex
	hosts     map[string]storedHost
	usageDay  string
	requests  int
	waiting   map[string][]Command // host ID -> queued, uncollected commands
	collected map[string]collectedCmd
	results   map[string]storedResult
	nextCmd   int
	pause     CloudPause

	pauseLoaded bool // PauseFile has been read
	notes       map[string]storedNotes
	notesLoaded bool // NotesFile has been read

	priorities       Priorities
	prioritiesLoaded bool // PrioritiesFile has been read

	off       map[string]HostOff
	offLoaded bool // OffFile has been read
}

type storedHost struct {
	record HostRecord
	seq    int64
}

type collectedCmd struct {
	host string
	at   time.Time
}

type storedResult struct {
	res CommandResult
	at  time.Time
}

const memResultTTL = time.Hour

func (s *MemServer) pruneCommandsLocked(now time.Time) {
	for host, list := range s.waiting {
		kept := list[:0]
		for _, c := range list {
			if now.Sub(c.CreatedAt) <= CommandTTL {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			delete(s.waiting, host)
		} else {
			s.waiting[host] = kept
		}
	}
	for cid, col := range s.collected {
		if now.Sub(col.at) > memResultTTL {
			delete(s.collected, cid)
		}
	}
	for cid, res := range s.results {
		if now.Sub(res.at) > memResultTTL {
			delete(s.results, cid)
		}
	}
}

func (s *MemServer) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *MemServer) dailyLimit() int {
	if s.DailyLimit > 0 {
		return s.DailyLimit
	}
	return defaultDailyLimit
}

func (s *MemServer) countRequest(now time.Time) (day string, count int) {
	day = now.UTC().Format("2006-01-02")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageDay != day {
		s.usageDay = day
		s.requests = 0
	}
	s.requests++
	return day, s.requests
}

// ServeHTTP implements http.Handler for the controller-v1 endpoints.
func (s *MemServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	day, count := s.countRequest(now)

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
		writeJSON(w, http.StatusOK, HealthResponse{OK: true, Protocol: ProtocolVersion})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/hosts":
		if !s.authorize(w, r, s.ClientToken, s.HostToken) {
			return
		}
		s.handleHosts(w, now)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/usage":
		if !s.authorize(w, r, s.ClientToken, s.HostToken) {
			return
		}
		writeJSON(w, http.StatusOK, UsageResponse{Day: day, Requests: count, Limit: s.dailyLimit()})
	case r.URL.Path == "/v1/cloud/pause" && r.Method == http.MethodGet:
		if !s.authorizeAny(w, r) {
			return
		}
		s.mu.Lock()
		err := s.loadPauseLocked()
		p := s.pause
		s.mu.Unlock()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't read the saved cloud pause.")
			return
		}
		writeJSON(w, http.StatusOK, p)
	case r.URL.Path == "/v1/cloud/pause" && r.Method == http.MethodPut:
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		s.handlePutPause(w, r, now)
	// Either token reads the pause and the tier list together (#537).
	case r.URL.Path == "/v1/fleet" && r.Method == http.MethodGet:
		if !s.authorizeAny(w, r) {
			return
		}
		s.handleFleet(w)
	// Like the pause, only a host's token sets the list: boxd's owner-checked
	// page. Agents hold the client token, and the list decides where paid
	// runs go (#537 review).
	case r.URL.Path == "/v1/fleet/priorities" && r.Method == http.MethodPut:
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		s.handlePutPriorities(w, r, now)
	// Turning a free host off can send runs to a paid one, so it takes what
	// the tier list does.
	case r.Method == http.MethodPut && hostRoute(r.URL.Path, "off") != "":
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		s.handlePutHostOff(w, r, hostRoute(r.URL.Path, "off"), now)
	case r.URL.Path == "/v1/notes" && r.Method == http.MethodGet:
		if !s.authorizeAny(w, r) {
			return
		}
		s.handleAllNotes(w)
	case r.Method == http.MethodGet && hostRoute(r.URL.Path, "notes") != "":
		if !s.authorizeAny(w, r) {
			return
		}
		s.handleGetNotes(w, r, hostRoute(r.URL.Path, "notes"))
	// Notes are the client token's only write (#478): box on the laptop
	// writes them for the owner and for agents. A host's token can't.
	case r.Method == http.MethodPut && hostRoute(r.URL.Path, "notes") != "":
		if !s.authorize(w, r, s.ClientToken, s.HostToken) {
			return
		}
		s.handleWriteNotes(w, r, hostRoute(r.URL.Path, "notes"), false, now)
	case r.Method == http.MethodPost && hostRoute(r.URL.Path, "notes/log") != "":
		if !s.authorize(w, r, s.ClientToken, s.HostToken) {
			return
		}
		s.handleWriteNotes(w, r, hostRoute(r.URL.Path, "notes/log"), true, now)
	case r.Method == http.MethodGet && hostRoute(r.URL.Path, "commands") != "":
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		s.handleCommands(w, hostRoute(r.URL.Path, "commands"), now)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/hosts/") && strings.HasSuffix(r.URL.Path, "/result"):
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/hosts/"), "/")
		if len(parts) != 4 || parts[1] != "commands" || parts[3] != "result" {
			writeError(w, http.StatusNotFound, "not_found", "Unknown route.")
			return
		}
		s.handleResult(w, r, parts[0], parts[2])
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/hosts/") && strings.HasSuffix(r.URL.Path, "/state"):
		if !s.authorize(w, r, s.HostToken, s.ClientToken) {
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/hosts/"), "/state")
		if strings.Contains(id, "/") {
			writeError(w, http.StatusNotFound, "not_found", "Unknown route.")
			return
		}
		s.handlePutState(w, r, id, now)
	default:
		writeError(w, http.StatusNotFound, "not_found", "Unknown route.")
	}
}

// hostRoute returns {id} when path is /v1/hosts/{id}/<leaf>, else "".
func hostRoute(path, leaf string) string {
	id, ok := strings.CutSuffix(strings.TrimPrefix(path, "/v1/hosts/"), "/"+leaf)
	if !ok || id == "" || strings.Contains(id, "/") || !strings.HasPrefix(path, "/v1/hosts/") {
		return ""
	}
	return id
}

// QueueCommand queues cmd for host as the Worker does for a page's control,
// filling in its ID and createdAt when unset, and returns its ID.
func (s *MemServer) QueueCommand(host string, cmd Command) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cmd.ID == "" {
		s.nextCmd++
		cmd.ID = fmt.Sprintf("c-%d", s.nextCmd)
	}
	if cmd.CreatedAt.IsZero() {
		cmd.CreatedAt = s.now()
	}
	s.pruneCommandsLocked(cmd.CreatedAt)
	if s.waiting == nil {
		s.waiting = make(map[string][]Command)
	}
	s.waiting[host] = append(s.waiting[host], cmd)
	return cmd.ID
}

// Result returns the result a host posted for command id.
func (s *MemServer) Result(id string) (CommandResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.results[id]
	return r.res, ok
}

func (s *MemServer) handleCommands(w http.ResponseWriter, id string, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}
	s.mu.Lock()
	s.pruneCommandsLocked(now)
	out := []Command{}
	for _, c := range s.waiting[id] {
		if now.Sub(c.CreatedAt) > CommandTTL {
			continue // expired uncollected
		}
		out = append(out, c)
		if s.collected == nil {
			s.collected = make(map[string]collectedCmd)
		}
		s.collected[c.ID] = collectedCmd{host: id, at: now}
	}
	delete(s.waiting, id)
	s.mu.Unlock()
	poll := s.PollSec
	if poll <= 0 {
		poll = defaultPollSec
	}
	writeJSON(w, http.StatusOK, CommandsResponse{PollSec: poll, Commands: out})
}

func (s *MemServer) handleResult(w http.ResponseWriter, r *http.Request, id, cid string) {
	s.mu.Lock()
	col, ok := s.collected[cid]
	s.mu.Unlock()
	if !ok || col.host != id {
		writeError(w, http.StatusNotFound, "not_found", "Unknown command.")
		return
	}
	// The body is at most MaxResultBodyBytes; allow room for the envelope.
	r.Body = http.MaxBytesReader(w, r.Body, MaxResultBodyBytes+1024)
	var res CommandResult
	if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "Result exceeds the size limit.")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "Malformed JSON body.")
		return
	}
	if len(res.Body) > MaxResultBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Result body exceeds the %d-byte limit.", MaxResultBodyBytes))
		return
	}
	if res.Status < 100 || res.Status > 599 {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid status.")
		return
	}
	now := s.now()
	s.mu.Lock()
	if s.results == nil {
		s.results = make(map[string]storedResult)
	}
	s.results[cid] = storedResult{res: res, at: now}
	delete(s.collected, cid)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *MemServer) handlePutPause(w http.ResponseWriter, r *http.Request, now time.Time) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var req struct {
		Paused *bool  `json:"paused"`
		By     string `json:"by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Paused == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Body needs a boolean paused.")
		return
	}
	at := now
	p := CloudPause{Paused: *req.Paused, By: req.By, At: &at}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PauseFile != "" {
		if err := writeFileAtomic(s.PauseFile, p); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Can't save the cloud pause, so it didn't change.")
			return
		}
	}
	s.pause, s.pauseLoaded = p, true
	writeJSON(w, http.StatusOK, p)
}

// loadPauseLocked reads PauseFile once. A missing file is the zero pause.
func (s *MemServer) loadPauseLocked() error {
	if s.pauseLoaded || s.PauseFile == "" {
		return nil
	}
	b, err := os.ReadFile(s.PauseFile)
	if errors.Is(err, fs.ErrNotExist) {
		s.pauseLoaded = true
		return nil
	}
	if err != nil {
		return err
	}
	var p CloudPause
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("%s: %w", s.PauseFile, err)
	}
	s.pause, s.pauseLoaded = p, true
	return nil
}

// writeFileAtomic writes v as JSON to path through a synced temporary file and
// a rename, so a crash leaves the old file or the new one.
func writeFileAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	// Sync before the rename, so a WSL shutdown right after a pause can't leave an empty file.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// authorizeAny accepts either token, as GET /v1/cloud/pause does.
func (s *MemServer) authorizeAny(w http.ResponseWriter, r *http.Request) bool {
	tok, ok := parseBearer(r.Header.Get("Authorization"))
	if ok && (constantEqual(tok, s.HostToken) || constantEqual(tok, s.ClientToken)) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "unauthorized", "Missing or invalid bearer token.")
	return false
}

func (s *MemServer) authorize(w http.ResponseWriter, r *http.Request, required, otherRole string) bool {
	tok, ok := parseBearer(r.Header.Get("Authorization"))
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Missing or invalid bearer token.")
		return false
	}
	if constantEqual(tok, required) {
		return true
	}
	if constantEqual(tok, otherRole) {
		writeError(w, http.StatusForbidden, "forbidden", "Token lacks permission for this endpoint.")
		return false
	}
	writeError(w, http.StatusUnauthorized, "unauthorized", "Missing or invalid bearer token.")
	return false
}

func parseBearer(header string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	tok := strings.TrimSpace(header[len(prefix):])
	return tok, tok != ""
}

func constantEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *MemServer) handlePutState(w http.ResponseWriter, r *http.Request, id string, now time.Time) {
	if !ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid host ID.")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Request body exceeds the %d-byte limit.", MaxBodyBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "Unable to read request body.")
		return
	}

	var req PutStateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Malformed JSON body.")
		return
	}
	if req.ID != id || req.Name == "" || req.SentAt.IsZero() {
		writeError(w, http.StatusBadRequest, "bad_request", "Missing or mismatched host state envelope fields.")
		return
	}

	s.mu.Lock()
	if s.hosts == nil {
		s.hosts = make(map[string]storedHost)
	}
	s.hosts[id] = storedHost{
		record: HostRecord{
			ID:     id,
			Name:   req.Name,
			SeenAt: now,
			State:  req.State,
		},
		seq: req.Seq,
	}
	s.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (s *MemServer) handleHosts(w http.ResponseWriter, now time.Time) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.hosts))
	for id := range s.hosts {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	hosts := make([]HostRecord, 0, len(ids))
	for _, id := range ids {
		rec := s.hosts[id].record
		rec.Stale = now.Sub(rec.SeenAt) > StaleAfter
		hosts = append(hosts, rec)
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, HostsResponse{Now: now, Hosts: hosts})
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, ErrorResponse{Error: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
