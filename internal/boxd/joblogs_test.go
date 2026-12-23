package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// keptLogSetup is a stopped box w that ran job, and that job as boxd recorded it.
func keptLogSetup(t *testing.T, log string) (*fakeIncus, *Watcher, dash.Job) {
	t.Helper()
	const job = "w.20261124-180100-ab12"
	c := &clock{t: t0.Add(time.Minute)}
	in := inst("w", "Stopped", "small", t0)
	in.Config["volatile.uuid"] = "original"
	f := &fakeIncus{
		ins:  []Instance{in},
		cfg:  map[string]string{"user.agent-box.mode": "full"},
		jobs: map[string][]fakeJob{"w": {{name: job, state: "done", exit: "1", log: log, meta: metaJSON}}},
	}
	w := newWatcher(t, t.TempDir(), f, c)
	w.Logs = &LogKeeper{Dir: t.TempDir(), Now: c.now}
	started, ended, exit := c.now(), c.now().Add(time.Second), 1
	j := dash.Job{Box: "w", ID: "20261124-180100-ab12", Machine: "pc", BoxUID: "original", State: dash.JobDone,
		StartedAt: started, EndedAt: &ended, Exit: &exit}
	j.Key = dash.JobKey(j.Box, j.ID, j.StartedAt)
	if err := w.Hist.Record(record{Type: recJobEnd, At: ended, Job: &j}); err != nil {
		t.Fatal(err)
	}
	return f, w, j
}

func TestKeptLogPagesAfterTheBoxIsReclaimed(t *testing.T) {
	log := "aé\xff" + strings.Repeat("long test output\n", 6000)
	f, w, j := keptLogSetup(t, log)
	if err := w.Logs.Keep(context.Background(), f, j); err != nil {
		t.Fatal(err)
	}
	// The box is reclaimed, and a new one takes its name with another job.
	f.set(func() {
		f.ins[0].Config["volatile.uuid"] = "replacement"
		f.jobs["w"] = []fakeJob{{name: "w.20261124-190000-cd34", state: "done", exit: "0", log: "the new job's output", meta: metaJSON}}
	})
	w.Poll(context.Background())
	h := (&Server{W: w}).Handler()
	get := func(query string) dash.LogChunk {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/"+url.PathEscape(j.Key)+"/log"+query, nil))
		var chunk dash.LogChunk
		if err := json.Unmarshal(rec.Body.Bytes(), &chunk); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		return chunk
	}
	var rebuilt strings.Builder
	for offset := int64(0); ; {
		chunk := get(fmt.Sprintf("?stopped=1&offset=%d&limit=%d", offset, dash.MaxLogChunk))
		if !chunk.Stopped || chunk.LogBytes != int64(len(log)) {
			t.Fatalf("page after %d = %+v", offset, chunk)
		}
		rebuilt.WriteString(chunk.Data)
		offset = chunk.Offset
		if chunk.EOF {
			break
		}
	}
	if !strings.HasSuffix(rebuilt.String(), strings.Repeat("long test output\n", 6000)) || strings.Contains(rebuilt.String(), "new job") {
		t.Fatal("the kept pages aren't the old job's log")
	}
	if page := get(""); page.Offset == 0 || strings.Contains(page.Data, "new job") {
		t.Fatalf("dashboard page = %+v", page)
	}
}

func TestKeepLogRefusesAReplacedBox(t *testing.T) {
	f, w, j := keptLogSetup(t, "output")
	f.set(func() { f.ins[0].Config["volatile.uuid"] = "replacement" })
	if err := w.Logs.Keep(context.Background(), f, j); err != fs.ErrNotExist {
		t.Fatalf("keep on a replaced box: %v", err)
	}
	if _, err := w.Logs.Read(j, 0, 64, false); err != fs.ErrNotExist {
		t.Fatalf("read: %v", err)
	}
}

func TestKeptLogKeepsTheEndOfALongLog(t *testing.T) {
	log := strings.Repeat("x", keptLogMax) + "the end\n"
	f, w, j := keptLogSetup(t, log)
	if err := w.Logs.Keep(context.Background(), f, j); err != nil {
		t.Fatal(err)
	}
	chunk, err := w.Logs.Read(j, 0, 64, false) // before the kept part: from where it starts
	if err != nil || chunk.LogBytes != int64(len(log)) || chunk.Offset != 8+64 {
		t.Fatalf("first page %+v, %v", chunk, err)
	}
	past, err := w.Logs.Read(j, int64(len(log))+5, 64, false)
	if err != nil || past.Offset != int64(len(log))+5 || !past.EOF || past.Data != "" {
		t.Fatalf("past the end %+v, %v", past, err)
	}
	end, err := w.Logs.Read(j, int64(len(log))-8, 64, false)
	if err != nil || end.Data != "the end\n" || !end.EOF {
		t.Fatalf("last page %+v, %v", end, err)
	}
}

func TestKeptLogsPrune(t *testing.T) {
	dir := t.TempDir()
	now := t0.Add(30 * 24 * time.Hour)
	k := &LogKeeper{Dir: dir, Now: func() time.Time { return now }}
	put := func(name string, size int, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil || os.Truncate(p, int64(size)) != nil { // sparse
			t.Fatal(err)
		}
		os.Chtimes(p, now.Add(-age), now.Add(-age))
	}
	put("old.20261101-000000-aaaa@0.log", 10, keptLogsFor+time.Hour)       // expired
	put("big.20261120-000000-bbbb@0.fail.log", keptLogsMax/2, 3*time.Hour) // failed, oldest
	put("pass.20261121-000000-cccc@0.log", keptLogsMax/2, 2*time.Hour)     // passing
	put("new.20261122-000000-dddd@0.log", 10, time.Hour)
	k.mu.Lock()
	k.prune()
	k.mu.Unlock()
	left, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	var names []string
	for _, p := range left {
		names = append(names, filepath.Base(p))
	}
	// Over the cap, the passing log goes before the older failed one.
	if got := strings.Join(names, " "); got != "big.20261120-000000-bbbb@0.fail.log new.20261122-000000-dddd@0.log" {
		t.Fatalf("left %s", got)
	}
}

func TestEvictionWaitsForALogCopy(t *testing.T) {
	k := &LogKeeper{Dir: t.TempDir(), Now: time.Now}
	done, second := k.begin("w"), k.begin("w") // two jobs that ended one after the other
	second()
	waited := make(chan struct{})
	go func() { k.Wait(context.Background(), "w"); close(waited) }()
	select {
	case <-waited:
		t.Fatal("Wait returned during the copy")
	case <-time.After(20 * time.Millisecond):
	}
	done()
	<-waited
	k.Wait(context.Background(), "other") // nothing copying: returns at once
}
