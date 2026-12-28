package main

// A pull over HTTPS (#878). The incus command's SFTP session waits a round trip for each 32 KB and
// several for each file: over a line of 540 KB/s with round trips of 150 to 200 ms it copied
// 170 KB/s, and 56 files of 5 KB in 40 seconds (2026-12-27). Asking for 16 files at a time fills
// the line, from a running, frozen or stopped box. A file whose connection drops goes on from the
// byte it reached.
//
// Each file is asked about before it is read. Incus opens what it reads, and opening a pipe waits
// for a writer: the read never ends, and Incus then can't delete the box, which keeps its place on
// the host until someone opens the pipe's other end there (2026-12-27). Incus calls a pipe an empty
// file, so nothing empty is read: a pipe comes as an empty file.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pullConns is how many files a pull asks for at a time, and how many idle connections are kept.
const pullConns = 16

// keptDropping is what a pull says once pullWaits have run out.
const keptDropping = "the connection kept dropping"

var (
	// pullStall is how long a file may go without a byte before its connection counts as dropped.
	pullStall = 30 * time.Second
	// pullWaits are the waits before each new try of a file, from its last progress.
	pullWaits = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}
)

// treePull copies one file or directory out of an instance.
type treePull struct {
	h      *incusHost
	files  string // the API's path up to the file's
	root   string // what is pulled
	slots  chan struct{}
	wg     sync.WaitGroup
	cancel context.CancelCauseFunc
	tell   func(got, total int64, dropped error) // Cmd.Progress, or nil

	mu         sync.Mutex
	got, total int64
	left       []string // links, which aren't copied
}

// pullTree copies root, a file or directory of an instance, into the directory local.
func pullTree(files, root, local string, tell func(got, total int64, dropped error)) incusFunc {
	return func(ctx context.Context, h *incusHost, _, stderr io.Writer) (int, error) {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		p := &treePull{h: h, files: files, root: root, slots: make(chan struct{}, pullConns), cancel: cancel, tell: tell}
		p.wg.Go(func() { p.entry(ctx, root, filepath.Join(local, path.Base(root))) })
		p.wg.Wait()
		if err := context.Cause(ctx); err != nil {
			return 0, err
		}
		if len(p.left) > 0 {
			slices.Sort(p.left)
			fmt.Fprintln(stderr, "box: warning: dropped links: "+strings.Join(p.left, " "))
		}
		return 0, nil
	}
}

// entry copies from to the local path to, and what it holds when it is a directory. The first
// error ends the whole pull.
func (p *treePull) entry(ctx context.Context, from, to string) {
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	names, err := p.get(ctx, from, to)
	<-p.slots
	if err != nil {
		p.cancel(err)
		return
	}
	for _, name := range names {
		if !localPullName(name) {
			p.cancel(fmt.Errorf("can't use %q as a local file name", from+"/"+name))
			return
		}
		p.wg.Go(func() { p.entry(ctx, from+"/"+name, filepath.Join(to, name)) })
	}
}

// get copies from until it is whole, over as many connections as that takes, and returns the names
// in it when it is a directory.
func (p *treePull) get(ctx context.Context, from, to string) ([]string, error) {
	f := &pulledFile{p: p, path: to}
	defer f.close()
	for try := 0; ; try++ {
		before := f.n
		names, err := p.try(ctx, from, f)
		var refused *apiError
		switch {
		case err == nil:
			return names, f.close()
		case ctx.Err() != nil || f.err != nil:
			return nil, err
		case errors.As(err, &refused) && refused.status == http.StatusNotFound && !isGoneAPI(err):
			if from == p.root {
				return nil, errors.New("file does not exist") // as the incus command says it (noFile)
			}
			return nil, fmt.Errorf("%s was deleted during the pull", from)
		case errors.As(err, &refused) && refused.status < 500: // a box that is stopping answers 500
			return nil, err
		}
		if f.n > before {
			try = 0
		}
		if try >= len(pullWaits) {
			if refused != nil { // the connection is fine
				return nil, err
			}
			return nil, fmt.Errorf("%s: %w", keptDropping, err)
		}
		p.note(0, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pullWaits[try]):
		}
	}
}

var errStalled = errors.New("no data came")

// try asks for from once, for what f doesn't have yet.
func (p *treePull) try(ctx context.Context, from string, f *pulledFile) (names []string, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	f.stall = time.AfterFunc(pullStall, func() { cancel(errStalled) })
	defer f.stall.Stop()
	defer func() {
		if err != nil && context.Cause(ctx) == errStalled {
			err = fmt.Errorf("%w for %v", errStalled, pullStall)
		}
	}()
	if f.f == nil {
		resp, err := p.ask(ctx, "HEAD", from, f)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
		switch { // the GET tells why for a 404, which this has no body to
		case resp.StatusCode >= 500:
			return nil, &apiError{resp.StatusCode, "incus answered " + resp.Status}
		case resp.StatusCode == http.StatusOK && resp.Header.Get("X-Incus-Type") == "file" && resp.ContentLength == 0:
			return nil, f.start(resp.Header)
		}
	}
	resp, err := p.ask(ctx, "GET", from, f)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	kind := resp.Header.Get("X-Incus-Type")
	switch {
	case resp.StatusCode == http.StatusPartialContent && f.n > 0:
	case resp.StatusCode != http.StatusOK:
		if _, _, err = envelope(resp); err == nil {
			err = fmt.Errorf("incus answered %s", resp.Status)
		}
		return nil, err
	case kind == "directory":
		b, _, err := envelope(resp)
		if err == nil {
			err = json.Unmarshal(b, &names)
		}
		if err == nil {
			f.err = os.MkdirAll(f.path, 0o755)
			err = f.err
		}
		return names, err
	case kind != "file":
		if from == p.root {
			to, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			f.err = fmt.Errorf("it is a link to %s; pull that path", strings.TrimSpace(string(to)))
			return nil, f.err
		}
		p.leave(from)
		return nil, nil
	default:
		if err := f.start(resp.Header); err != nil {
			return nil, err
		}
		if from == p.root {
			p.mu.Lock()
			p.total = max(resp.ContentLength, 0)
			p.mu.Unlock()
		}
	}
	_, err = io.Copy(f, resp.Body)
	return nil, err
}

// ask makes one request for from, for what f doesn't have yet.
func (p *treePull) ask(ctx context.Context, method, from string, f *pulledFile) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.h.addr+p.files+url.QueryEscape(from), nil)
	if err != nil {
		return nil, err
	}
	if f.n > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", f.n))
		if f.modified != "" { // a file that has changed comes whole
			req.Header.Set("If-Range", f.modified)
		}
	}
	return p.h.client.Do(req)
}

// leave notes a link, by its path from what is pulled.
func (p *treePull) leave(from string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.left = append(p.left, strings.TrimPrefix(from, strings.TrimSuffix(path.Dir(p.root), "/")+"/"))
}

// note tells of n more bytes, or of a connection that dropped.
func (p *treePull) note(n int64, dropped error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got += n
	if p.tell != nil {
		p.tell(p.got, p.total, dropped)
	}
}

// pulledFile is the local copy of one file.
type pulledFile struct {
	p        *treePull
	path     string
	f        *os.File
	n        int64  // bytes written
	modified string // the box's file's Last-Modified
	err      error  // of this side, which no new connection helps
	stall    *time.Timer
}

// start makes the file, or empties it when what it began to copy has changed.
func (f *pulledFile) start(h http.Header) error {
	f.modified = h.Get("Last-Modified")
	if f.f == nil {
		mode, _ := strconv.ParseUint(h.Get("X-Incus-Mode"), 8, 32)
		f.f, f.err = os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(mode)&0o777|0o600)
		if errors.Is(f.err, os.ErrExist) { // the directory is new, so this pull made it
			f.err = fmt.Errorf("two files are called %s but for upper and lower case, which this computer can't keep apart", filepath.Base(f.path))
		}
		return f.err
	}
	if f.err = f.f.Truncate(0); f.err == nil {
		_, f.err = f.f.Seek(0, io.SeekStart)
	}
	f.p.note(-f.n, nil)
	f.n = 0
	return f.err
}

func (f *pulledFile) Write(b []byte) (int, error) {
	f.stall.Reset(pullStall)
	n, err := f.f.Write(b)
	f.n += int64(n)
	f.err = err
	f.p.note(int64(n), nil)
	return n, err
}

func (f *pulledFile) close() error {
	if f.f == nil {
		return nil
	}
	err := f.f.Close()
	f.f = nil
	return err
}
