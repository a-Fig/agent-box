package boxd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/dash/static"
	"github.com/a-Fig/agent-box/internal/mask"
)

// Server is boxd's HTTP API and page (docs/ui.md, "API"). Wrap it in Owners.
type Server struct {
	W               *Watcher
	Updates         *UpdateChecker
	Page            fs.FS // static.FS, or a folder while working on the page
	ReuseThrowaways bool
	// Controller, when boxd has a fleet controller, holds the pause on cloud launches, the tier
	// list and which hosts are off (cloud.go).
	Controller *controller.Client
	// Notes is where this host's notes are read and written (notes.go).
	Notes HostNotesStore

	lineMu sync.Mutex // held while a connect line is made (connect.go)
}

// Handler routes the API and serves the page.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", zipped(func(w http.ResponseWriter, r *http.Request) {
		// HEAD is box app's reachability probe: answer without building or locking state.
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSON(w, 200, s.state())
	}))
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/jobs", zipped(s.jobs))
	mux.HandleFunc("GET /api/jobs/{key}", s.job)
	mux.HandleFunc("GET /api/jobs/{key}/log", s.log)
	mux.HandleFunc("GET /api/jobs/{key}/files", s.files)
	mux.HandleFunc("GET /api/jobs/{key}/file", s.file)
	mux.HandleFunc("GET /api/jobs/{key}/kept", s.kept)
	mux.HandleFunc("GET /api/jobs/{key}/saved", s.saved)
	mux.HandleFunc("GET /api/jobs/{key}/report", s.report)
	mux.HandleFunc("GET /api/history", zipped(s.history))
	mux.Handle("POST /api/refusals", control(http.HandlerFunc(s.refusal)))
	mux.Handle("POST /api/jobs/ended", control(http.HandlerFunc(s.ended)))
	mux.Handle("POST /api/updates/check", control(http.HandlerFunc(s.checkUpdates)))
	s.queueRoutes(mux)
	s.drainRoutes(mux)
	s.controlRoutes(mux)
	s.cloudRoutes(mux)
	s.notesRoutes(mux)
	s.connectRoutes(mux)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such endpoint")
	})
	page := s.Page
	if page == nil {
		page = static.FS
	}
	mux.Handle("/", static.Handler(page))
	return mux
}

// control guards a POST: it needs ControlHeader, which another site can't
// send without a CORS preflight boxd never grants, and a JSON body.
func control(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(dash.ControlHeader) != "1" {
			writeError(w, http.StatusForbidden, dash.CodeForbidden, "a control needs the "+dash.ControlHeader+" header")
			return
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "the body must be JSON")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, dash.CodeIncus, "no streaming")
		return
	}
	st, ch, cancel := s.subscribe()
	defer cancel()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	if _, err := (dash.Event{Name: dash.EventState, Data: st}).WriteTo(w); err != nil {
		return
	}
	fl.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return // too far behind: the page reconnects and starts over
			}
			if _, err := e.WriteTo(w); err != nil {
				return
			}
			fl.Flush()
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

func (s *Server) jobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := Filter{Repo: q.Get("repo"), Agent: q.Get("agent"), Kind: q.Get("kind"), Machine: q.Get("machine"),
		Result: q.Get("result"), Q: q.Get("q"), Limit: 50}
	if q.Get("box") != "" || q.Get("uid") != "" {
		b, err := dash.ParseBoxQuery(q)
		if err != nil {
			writeError(w, http.StatusBadRequest, dash.CodeBadRequest, err.Error())
			return
		}
		f.Box = b
	}
	for _, p := range []struct {
		name string
		t    *time.Time
	}{{"since", &f.Since}, {"until", &f.Until}} {
		if v := q.Get(p.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeError(w, http.StatusBadRequest, dash.CodeBadRequest, p.name+" must be an RFC 3339 time")
				return
			}
			*p.t = t
		}
	}
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339, v[strings.LastIndex(v, "/")+1:])
		if err != nil {
			writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "before must be a job's key, box/id/startedAt")
			return
		}
		f.Before = &dash.Job{Key: v, StartedAt: t}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "limit must be 1 to 200")
			return
		}
		f.Limit = n
	}
	if f.Result != "" && !slices.Contains(dash.Results, f.Result) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "unknown result")
		return
	}
	writeJSON(w, 200, s.W.Hist.Finished(f))
}

// job answers one job, running or from history, for a page that let it go.
func (s *Server) job(w http.ResponseWriter, r *http.Request) {
	j, ok := s.W.Job(r.PathValue("key"))
	if !ok {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return
	}
	writeJSON(w, 200, j)
}

func (s *Server) log(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var offset int64
	if v := q.Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64-dash.MaxLogChunk {
			writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "offset must be a byte count")
			return
		}
		offset = n
	}
	j, ok := s.W.Job(r.PathValue("key"))
	if !ok {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return
	}
	if q.Get("stopped") == "1" {
		limit := int64(dash.MaxLogChunk)
		if v := q.Get("limit"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 1 || n > dash.MaxLogChunk {
				writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "limit must be a positive byte count within the log page limit")
				return
			}
			limit = n
		}
		s.stoppedLog(w, r, j, offset, limit, true)
		return
	}
	b, ok := s.W.Box(j.Box)
	if !ok || !ranOn(j, b) {
		if chunk, err := s.W.Logs.Read(j, offset, dash.MaxLogChunk, false); err == nil {
			writeJSON(w, http.StatusOK, chunk)
			return
		}
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the job's box is gone")
		return
	}
	switch b.State {
	case dash.BoxFrozen:
		writeJSON(w, 200, dash.LogChunk{Offset: offset, Data: "", Paused: true})
		return
	case dash.BoxStopped:
		s.stoppedLog(w, r, j, offset, dash.MaxLogChunk, false)
		return
	case dash.BoxRunning:
	default:
		if chunk, err := s.W.Logs.Read(j, offset, dash.MaxLogChunk, false); err == nil {
			writeJSON(w, http.StatusOK, chunk)
			return
		}
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the job's box is "+b.State)
		return
	}
	chunk, err := readLog(r.Context(), s.W.Incus, j, offset)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the job's log is gone")
	case err != nil:
		writeError(w, http.StatusBadGateway, dash.CodeIncus, "reading the log: "+err.Error())
	default:
		writeJSON(w, 200, chunk)
	}
}

func (s *Server) stoppedLog(w http.ResponseWriter, r *http.Request, j dash.Job, offset, limit int64, raw bool) {
	chunk, err := readStoppedLog(r.Context(), s.W.Incus, j, offset, limit, raw)
	if errors.Is(err, fs.ErrNotExist) && (j.State == dash.JobDone || j.State == dash.JobLost) {
		chunk, err = s.W.Logs.Read(j, offset, limit, raw) // the box is gone or reused: the copy boxd kept
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the stopped job's log is unavailable")
	case err != nil:
		writeError(w, http.StatusBadGateway, dash.CodeIncus, "reading the stopped job's log: "+err.Error())
	default:
		writeJSON(w, http.StatusOK, chunk)
	}
}

func readStoppedLog(ctx context.Context, inc Incus, j dash.Job, offset, limit int64, raw bool) (dash.LogChunk, error) {
	job := j.Box + "." + j.ID
	if (j.State != dash.JobDone && j.State != dash.JobLost) || j.BoxUID == "" || !validJob.MatchString(job) {
		return dash.LogChunk{}, fs.ErrNotExist
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	if err := checkStoppedJob(ctx, inc, j); err != nil {
		return dash.LogChunk{}, err
	}
	data, size, err := inc.FileRange(ctx, j.Box, jobDir+"/"+job+".log", offset, limit)
	if err != nil {
		return dash.LogChunk{}, err
	}
	// The file endpoint names the box by name. Discard the bytes if it was
	// replaced or started between the identity check and the read.
	if err := checkStoppedJob(ctx, inc, j); err != nil {
		return dash.LogChunk{}, err
	}
	return logPage(data, offset, size, raw), nil
}

// logPage is a page of a log that was size bytes when read: data, from offset, cut at a character's
// start unless raw. It is marked stopped, which readLog undoes for a running box's.
func logPage(data []byte, offset, size int64, raw bool) dash.LogChunk {
	if !raw && offset+int64(len(data)) < size {
		// A character cut by the chunk's end comes whole in the next one. At
		// the log's end nothing more follows, so the bytes are kept: dropping
		// them would never reach eof.
		if cut := cutUTF8(data); len(cut) > 0 {
			data = cut
		}
	}
	next := offset + int64(len(data))
	chunk := dash.LogChunk{Offset: next, Data: strings.ToValidUTF8(string(data), "�"), EOF: next >= size, Stopped: true, LogBytes: size}
	if raw && !utf8.Valid(data) {
		chunk.DataBase64 = base64.StdEncoding.EncodeToString(data)
	}
	return chunk
}

func checkStoppedJob(ctx context.Context, inc Incus, j dash.Job) error {
	instances, err := inc.Instances(ctx)
	if err != nil {
		return err
	}
	for _, in := range instances {
		if in.Status == "Stopped" && ranOnInstance(j, in) {
			return nil
		}
	}
	return fs.ErrNotExist
}

// readLog reads at most MaxLogChunk bytes of a job's log from offset, cut
// at a character's start.
func readLog(ctx context.Context, inc Incus, j dash.Job, offset int64) (dash.LogChunk, error) {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	data, size, err := inc.FileRange(ctx, j.Box, jobDir+"/"+j.Box+"."+j.ID+".log", offset, dash.MaxLogChunk)
	if err != nil {
		return dash.LogChunk{}, err
	}
	chunk := logPage(data, offset, size, false)
	chunk.Stopped, chunk.LogBytes = false, 0
	return chunk, nil
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = dash.RangeDay
	}
	if !slices.Contains(dash.Ranges, rng) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "range is day, week or month")
		return
	}
	writeJSON(w, 200, s.W.Hist.Range(rng, s.W.Live()))
}

// refusal records a run box turned away (docs/ui.md, "Refusals").
func (s *Server) refusal(w http.ResponseWriter, r *http.Request) {
	var b dash.RefusalBody
	if !decode(w, r, &b) {
		return
	}
	if !slices.Contains(dash.Refusals, b.Why) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "why is one of "+strings.Join(dash.Refusals, ", "))
		return
	}
	b.Reason, b.Size, b.Repo, b.Agent = clip(b.Reason, 300), clip(b.Size, 16), mask.Mask(clip(b.Repo, 300)), clip(b.Agent, 100)
	s.W.record(record{Type: recRefusal, Refusal: &b})
	w.WriteHeader(http.StatusNoContent)
}

// ended records how a job ended, from box (dash.JobEndedBody).
func (s *Server) ended(w http.ResponseWriter, r *http.Request) {
	var b dash.JobEndedBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Box == "" || b.ID == "" {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "the body is {box, id, exit, endedAt, tail}")
		return
	}
	if !s.W.EndJob(r.Context(), b) {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no running job "+b.Box+"."+b.ID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// clip cuts s to n characters.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
