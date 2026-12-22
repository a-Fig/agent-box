package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// repo is the local git worktree a run starts from.
type repo struct {
	Top           string // worktree root
	Name          string // box-safe name: the origin repo's name, else the folder's
	Origin        string // credential-free origin URL for display/metadata, or "" when none
	OriginKey     string // SHA-256 identity hash derived from raw origin + Top, or "" when none
	originChecked bool   // true when openRepo already queried origin
}

func git(ctx context.Context, r Runner, dir string, env []string, args ...string) (string, error) {
	out, err := runGit(ctx, r, Cmd{Args: args, Dir: dir, Env: env})
	return strings.TrimSpace(out), err
}

func runGit(ctx context.Context, r Runner, cmd Cmd) (string, error) {
	cmd.Name = "git"
	res, err := r.Run(ctx, cmd)
	if err != nil {
		return "", err
	}
	if res.Code != 0 {
		return "", fmt.Errorf("git %s: %s", cmd.Args[0], strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

func openRepo(ctx context.Context, r Runner, dir string) (repo, error) {
	top, err := git(ctx, r, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return repo{}, err
	}
	base := filepath.Base(top)
	var origin, originKey string
	// Worktrees often have meaningless folder names; the credential-free origin URL names the repo.
	if raw, err := git(ctx, r, top, nil, "remote", "get-url", "origin"); err == nil && raw != "" {
		origin = stripCredentials(raw)
		originKey = repoOriginKey(top, raw)
		if name := originBaseName(origin); name != "" {
			base = name
		}
	}
	return repo{Top: top, Name: boxName(strings.TrimSuffix(base, ".git")), Origin: origin, OriginKey: originKey, originChecked: true}, nil
}

// originBaseName extracts the repo folder segment from a credential-free origin
// URL or path so query/fragment tokens can never leak into the box name.
func originBaseName(origin string) string {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return ""
	}
	var base string
	if strings.Contains(origin, "://") {
		u, err := url.Parse(origin)
		if err != nil {
			return ""
		}
		base = path.Base(strings.TrimRight(u.Path, "/"))
	} else {
		cleaned := strings.ReplaceAll(strings.TrimRight(strings.ReplaceAll(origin, `\`, "/"), "/"), ":", "/")
		base = path.Base(cleaned)
	}
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// boxName turns s into a valid Incus instance name: lowercase letters,
// digits and hyphens, starting with a letter, at most 63 characters.
func boxName(s string) string {
	s = strings.Trim(nonName.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "box-" + s
	}
	if len(s) > 50 { // leave room for a "-xxxx" throwaway suffix
		s = strings.TrimRight(s[:50], "-")
	}
	return strings.TrimSuffix(s, "-")
}

type worktreeSnapshot struct {
	bundle string
	// top, id and commit make the incremental bundle, of the snapshot commit alone, which a
	// box that has base, its parent, can fetch instead (#242). base is "" without a parent.
	top, id, commit, base string
	source                *dash.SourceRevision
	took                  time.Duration // making the commit and its bundle, for the timing line (#255)
}

// snapshot commits the worktree as it is, untracked files included and
// ignored files excluded, without touching the user's index, and writes a
// bundle of that commit to a temporary file. The commit is reachable in the
// bundle as refs/agent-box/<id>. The caller removes the bundle.
func snapshot(ctx context.Context, r Runner, top, id string) (_ worktreeSnapshot, err error) {
	began := time.Now()
	tmp, err := os.MkdirTemp("", "box-")
	if err != nil {
		return worktreeSnapshot{}, err
	}
	defer func() {
		os.Remove(filepath.Join(tmp, "index"))
		if err != nil {
			os.RemoveAll(tmp)
		}
	}()

	// Copy the real index file (preserving mtime for racy-git checks) so
	// git add -A reuses its stat cache instead of rehashing every tracked file.
	// Clear any assume-unchanged / skip-worktree flags in the copy; fall back
	// to rebuilding from ls-files --stage when the index cannot be copied.
	index := filepath.Join(tmp, "index")
	env := []string{
		"GIT_INDEX_FILE=" + index,
		"GIT_AUTHOR_NAME=box", "GIT_AUTHOR_EMAIL=box@agent-box",
		"GIT_COMMITTER_NAME=box", "GIT_COMMITTER_EMAIL=box@agent-box",
	}
	copiedIndex := false
	if idxPath, ierr := git(ctx, r, top, nil, "rev-parse", "--git-path", "index"); ierr == nil && idxPath != "" {
		if !filepath.IsAbs(idxPath) {
			idxPath = filepath.Join(top, idxPath)
		}
		if fi, serr := os.Stat(idxPath); serr == nil && fi.Mode().IsRegular() {
			if raw, rerr := os.ReadFile(idxPath); rerr == nil && os.WriteFile(index, raw, 0o600) == nil {
				_ = os.Chtimes(index, fi.ModTime(), fi.ModTime())
				if clearIndexFlags(ctx, r, top, env) == nil {
					copiedIndex = true
				} else {
					os.Remove(index)
				}
			}
		}
	}
	if !copiedIndex {
		entries, err := runGit(ctx, r, Cmd{Args: []string{"ls-files", "--stage", "-z"}, Dir: top})
		if err != nil {
			return worktreeSnapshot{}, err
		}
		if entries != "" {
			if _, err := runGit(ctx, r, Cmd{Args: []string{"update-index", "-z", "--index-info"}, Dir: top, Env: env, Stdin: strings.NewReader(entries)}); err != nil {
				return worktreeSnapshot{}, err
			}
		}
	}
	head, _ := git(ctx, r, top, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}")
	if _, err := git(ctx, r, top, env, "add", "-A"); err != nil {
		return worktreeSnapshot{}, err
	}
	tree, err := git(ctx, r, top, env, "write-tree")
	if err != nil {
		return worktreeSnapshot{}, err
	}
	sourceHead := head
	var shallow, headTree string
	if head != "" {
		if out, rerr := git(ctx, r, top, nil, "rev-parse", "--is-shallow-repository", "HEAD^{commit}", "HEAD^{tree}"); rerr == nil {
			if lines := strings.Split(out, "\n"); len(lines) == 3 {
				shallow = strings.TrimSpace(lines[0])
				if strings.TrimSpace(lines[1]) != head {
					sourceHead = "" // a concurrent checkout makes the comparison ambiguous
				} else {
					headTree = strings.TrimSpace(lines[2])
				}
			}
		} else {
			sourceHead = ""
			shallow, _ = git(ctx, r, top, nil, "rev-parse", "--is-shallow-repository")
		}
	}
	args := []string{"commit-tree", tree, "-m", "box snapshot " + id}
	// A shallow clone lacks the history below its cut, so a bundle of it
	// can't be fetched elsewhere: snapshot it without history.
	base := ""
	if head != "" && shallow != "true" {
		args = append(args, "-p", head)
		base = head
	}
	commit, err := git(ctx, r, top, env, args...)
	if err != nil {
		return worktreeSnapshot{}, err
	}
	source := &dash.SourceRevision{Commit: sourceHead, SnapshotCommit: commit}
	if sourceHead != "" && headTree != "" {
		dirty := tree != headTree
		source.Dirty = &dirty
	}

	// git bundle needs a ref; keep it only as long as the bundle takes.
	ref := "refs/agent-box/" + id
	if _, err := git(ctx, r, top, nil, "update-ref", ref, commit); err != nil {
		return worktreeSnapshot{}, err
	}
	defer git(context.WithoutCancel(ctx), r, top, nil, "update-ref", "-d", ref)
	bundle := filepath.Join(tmp, id+".bundle")
	bundleEnv := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=pack.compression", "GIT_CONFIG_VALUE_0=1"}
	if _, err := git(ctx, r, top, bundleEnv, "bundle", "create", "-q", bundle, ref); err != nil {
		return worktreeSnapshot{}, err
	}
	return worktreeSnapshot{bundle: bundle, top: top, id: id, commit: commit, base: base, source: source, took: time.Since(began)}, nil
}

// incrementalMin is the full bundle's size from which a run on a box that has its checkout
// already asks the box for the snapshot's parent, to send it only the snapshot commit (#242):
// under it, the ask costs about what it saves.
var incrementalMin int64 = 1 << 20

// smallerBundle is the bundle to send to box: when the full one is large and the box's checkout
// of repo has the snapshot's parent, which box checks there before the command starts, a bundle
// of the snapshot commit alone; else the full one.
func (a *App) smallerBundle(ctx context.Context, box, repo string, snap worktreeSnapshot) string {
	if snap.base == "" || snap.top == "" {
		return snap.bundle
	}
	if st, err := os.Stat(snap.bundle); err != nil || st.Size() < incrementalMin {
		return snap.bundle
	}
	if _, err := a.incusOK(ctx, "exec", a.target(box), "--", "git", "-c", "safe.directory=*", "-C", workRoot+"/"+repo,
		"cat-file", "-e", snap.base+"^{commit}"); err != nil {
		return snap.bundle
	}
	ref := "refs/agent-box/" + snap.id
	if _, err := git(ctx, a.R, snap.top, nil, "update-ref", ref, snap.commit); err != nil {
		return snap.bundle
	}
	defer git(context.WithoutCancel(ctx), a.R, snap.top, nil, "update-ref", "-d", ref)
	inc := filepath.Join(filepath.Dir(snap.bundle), snap.id+".inc.bundle")
	if _, err := git(ctx, a.R, snap.top, nil, "bundle", "create", "-q", inc, ref, "^"+snap.base); err != nil {
		return snap.bundle
	}
	return inc
}

var errIndexFlagged = fmt.Errorf("index has assume-unchanged or skip-worktree entries")

// clearIndexFlags checks for assume-unchanged or skip-worktree bits in the
// temporary index; when any are present, returning an error falls back to
// rebuilding the index from ls-files --stage so every flagged file is rehashed.
func clearIndexFlags(ctx context.Context, r Runner, top string, env []string) error {
	out, err := runGit(ctx, r, Cmd{Args: []string{"ls-files", "-v", "-z"}, Dir: top, Env: env})
	if err != nil {
		return err
	}
	for len(out) > 0 {
		var rec string
		if i := strings.IndexByte(out, 0); i >= 0 {
			rec, out = out[:i], out[i+1:]
		} else {
			rec, out = out, ""
		}
		if len(rec) > 2 && rec[1] == ' ' {
			tag := rec[0]
			if tag == 'S' || (tag >= 'a' && tag <= 'z') {
				return errIndexFlagged
			}
		}
	}
	return nil
}
