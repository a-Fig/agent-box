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
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// repo is the local git worktree a run starts from.
type repo struct {
	Top       string // worktree root
	Name      string // box-safe name: the origin repo's name, else the folder's
	Origin    string // credential-free origin URL for display/metadata, or "" when none
	OriginKey string // SHA-256 identity hash derived from raw origin + Top, or "" when none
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
	return repo{Top: top, Name: boxName(strings.TrimSuffix(base, ".git")), Origin: origin, OriginKey: originKey}, nil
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
	// top, id and commit make a bundle without the commits a box has already (smallerBundle).
	// base is the snapshot's parent, "" without one.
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

	var realIndex, shallow, head, headTree string // all "" before the first commit, when rev-parse fails
	out, _ := git(ctx, r, top, nil, "rev-parse", "--git-path", "index", "--is-shallow-repository", "HEAD^{commit}", "HEAD^{tree}")
	if l := strings.Split(out, "\n"); len(l) == 4 {
		realIndex, shallow, head, headTree = l[0], l[1], l[2], l[3]
		if !filepath.IsAbs(realIndex) {
			realIndex = filepath.Join(top, realIndex)
		}
	}
	index := filepath.Join(tmp, "index")
	env := []string{
		"GIT_INDEX_FILE=" + index,
		"GIT_AUTHOR_NAME=box", "GIT_AUTHOR_EMAIL=box@agent-box",
		"GIT_COMMITTER_NAME=box", "GIT_COMMITTER_EMAIL=box@agent-box",
	}
	if err := copyIndex(ctx, r, top, realIndex, index, env); err != nil {
		return worktreeSnapshot{}, err
	}
	if _, err := git(ctx, r, top, env, "add", "-A"); err != nil {
		return worktreeSnapshot{}, err
	}
	tree, err := git(ctx, r, top, env, "write-tree")
	if err != nil {
		return worktreeSnapshot{}, err
	}
	sourceHead := head
	if current, _ := git(ctx, r, top, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); current != head {
		sourceHead = "" // a concurrent checkout makes the comparison ambiguous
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
	if sourceHead != "" {
		dirty := tree != headTree
		source.Dirty = &dirty
	}

	bundle, err := bundleCommit(ctx, r, top, tmp, id, commit)
	if err != nil {
		return worktreeSnapshot{}, err
	}
	return worktreeSnapshot{bundle: bundle, top: top, id: id, commit: commit, base: base, source: source, took: time.Since(began)}, nil
}

// bundleCommit writes a bundle of commit to dir, reachable in it as refs/agent-box/<id>.
func bundleCommit(ctx context.Context, r Runner, top, dir, id, commit string) (string, error) {
	// git bundle needs a ref; keep it only as long as the bundle takes.
	ref := "refs/agent-box/" + id
	if _, err := git(ctx, r, top, nil, "update-ref", ref, commit); err != nil {
		return "", err
	}
	defer git(context.WithoutCancel(ctx), r, top, nil, "update-ref", "-d", ref)
	bundle := filepath.Join(dir, id+".bundle")
	_, err := git(ctx, r, top, nil, "bundle", "create", "-q", bundle, ref)
	return bundle, err
}

// copyIndex gives the snapshot an index of its own at index, which env names, with the entries of
// top's, the file realIndex, so files tracked with git add -f stay tracked. A copy of the file
// keeps its stat cache, so git add rehashes only the files git status would. When an entry is
// flagged assume-unchanged or skip-worktree, git add would pass over its file, so the index is
// rebuilt without flags.
func copyIndex(ctx context.Context, r Runner, top, realIndex, index string, env []string) error {
	out, err := runGit(ctx, r, Cmd{Args: []string{"ls-files", "--stage", "-v", "-z"}, Dir: top})
	if err != nil || out == "" {
		return err
	}
	flagged := false
	var entries strings.Builder
	for e := range strings.SplitAfterSeq(out, "\x00") {
		if tag, entry, ok := strings.Cut(e, " "); ok { // "H 100644 <hash> 0\t<path>"
			flagged = flagged || tag == "S" || tag != strings.ToUpper(tag)
			entries.WriteString(entry)
		}
	}
	if !flagged && copyWithTime(realIndex, index) == nil {
		return nil
	}
	_, err = runGit(ctx, r, Cmd{Args: []string{"update-index", "-z", "--index-info"}, Dir: top, Env: env, Stdin: strings.NewReader(entries.String())})
	return err
}

// copyWithTime copies the file src to dst with its modification time, by which git tells which
// files may have changed too soon after an index was written for their times to show it.
func copyWithTime(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

// historyAsk is how many of the worktree's latest commits box asks a box about. A box that has
// none of them gets the full bundle.
const historyAsk = 1000

// hasScript prints which of the commits on its stdin the repos in its arguments have. A checkout
// that a job made shallow is skipped: it can have a commit and lack the ones before it.
const hasScript = `l=$(cat); for r in "$@"; do [ -d "$r" ] && [ ! -e "$r/.git/shallow" ] && echo "$l" | git -c safe.directory='*' -C "$r" cat-file --batch-check; done | sed -n 's/ commit .*//p'`

// smallerBundle is the bundle to send to box: when the full one is large and one of box's repos (its
// checkout, or the shared history) has some of the worktree's commits, a bundle of the rest; else
// the full one (#242, #721). It asks before the command starts, and the start script gets what the
// checkout lacks from the shared history.
func (a *App) smallerBundle(ctx context.Context, box string, snap worktreeSnapshot, repos ...string) string {
	return a.bundleWithout(ctx, snap, func(recent string) ([]string, error) {
		args := append([]string{"exec", a.target(box), "--", "bash", "-c", hasScript, "bash"}, repos...)
		res, err := a.incus(ctx, Cmd{Args: args, Stdin: strings.NewReader(recent + "\n")})
		return strings.Fields(res.Stdout), err
	})
}

// bundleWithout is a bundle without the commits that has says the other side holds, of the
// worktree's latest ones, a line each. It is the full bundle when that is small, has fails or
// there are none.
func (a *App) bundleWithout(ctx context.Context, snap worktreeSnapshot, has func(recent string) ([]string, error)) string {
	if snap.base == "" || snap.top == "" {
		return snap.bundle
	}
	if st, err := os.Stat(snap.bundle); err != nil || st.Size() < jobrun.HistoryMin {
		return snap.bundle
	}
	recent, err := git(ctx, a.R, snap.top, nil, "rev-list", fmt.Sprintf("--max-count=%d", historyAsk), snap.base)
	if err != nil {
		return snap.bundle
	}
	held, err := has(recent)
	if err != nil || len(held) == 0 {
		return snap.bundle
	}
	ref := "refs/agent-box/" + snap.id
	if _, err := git(ctx, a.R, snap.top, nil, "update-ref", ref, snap.commit); err != nil {
		return snap.bundle
	}
	defer git(context.WithoutCancel(ctx), a.R, snap.top, nil, "update-ref", "-d", ref)
	inc := filepath.Join(filepath.Dir(snap.bundle), snap.id+".inc.bundle")
	if _, err := runGit(ctx, a.R, Cmd{Args: []string{"bundle", "create", "-q", inc, "--stdin", ref}, Dir: snap.top,
		Stdin: strings.NewReader("^" + strings.Join(held, "\n^") + "\n")}); err != nil {
		return snap.bundle
	}
	return inc
}
