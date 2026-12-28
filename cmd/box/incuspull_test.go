package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTree serves files as Incus's files API does.
type fakeTree struct {
	f     *fakeIncusAPI
	files map[string][]byte // by path; a directory's is nil
	odd   map[string]string // "symlink", "pipe", or "gone" for one deleted since the listing
	busy  int               // how many HEADs to answer as Incus does for a box that is stopping
	mod   time.Time
	// before runs ahead of each GET of a file, the nth of it, and says whether it has answered.
	before func(w http.ResponseWriter, r *http.Request, path string, nth int) bool

	mu   sync.Mutex
	hung []string // the pipes it was made to read
	gets map[string]int
}

func (s *fakeTree) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	s.mu.Lock()
	busy := r.Method == "HEAD" && s.busy > 0
	if busy {
		s.busy--
	}
	s.mu.Unlock()
	if busy {
		w.WriteHeader(500)
		return
	}
	b, ok := s.files[p]
	kind := "file"
	if ok && b == nil {
		kind = "directory"
	}
	switch s.odd[p] {
	case "symlink":
		ok, kind, b = true, "symlink", []byte("/work/elsewhere")
	case "pipe":
		if r.Method == "GET" {
			s.mu.Lock()
			s.hung = append(s.hung, p)
			s.mu.Unlock()
			<-r.Context().Done()
			return
		}
		ok, b = true, []byte{}
	}
	if !ok {
		s.f.answer(w, 404, nil, "Not Found")
		return
	}
	w.Header().Set("X-Incus-Type", kind)
	w.Header().Set("X-Incus-Mode", "0755")
	switch {
	case kind == "symlink":
		w.Write(b)
	case kind == "directory":
		names := []string{}
		for _, q := range slices.Concat(slices.Collect(maps.Keys(s.files)), slices.Collect(maps.Keys(s.odd))) {
			if path.Dir(q) == p {
				names = append(names, path.Base(q))
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"metadata": names})
	default:
		s.mu.Lock()
		if r.Method == "GET" {
			s.gets[p]++
		}
		nth := s.gets[p]
		s.mu.Unlock()
		if s.before == nil || r.Method != "GET" || !s.before(w, r, p, nth) {
			http.ServeContent(w, r, "", s.mod, bytes.NewReader(b))
		}
	}
}

func pullRunner(t *testing.T, files map[string][]byte) (*incusRunner, *fakeTree) {
	waits, stall := pullWaits, pullStall
	pullWaits, pullStall = []time.Duration{time.Millisecond, time.Millisecond}, 500*time.Millisecond
	t.Cleanup(func() { pullWaits, pullStall = waits, stall })
	r, f, _ := apiRunner(t)
	s := &fakeTree{f: f, files: files, odd: map[string]string{}, mod: time.Now().Add(-time.Hour), gets: map[string]int{}}
	f.pulled = s.serve
	return r, s
}

func pullOf(t *testing.T, r Runner, from string) (local string, res Result) {
	t.Helper()
	local = t.TempDir()
	res, err := r.Run(context.Background(), incusArgs("file", "pull", "-r", "pc:b1"+from, local))
	if err != nil {
		t.Fatal(err)
	}
	return local, res
}

func TestPullTree(t *testing.T) {
	files := map[string][]byte{"/work/r/out": nil, "/work/r/out/sub": nil, "/work/r/out/empty": nil, "/work/r/out/zero": {},
		"/work/r/out/sub/a b%.txt": []byte("a"), "/work/r/out2": []byte("not this")}
	for i := range 40 {
		files["/work/r/out/f"+strings.Repeat("x", i)] = []byte(strings.Repeat("line\n", i))
	}
	r, s := pullRunner(t, files)
	s.odd = map[string]string{"/work/r/out/link": "symlink", "/work/r/out/sub/pipe": "pipe"}
	s.busy = 2
	local, res := pullOf(t, r, "/work/r/out")
	if res.Code != 0 || res.Stderr != "box: warning: dropped links: out/link\n" {
		t.Fatalf("pull: %+v", res)
	}
	got := map[string][]byte{}
	filepath.WalkDir(local, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if rel, _ := filepath.Rel(local, p); rel != "." {
			var b []byte
			if !d.IsDir() {
				b, _ = os.ReadFile(p)
			}
			got["/work/r/"+filepath.ToSlash(rel)] = b
		}
		return nil
	})
	delete(files, "/work/r/out2")
	files["/work/r/out/sub/pipe"] = nil // it comes as an empty file
	if len(s.hung) > 0 {
		t.Errorf("read the pipes %q, which jams their box", s.hung)
	}
	if !maps.EqualFunc(got, files, bytes.Equal) {
		t.Errorf("pulled %d entries, want %d: %q", len(got), len(files), slices.Sorted(maps.Keys(got)))
	}
}

// A file whose connection drops goes on from the byte it reached (#878).
func TestPullTreeResumes(t *testing.T) {
	big := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(big)
	r, s := pullRunner(t, map[string][]byte{"/tmp/big": big})
	var ranges []string
	s.before = func(w http.ResponseWriter, r *http.Request, _ string, nth int) bool {
		ranges = append(ranges, r.Header.Get("Range"))
		switch nth {
		case 1, 2: // a part of it, then the connection goes
			w.Header().Set("Content-Length", "3145728")
			from := 0
			if nth == 2 {
				from = 1 << 20
				w.Header().Set("Content-Length", "2097152")
				w.WriteHeader(http.StatusPartialContent)
			}
			w.Write(big[from : from+1<<20])
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond) // so that it arrives first
			panic(http.ErrAbortHandler)
		case 3: // the box is stopping
			s.f.answer(w, 500, nil, "Invalid PID -1")
			return true
		}
		return false
	}
	local := t.TempDir()
	c := incusArgs("file", "pull", "-r", "pc:b1/tmp/big", local)
	var last int64
	drops := 0
	c.Progress = func(got, total int64, dropped error) {
		if got < last || total != int64(len(big)) {
			t.Errorf("progress went from %d to %d of %d", last, got, total)
		}
		last = got
		if dropped != nil {
			drops++
		}
	}
	res, err := r.Run(context.Background(), c)
	if err != nil || res.Code != 0 {
		t.Fatalf("pull: %+v, %v", res, err)
	}
	if b, _ := os.ReadFile(filepath.Join(local, "big")); !bytes.Equal(b, big) {
		t.Errorf("pulled %d bytes that differ, want %d", len(b), len(big))
	}
	if want := []string{"", "bytes=1048576-", "bytes=2097152-", "bytes=2097152-"}; !slices.Equal(ranges, want) {
		t.Errorf("asked for %q, want %q", ranges, want)
	}
	if drops != 3 || last != int64(len(big)) {
		t.Errorf("told of %d drops and %d bytes, want 3 and %d", drops, last, len(big))
	}
}

// A file that changed while its connection was down comes whole, not half of each.
func TestPullTreeChangedFileStartsOver(t *testing.T) {
	r, s := pullRunner(t, map[string][]byte{"/tmp/log": []byte("the first text")})
	s.before = func(w http.ResponseWriter, _ *http.Request, _ string, nth int) bool {
		if nth > 1 {
			return false
		}
		w.Header().Set("Last-Modified", s.mod.UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", "14")
		w.Write([]byte("the first"))
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		s.files["/tmp/log"], s.mod = []byte("second"), s.mod.Add(time.Minute)
		panic(http.ErrAbortHandler)
	}
	local, res := pullOf(t, r, "/tmp/log")
	if b, _ := os.ReadFile(filepath.Join(local, "log")); res.Code != 0 || string(b) != "second" {
		t.Errorf("pulled %q, %+v", b, res)
	}
}

func TestPullTreeErrors(t *testing.T) {
	r, s := pullRunner(t, map[string][]byte{"/tmp/d": nil, "/tmp/d/x": []byte("x"), "/tmp/bad": nil, "/tmp/bad/..": []byte("x"), "/tmp/less": nil})
	s.odd["/tmp/less/file"] = "gone"
	s.odd["/tmp/link"] = "symlink"
	s.before = func(w http.ResponseWriter, _ *http.Request, _ string, _ int) bool { panic(http.ErrAbortHandler) }
	for from, want := range map[string]string{
		"/tmp/none": "Error: file does not exist\n",
		"/tmp/link": "Error: it is a link to /work/elsewhere; pull that path\n",
		"/tmp/less": "Error: /tmp/less/file was deleted during the pull\n",
		"/tmp/bad":  `Error: can't use "/tmp/bad/.." as a local file name` + "\n",
		"/tmp/d":    "Error: " + keptDropping + ": ",
	} {
		if _, res := pullOf(t, r, from); res.Code != 1 || !strings.HasPrefix(res.Stderr, want) {
			t.Errorf("%s: %+v, want %q", from, res, want)
		}
	}
	if n := s.gets["/tmp/d/x"]; n < 1+len(pullWaits) { // Go's client retries some by itself
		t.Errorf("tried %d times, want at least %d", n, 1+len(pullWaits))
	}
	res, err := r.Run(context.Background(), incusArgs("file", "pull", "-r", "pc:gone/tmp/x", t.TempDir()))
	if err != nil || res.Code != 1 || !isGone(errors.New(res.Stderr)) {
		t.Errorf("a box that is gone: %+v, %v", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Run(ctx, incusArgs("file", "pull", "-r", "pc:b1/tmp/d", t.TempDir())); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled pull: %v", err)
	}
}

func TestPullText(t *testing.T) {
	for want, got := range map[string]string{
		"pulling app.zip: 4.0 of 12.0 MB, 400 KB/s, 20s left": pullText("app.zip", 4e6, 12e6, 10*time.Second),
		"pulling out: 4.0 MB, 400 KB/s":                       pullText("out", 4e6, 0, 10*time.Second),
		"pulling app.zip: 0.0 of 12.0 MB, 0 KB/s":             pullText("app.zip", 0, 12e6, time.Second),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
