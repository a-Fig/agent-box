package boxd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/a-Fig/agent-box/internal/dash"
)

// A job's files on the page (#461): what box pull reaches, from a browser. boxd lists a folder of
// the job's checkout, or gives one file of it as a download, while the job's box runs. Like box
// pull, it refuses once a later job replaced the checkout (#197), so the page never shows another
// job's files as this one's.
//
// The listing and the checks run in the box (filesScript); the file itself comes from Incus's
// files API, streamed, so a large file costs boxd no memory.

// filesScript checks that job $1 still owns its checkout, then describes $2, a clean path inside
// it ("" for the checkout itself), under the work root $3. Exit 3: no such job; 4: a later job
// replaced the checkout (stderr names it); 5: the job names no checkout; 6: nothing at the path,
// or the path leads out of the checkout; 7: the checkout is another job's still, one that hasn't
// ended (this job is queued behind it, or the other is a reuse not yet started; stderr names it).
// A link is followed only while it stays inside the checkout: a job could plant ln -s / and
// otherwise reach every file in the box, other repos' checkouts and jobs included.
// For a folder it prints "d" and then up to dash.MaxFileEntries+1 entries, each as
// type<TAB>size<TAB>name<NUL> (find's %y: d, f, l, ...). For a file it prints
// "f<TAB>size<TAB>real path", the path Incus reads it from.
const filesScript = `# files
j=$1; rel=$2; w=$3
test -f "$w/.box/$j.log" || { echo "no job $j" >&2; exit 3; }
r=$(cat "$w/.box/$j.repo" 2>/dev/null)
case "$r" in ''|*/*|.*) echo "job $j names no checkout" >&2; exit 5;; esac
cur=$(cat "$w/.box/$r.checkout" 2>/dev/null)
if [ -n "$cur" ] && [ "$cur" != "$j" ]; then
  echo "$cur" >&2
  if [ -f "$w/.box/$j.exit" ] || [ -f "$w/.box/$cur.exit" ]; then exit 4; fi
  exit 7
fi
base=$(realpath -e -- "$w/$r" 2>/dev/null) || { echo "job $j names no checkout" >&2; exit 5; }
t=$(realpath -e -- "$w/$r${rel:+/$rel}" 2>/dev/null) || { echo "nothing at $rel" >&2; exit 6; }
case "$t/" in "$base"/*) ;; *) echo "$rel leads out of the checkout" >&2; exit 6;; esac
if [ -d "$t" ]; then
  printf 'd\n'
  find "$t/" -mindepth 1 -maxdepth 1 -printf '%y\t%s\t%f\0' 2>/dev/null | head -zn ` + "MAXPLUS1" + `
elif [ -f "$t" ]; then
  printf 'f\t%s\t%s\n' "$(stat -c %s "$t")" "$t"
else
  echo "nothing at $rel" >&2; exit 6
fi
`

var filesScriptText = strings.Replace(filesScript, "MAXPLUS1", strconv.Itoa(dash.MaxFileEntries+1), 1)

// cleanRel is a path inside the checkout as the page gives it: relative, with no way out of the
// checkout. "" is the checkout itself.
func cleanRel(p string) (string, error) {
	if strings.ContainsAny(p, "\x00\n") {
		return "", errors.New("a path can't hold a newline")
	}
	c := strings.TrimPrefix(path.Clean("/"+p), "/")
	return c, nil
}

// jobFiles runs filesScript for the job at key, answering the request itself when it can't.
func (s *Server) jobFiles(w http.ResponseWriter, r *http.Request) (j dash.Job, rel string, out []byte, ok bool) {
	j, found := s.W.Job(r.PathValue("key"))
	if !found {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return j, "", nil, false
	}
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, err.Error())
		return j, "", nil, false
	}
	b, found := s.W.Box(j.Box)
	if !found || !ranOn(j, b) {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the job's box is gone, and its files with it")
		return j, "", nil, false
	}
	switch b.State {
	case dash.BoxRunning:
	case dash.BoxFrozen:
		writeError(w, http.StatusConflict, dash.CodeFrozen, "the box is paused for My PC; its files show again when it runs")
		return j, "", nil, false
	default:
		writeError(w, http.StatusConflict, dash.CodeBoxDown, "the box is "+b.State+"; its files show when it runs again")
		return j, "", nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	out, err = s.W.Incus.Exec(ctx, j.Box, filesScriptText, j.Box+"."+j.ID, rel, workRoot)
	var ee *ExitError
	switch {
	case errors.As(err, &ee) && ee.Code == 4:
		by := strings.TrimSpace(ee.Stderr)
		writeError(w, http.StatusConflict, dash.CodeReplaced, "a later job, "+by+", replaced this job's checkout, so its files are gone")
	case errors.As(err, &ee) && ee.Code == 7:
		by := strings.TrimSpace(ee.Stderr)
		writeError(w, http.StatusConflict, dash.CodeInUse, "the checkout is job "+by+"'s until it ends; this job's files show once it has the checkout")
	case errors.As(err, &ee) && (ee.Code == 3 || ee.Code == 5):
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "the job's checkout is gone")
	case errors.As(err, &ee) && ee.Code == 6:
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "nothing at "+rel)
	case err != nil:
		writeError(w, http.StatusBadGateway, dash.CodeIncus, "reading the box: "+err.Error())
	default:
		return j, rel, out, true
	}
	return j, rel, nil, false
}

// files is GET /api/jobs/{key}/files?path=: a folder of the job's checkout.
func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	_, rel, out, ok := s.jobFiles(w, r)
	if !ok {
		return
	}
	list, err := parseFiles(rel, out)
	if err != nil {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func parseFiles(rel string, out []byte) (dash.FileList, error) {
	list := dash.FileList{Path: rel, Entries: []dash.FileEntry{}}
	body, ok := bytes.CutPrefix(out, []byte("d\n"))
	if !ok {
		return list, errors.New(rel + " is a file, not a folder")
	}
	for rec := range bytes.SplitSeq(body, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		parts := strings.SplitN(string(rec), "\t", 3)
		if len(parts) != 3 || parts[2] == "" {
			continue
		}
		if len(list.Entries) == dash.MaxFileEntries {
			list.More = true
			break
		}
		e := dash.FileEntry{Name: parts[2], Type: "other"}
		switch parts[0] {
		case "d":
			e.Type = "dir"
		case "f":
			e.Type = "file"
			e.Size, _ = strconv.ParseInt(parts[1], 10, 64)
		case "l":
			e.Type = "link"
		}
		list.Entries = append(list.Entries, e)
	}
	return list, nil
}

// file is GET /api/jobs/{key}/file?path=: one file of the job's checkout, as a download.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	j, rel, out, ok := s.jobFiles(w, r)
	if !ok {
		return
	}
	kind, rest, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\t")
	size, real, _ := strings.Cut(rest, "\t")
	n, err := strconv.ParseInt(size, 10, 64)
	if kind != "f" || err != nil || !strings.HasPrefix(real, "/") {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, rel+" is a folder, not a file")
		return
	}
	body, err := s.W.Incus.FileStream(r.Context(), j.Box, real)
	if errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "nothing at "+rel)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, dash.CodeIncus, "reading the file: "+err.Error())
		return
	}
	defer body.Close()
	ctx := r.Context()
	name := path.Base(rel)
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	h.Set("Content-Length", strconv.FormatInt(n, 10))
	// Content-Length is the size the check read. A file that grew since is cut there; one that
	// shrank ends the response short, which the browser reports as a failed download.
	if got, err := io.Copy(w, io.LimitReader(body, n)); err != nil || got != n {
		if ctx.Err() == nil {
			s.W.logf("boxd: download of %s from %s: sent %d of %d bytes: %v", rel, j.Box, got, n, err)
		}
	}
}

// FileStream reads a whole file of instance name through Incus's files API.
func (s *Socket) FileStream(ctx context.Context, name, p string) (io.ReadCloser, error) {
	query := url.Values{"project": {s.Proj}, "path": {p}}
	address := "http://incus/1.0/instances/" + url.PathEscape(name) + "/files?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	cl := s.streamClient
	if cl == nil {
		cl = s.client
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp.Body)
		return nil, fs.ErrNotExist
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Incus-type") != "file" {
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("Incus did not return a file (%s)", resp.Status)
	}
	return resp.Body, nil
}
