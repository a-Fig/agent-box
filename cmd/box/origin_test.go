package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

func newRepoWithOrigin(t *testing.T, folder, origin string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := execRunner{}
	ctx := context.Background()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if _, err := git(ctx, r, dir, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	if origin != "" {
		if _, err := git(ctx, r, dir, nil, "remote", "add", "origin", origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, r, dir, nil, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, r, dir, nil, "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRepoOriginKey(t *testing.T) {
	if got := repoOriginKey("", ""); got != "" {
		t.Fatalf("empty origin = %q, want empty", got)
	}
	a1 := repoOriginKey("", "https://github.com/alice/utils.git")
	a2 := repoOriginKey("", "https://GITHUB.COM/alice/utils.git/")
	a3 := repoOriginKey("", "https://x-access-token:secret@github.com/alice/utils.git?token=abc#frag")
	if a1 == "" || a1 != a2 || a1 != a3 {
		t.Fatalf("normalized HTTPS keys differ: %q %q %q", a1, a2, a3)
	}
	// Self-hosted HTTP(S) paths preserve .git so /srv/utils and /srv/utils.git stay distinct.
	if repoOriginKey("", "https://git.example.com/srv/utils") == repoOriginKey("", "https://git.example.com/srv/utils.git") {
		t.Fatal("distinct HTTPS paths /srv/utils and /srv/utils.git hashed identically")
	}
	if b := repoOriginKey("", "https://github.com/bob/utils.git"); b == a1 {
		t.Fatalf("alice and bob hashed identically: %q", a1)
	}
	s1 := repoOriginKey("", "git@github.com:alice/utils.git")
	s2 := repoOriginKey("", "git@GITHUB.COM:alice/utils.git/")
	s3 := repoOriginKey("", "git@github.com:bob/utils.git")
	if s1 != s2 || s1 == s3 {
		t.Fatalf("scp keys: %q %q %q", s1, s2, s3)
	}
	// Self-hosted SSH paths preserve .git so /srv/utils and /srv/utils.git stay distinct.
	if repoOriginKey("", "git@host:/srv/utils") == repoOriginKey("", "git@host:/srv/utils.git") {
		t.Fatal("distinct SCP paths /srv/utils and /srv/utils.git hashed identically")
	}
	if repoOriginKey("", "ssh://git@host/srv/utils") == repoOriginKey("", "ssh://git@host/srv/utils.git") {
		t.Fatal("distinct ssh:// paths /srv/utils and /srv/utils.git hashed identically")
	}
	// Distinct SSH accounts can resolve to different home-relative repos.
	if repoOriginKey("", "alice@host:utils.git") == repoOriginKey("", "bob@host:utils.git") {
		t.Fatal("distinct SCP SSH accounts hashed identically")
	}
	if repoOriginKey("", "ssh://alice@host/utils.git") == repoOriginKey("", "ssh://bob@host/utils.git") {
		t.Fatal("distinct ssh:// accounts hashed identically")
	}
	if repoOriginKey("", "ssh://alice:pass1@host/utils.git") != repoOriginKey("", "ssh://alice@HOST/utils.git/") {
		t.Fatal("same ssh:// account with password/case variation hashed differently")
	}
	// Local paths resolve relative to repoTop and preserve .git suffix.
	if repoOriginKey("/tmp/a/wt", "../utils.git") == repoOriginKey("/tmp/b/wt", "../utils.git") {
		t.Fatal("relative local paths from different worktrees hashed identically")
	}
	if repoOriginKey("/tmp/a/wt", "../utils.git") != repoOriginKey("", "/tmp/a/utils.git") {
		t.Fatal("relative local path did not resolve against repoTop")
	}
	if repoOriginKey("", "/tmp/utils") == repoOriginKey("", "/tmp/utils.git") {
		t.Fatal("distinct local dirs utils and utils.git hashed identically")
	}
	if repoOriginKey("", "file:///tmp/utils") == repoOriginKey("", "file:///tmp/utils.git") {
		t.Fatal("distinct file:// dirs utils and utils.git hashed identically")
	}
}

func TestOpenRepoBoxNameDropsQueryToken(t *testing.T) {
	dir := newRepoWithOrigin(t, "wt-token", "https://user:secret@github.com/alice/utils.git?token=demo123#frag")
	rp, err := openRepo(context.Background(), execRunner{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if rp.Name != "utils" {
		t.Fatalf("rp.Name = %q, want utils (must not include query token)", rp.Name)
	}
	if rp.Origin != "https://github.com/alice/utils.git" {
		t.Fatalf("rp.Origin = %q, want credential-free URL", rp.Origin)
	}
	if want := repoOriginKey("", "https://github.com/alice/utils.git"); rp.OriginKey != want {
		t.Fatalf("rp.OriginKey = %q, want %q", rp.OriginKey, want)
	}
}

func TestRunRecordsAndEnforcesRepoOrigin(t *testing.T) {
	aliceDir := newRepoWithOrigin(t, "wt-alice", "https://github.com/alice/utils.git")
	aliceSameDir := newRepoWithOrigin(t, "wt-alice-2", "https://token:secret@GITHUB.COM/alice/utils.git/")
	bobDir := newRepoWithOrigin(t, "wt-bob", "https://github.com/bob/utils.git")
	localDir := newRepoWithOrigin(t, "utils", "")

	aliceKey := repoOriginKey("", "https://github.com/alice/utils.git")
	f := &fakePC{t: t, exit: "0"}
	a, out := testApp(f)

	// 1. First run launches repo box "utils" with Alice's origin key.
	r, err := a.Run(context.Background(), RunOpts{Dir: aliceDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" {
		t.Fatalf("alice run = %+v, %v\n%s", r, err, out)
	}
	if len(f.launches) != 1 {
		t.Fatalf("launches = %d, want 1", len(f.launches))
	}
	launchLine := strings.Join(f.launches[0], " ")
	if !strings.Contains(launchLine, "-c "+jobrun.RepoOriginKey+"="+aliceKey) {
		t.Fatalf("launch missing %s: %s", jobrun.RepoOriginKey, launchLine)
	}
	if strings.Contains(launchLine, jobrun.ThrowawayRepoKey) {
		t.Fatalf("repo box launch set throwaway pool key: %s", launchLine)
	}

	// 2. Second run from the same origin (different URL formatting / stripped creds) reuses "utils".
	out.Reset()
	r, err = a.Run(context.Background(), RunOpts{Dir: aliceSameDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" {
		t.Fatalf("alice second run = %+v, %v\n%s", r, err, out)
	}
	if len(f.launches) != 1 {
		t.Fatalf("same origin launched a new box: %d launches", len(f.launches))
	}

	// 3. A different origin with the same short name gets a throwaway and warns via a.Warn (MCP & CLI).
	out.Reset()
	var warnings []string
	a.Warn = func(msg string) { warnings = append(warnings, msg) }
	r, err = a.Run(context.Background(), RunOpts{Dir: bobDir, Cmd: []string{"true"}})
	a.Warn = nil
	if err != nil || r.Code != 0 || r.Box == "utils" || !strings.HasPrefix(r.Box, "utils-") {
		t.Fatalf("bob run = %+v, %v\n%s", r, err, out)
	}
	wantWarn := "box: utils belongs to another repo, so this run uses a throwaway medium box"
	if len(warnings) != 1 || warnings[0] != wantWarn {
		t.Fatalf("warnings = %q, want [%q]", warnings, wantWarn)
	}
	if len(f.launches) != 2 || !strings.Contains(strings.Join(f.launches[1], " "), throwawayKey+"=true") {
		t.Fatalf("bob launch = %q", f.launches)
	}
	if f.names() != "utils" { // throwaway cleaned up, Alice's box untouched
		t.Fatalf("boxes = %s, want only utils", f.names())
	}

	// 4. An originless local repo with the same folder name doesn't clobber Alice's box.
	out.Reset()
	r, err = a.Run(context.Background(), RunOpts{Dir: localDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box == "utils" {
		t.Fatalf("originless run against alice box = %+v, %v\n%s", r, err, out)
	}
	if !strings.Contains(out.String(), wantWarn) {
		t.Fatalf("output = %s", out)
	}

	// 5. Explicit --box utils still targets utils as requested.
	out.Reset()
	r, err = a.Run(context.Background(), RunOpts{Dir: bobDir, Box: "utils", Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" {
		t.Fatalf("explicit --box run = %+v, %v\n%s", r, err, out)
	}
}

func TestRunLegacyAndOriginlessRepoBoxesStayReusable(t *testing.T) {
	// Existing repo box launched before this change (no user.box.origin) stays reusable.
	aliceDir := newRepoWithOrigin(t, "wt-alice", "https://github.com/alice/utils.git")
	f := &fakePC{t: t, insts: []instance{{Name: "utils", Status: "Running", Config: map[string]string{"user.box.size": "medium"}}}, exit: "0"}
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: aliceDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" || len(f.launches) != 0 {
		t.Fatalf("legacy reuse = %+v, %v, launches=%d\n%s", r, err, len(f.launches), out)
	}

	// A repo with no origin launches without user.box.origin and keeps reusing its box.
	localDir := newRepoWithOrigin(t, "utils", "")
	f2 := &fakePC{t: t, exit: "0"}
	a2, out2 := testApp(f2)
	r, err = a2.Run(context.Background(), RunOpts{Dir: localDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" {
		t.Fatalf("originless first run = %+v, %v\n%s", r, err, out2)
	}
	if strings.Contains(strings.Join(f2.launches[0], " "), jobrun.RepoOriginKey) {
		t.Fatalf("originless box unexpectedly set %s: %q", jobrun.RepoOriginKey, f2.launches[0])
	}
	r, err = a2.Run(context.Background(), RunOpts{Dir: localDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box != "utils" || len(f2.launches) != 1 {
		t.Fatalf("originless second run = %+v, %v, launches=%d", r, err, len(f2.launches))
	}
}

type originRaceRunner struct {
	*fakePC
	raced     bool
	winnerBox string
	winnerKey string
}

func (r *originRaceRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name == "incus" && len(c.Args) >= 5 && c.Args[2] == "launch" && strings.HasSuffix(c.Args[4], ":"+r.winnerBox) && !r.raced {
		r.raced = true
		r.mu.Lock()
		r.launches = append(r.launches, append([]string(nil), c.Args[2:]...))
		r.insts = append(r.insts, instance{
			Name:   r.winnerBox,
			Status: "Running",
			Config: map[string]string{"user.box.size": "medium", jobrun.RepoOriginKey: r.winnerKey},
		})
		r.mu.Unlock()
		return Result{Stderr: `Error: Failed creating instance record: Instance "` + r.winnerBox + `" already exists`, Code: 1}, nil
	}
	return r.fakePC.Run(ctx, c)
}

func TestRunOriginRaceFallsBackToThrowaway(t *testing.T) {
	bobDir := newRepoWithOrigin(t, "wt-bob", "https://github.com/bob/utils.git")
	aliceKey := repoOriginKey("", "https://github.com/alice/utils.git")
	f := &fakePC{t: t, exit: "0"}
	rr := &originRaceRunner{fakePC: f, winnerBox: "utils", winnerKey: aliceKey}
	a, out := testApp(f)
	a.R = rr
	r, err := a.Run(context.Background(), RunOpts{Dir: bobDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box == "utils" || !strings.HasPrefix(r.Box, "utils-") {
		t.Fatalf("race run = %+v, %v\n%s", r, err, out)
	}
	if !strings.Contains(out.String(), "box: utils belongs to another repo, so this run uses a throwaway medium box") {
		t.Fatalf("output = %s", out)
	}
}

type originReplaceRunner struct {
	*fakePC
	replaced  bool
	box       string
	winnerKey string
}

func (r *originReplaceRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	// Right before reserveSetup reads user.box.origin (after reach + snapshot),
	// replace the running repo box with another origin's instance.
	if c.Name == "incus" && len(c.Args) >= 6 && c.Args[2] == "config" && c.Args[3] == "get" &&
		strings.HasSuffix(c.Args[4], ":"+r.box) && c.Args[5] == jobrun.RepoOriginKey && !r.replaced {
		r.replaced = true
		r.mu.Lock()
		for i := range r.insts {
			if r.insts[i].Name == r.box {
				r.insts[i].Config = map[string]string{
					"user.box.size":      "medium",
					jobrun.RepoOriginKey: r.winnerKey,
				}
			}
		}
		r.mu.Unlock()
	}
	return r.fakePC.Run(ctx, c)
}

func TestRunDirectReplacementDuringSnapshotFallsBackToThrowaway(t *testing.T) {
	bobDir := newRepoWithOrigin(t, "wt-bob", "https://github.com/bob/utils.git")
	aliceKey := repoOriginKey("", "https://github.com/alice/utils.git")
	bobKey := repoOriginKey("", "https://github.com/bob/utils.git")

	f := &fakePC{
		t:    t,
		exit: "0",
		insts: []instance{{
			Name:   "utils",
			Status: "Running",
			Config: map[string]string{"user.box.size": "medium", jobrun.RepoOriginKey: bobKey},
		}},
	}
	rr := &originReplaceRunner{fakePC: f, box: "utils", winnerKey: aliceKey}
	a, out := testApp(f)
	a.R = rr

	r, err := a.Run(context.Background(), RunOpts{Dir: bobDir, Cmd: []string{"true"}})
	if err != nil || r.Code != 0 || r.Box == "utils" || !strings.HasPrefix(r.Box, "utils-") {
		t.Fatalf("replaced run = %+v, %v\n%s", r, err, out)
	}
	if !strings.Contains(out.String(), "box: utils belongs to another repo, so this run uses a throwaway medium box") {
		t.Fatalf("output = %s", out)
	}
	// Verify Alice's replacement box was never given Bob's setup lease or bundle.
	aliceBox := f.inst("utils")
	if aliceBox.Config[jobrun.SetupKey] != "" {
		t.Fatalf("wrote setup lease onto Alice's replacement box: %+v", aliceBox.Config)
	}
	for target := range f.files {
		if strings.HasPrefix(target, "pc:utils/") {
			t.Fatalf("pushed file %q into Alice's replacement box", target)
		}
	}

	// Also verify rollback when a brand-new replacement instance (distinct volatile.uuid
	// and longer expiry) replaces utils *between* reserveSetup's precheck and config set
	// on a custom project: setup owner is cleared, and the old box's shorter prior expiry
	// is NOT written over the replacement box's longer lifetime.
	const (
		bobPriorExpiry = "2026-11-23T14:00:00Z"
		aliceHold      = "2026-11-25T12:00:00Z"
	)
	f2 := &fakePC{
		t:    t,
		exit: "0",
		insts: []instance{{
			Name:   "utils",
			Status: "Running",
			Config: map[string]string{
				"user.box.size":      "medium",
				"volatile.uuid":      "uid-bob",
				expiresKey:           bobPriorExpiry,
				jobrun.RepoOriginKey: bobKey,
			},
		}},
	}
	a2, out2 := testApp(f2)
	a2.Project = "custom"
	midReplaced := false
	a2.R = lookupRunner(func(ctx context.Context, c Cmd) (Result, error) {
		// Replace utils with Alice's new instance right before reserveSetup's config set.
		if c.Name == "incus" && len(c.Args) >= 5 && c.Args[2] == "config" && c.Args[3] == "set" &&
			strings.HasSuffix(c.Args[4], ":utils") && !midReplaced {
			midReplaced = true
			f2.mu.Lock()
			f2.inst("utils").Config = map[string]string{
				"user.box.size":      "medium",
				"volatile.uuid":      "uid-alice",
				mode.HoldKey:         aliceHold,
				expiresKey:           aliceHold,
				jobrun.RepoOriginKey: aliceKey,
			}
			f2.mu.Unlock()
		}
		// fakePC expects --project agents; rewrite custom -> agents for the mock.
		if c.Name == "incus" && len(c.Args) >= 2 && c.Args[1] == "custom" {
			args := append([]string(nil), c.Args...)
			args[1] = "agents"
			c.Args = args
		}
		return f2.Run(ctx, c)
	})
	r2, err := a2.Run(context.Background(), RunOpts{Dir: bobDir, Cmd: []string{"true"}})
	if err != nil || r2.Code != 0 || !strings.HasPrefix(r2.Box, "utils-") {
		t.Fatalf("mid-reserve replaced run = %+v, %v\n%s", r2, err, out2)
	}
	alice2 := f2.inst("utils")
	if alice2.Config[expiresKey] != aliceHold || alice2.Config[jobrun.SetupKey] != "" {
		t.Fatalf("replacement box not protected on rollback: expires=%q (want %q, not Bob's %q), setup=%q (want empty)",
			alice2.Config[expiresKey], aliceHold, bobPriorExpiry, alice2.Config[jobrun.SetupKey])
	}
}

func TestStatusAndFleetPickIgnoreOtherReposBox(t *testing.T) {
	aliceDir := newRepoWithOrigin(t, "wt-alice", "https://github.com/alice/utils.git")
	bobDir := newRepoWithOrigin(t, "wt-bob", "https://github.com/bob/utils.git")
	aliceKey := repoOriginKey("", "https://github.com/alice/utils.git")

	f := &fakePC{
		t: t,
		insts: []instance{{
			Name:   "utils",
			Status: "Running",
			Config: map[string]string{"user.box.size": "medium", jobrun.RepoOriginKey: aliceKey},
		}},
	}
	a, _ := testApp(f)

	if st := a.Status(context.Background(), aliceDir); st.RepoBox == nil || st.RepoBox.Name != "utils" {
		t.Fatalf("alice status RepoBox = %+v, want utils", st.RepoBox)
	}
	if st := a.Status(context.Background(), bobDir); st.RepoBox != nil {
		t.Fatalf("bob status RepoBox = %+v, want nil (belongs to alice)", st.RepoBox)
	}

	// Fleet pick must not award warm repo-box affinity to a host whose same-name box belongs to another origin,
	// and must check new-box capacity / warm throwaways instead.
	med, _ := mode.LookupSize("medium")
	hostA := fleetHost{Name: "pc-a", Remote: "pc-a", Project: mode.Project}
	hostB := fleetHost{Name: "pc-b", Remote: "pc-b", Project: mode.Project}
	pick := pickFleetHost([]fleetCandidate{
		{
			Host:               hostA,
			Reachable:          true,
			Mode:               "full",
			RepoBoxOtherOrigin: true, // has alice's "utils", and no room for a new medium throwaway
			Sizes:              []SizeRoom{{Name: "medium", Fits: 0}},
		},
		{
			Host:      hostB,
			Reachable: true,
			Mode:      "full",
			Sizes:     []SizeRoom{{Name: "medium", Fits: 1}},
		},
	}, pickRequest{Size: med, Repo: "utils"})
	if pick.Action != pickStart || pick.Host.Name != "pc-b" {
		t.Fatalf("pick = %+v, want start on pc-b", pick)
	}

	// If hostA has a warm pooled throwaway for Bob's repo, RepoBoxOtherOrigin lets fleet pick choose it.
	pickWarm := pickFleetHost([]fleetCandidate{
		{
			Host:               hostA,
			Reachable:          true,
			Mode:               "full",
			RepoBoxOtherOrigin: true,
			WarmThrowaway:      true,
			Sizes:              []SizeRoom{{Name: "medium", Fits: 0}},
		},
		{
			Host:      hostB,
			Reachable: true,
			Mode:      "full",
			Sizes:     []SizeRoom{{Name: "medium", Fits: 1}},
		},
	}, pickRequest{Size: med, Repo: "utils"})
	if pickWarm.Action != pickStart || pickWarm.Host.Name != "pc-a" || pickWarm.Affinity != affinityDirectWarm {
		t.Fatalf("pickWarm = %+v, want direct-warm start on pc-a", pickWarm)
	}

	// Fleet queuing on a host whose same-name box belongs to another origin must queue as a throwaway.
	q := fleetQueueRun(RunOpts{}, fleetRun{repo: repo{Name: "utils"}}, "utils", med, &hostA, fleetCandidate{
		Host:               hostA,
		RepoBoxOtherOrigin: true,
	}, refusedFull)
	if !q.new || q.box != "utils" {
		t.Fatalf("fleetQueueRun = %+v, want new throwaway", q)
	}
}

func TestMovedQueuedJobFollowPullCancel(t *testing.T) {
	const (
		origJob   = "utils.20261123-120000-0001"
		movedBox  = "utils-ab12"
		jobSuffix = "20261123-120000-0001"
	)
	f := &fakePC{
		t:    t,
		log:  "moved ok\n",
		exit: "0\n",
		insts: []instance{
			{Name: "utils", Status: "Frozen"},
			{Name: movedBox, Status: "Running"},
		},
		pull: func(src, dst string) {
			if err := os.WriteFile(filepath.Join(dst, "target"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	a, out := testApp(f)
	a.dashboardURL = "https://pc.example.com"
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/queue/"+origJob:
			b, _ := json.Marshal(dash.Job{Box: movedBox, ID: jobSuffix, QueueJob: origJob, State: dash.JobRunning})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/cancel"):
			return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":"not queued"}`))}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`))}, nil
		}
	}

	// Full follow resolves the moved box before checking frozen "utils".
	lookup, err := a.lookupJob(origJob)
	if err != nil {
		t.Fatal(err)
	}
	r, err := lookup.job(context.Background(), 0)
	if err != nil || r.State != stateDone || r.Box != movedBox || r.Code != 0 {
		t.Fatalf("lookup.job = %+v, %v\n%s", r, err, out)
	}
	if !strings.Contains(out.String(), "box: utils belongs to another repo, so this run uses a throwaway box (utils-ab12)") {
		t.Fatalf("lookup.job missing origin-conflict warning:\n%s", out)
	}

	// Pull with an absolute path outside /work must pull from utils-ab12, never Alice's utils.
	// Simulate origJob markers not existing in Alice's utils box.
	a.R = lookupRunner(func(ctx context.Context, c Cmd) (Result, error) {
		if c.Name == "incus" && len(c.Args) >= 6 && c.Args[2] == "exec" && strings.HasSuffix(c.Args[3], ":utils") && c.Args[5] == "test" {
			return Result{Code: 1}, nil
		}
		return f.Run(ctx, c)
	})
	dst := t.TempDir()
	gotPath, err := a.Pull(context.Background(), origJob, "/etc/target", dst)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	data, err := os.ReadFile(gotPath)
	if err != nil || !strings.HasPrefix(string(data), "pc:"+movedBox+"/") {
		t.Fatalf("pulled content = %q (%v), want pc:%s/...", string(data), err, movedBox)
	}

	// During a boxd outage (500), an absolute-path Pull must refuse rather than reading Alice's utils box.
	origHTTP := a.HTTP
	a.HTTP = func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":"down"}`))}, nil
	}
	if _, err := a.Pull(context.Background(), origJob, "/etc/target", t.TempDir()); err == nil || !strings.Contains(err.Error(), "was not found on utils") {
		t.Fatalf("Pull during boxd outage = %v, want refused not-found error", err)
	}
	a.HTTP = origHTTP
	a.R = f

	// CancelAny with a local queued record resolves utils-ab12 before touching utils.
	var cancelTargets []string
	a.StateDir = t.TempDir()
	a.recordQueued(jobMeta{}, origJob, false, false)
	a.R = lookupRunner(func(ctx context.Context, c Cmd) (Result, error) {
		if c.Name == "incus" && len(c.Args) >= 4 && c.Args[2] == "exec" && isScript(c, "# cancel") {
			cancelTargets = append(cancelTargets, c.Args[3])
			if strings.HasSuffix(c.Args[3], ":utils") {
				return Result{Code: 3}, nil
			}
			return Result{Stdout: "cancelled 130\n"}, nil
		}
		return f.Run(ctx, c)
	})
	out.Reset()
	_, cancelled, _, err := a.CancelAny(context.Background(), origJob)
	if err != nil || !cancelled || len(cancelTargets) != 1 || cancelTargets[0] != "pc:"+movedBox {
		t.Fatalf("queued CancelAny = cancelled=%v err=%v targets=%v, want [pc:%s]", cancelled, err, cancelTargets, movedBox)
	}

	// CancelAny from another client (no local queued record) also redirects to utils-ab12.
	cancelTargets = nil
	a.StateDir = t.TempDir()
	_, cancelled, _, err = a.CancelAny(context.Background(), origJob)
	if err != nil || !cancelled || len(cancelTargets) == 0 || cancelTargets[len(cancelTargets)-1] != "pc:"+movedBox {
		t.Fatalf("remote CancelAny = cancelled=%v err=%v targets=%v, want final pc:%s", cancelled, err, cancelTargets, movedBox)
	}
	a.R = f

	// followQueuedJob warns clearly about the origin conflict when switching boxes.
	out.Reset()
	f.insts = append(f.insts, instance{Name: movedBox, Status: "Running"})
	r, err = a.followQueued(context.Background(), origJob)
	if err != nil || r.Box != movedBox {
		t.Fatalf("followQueued = %+v, %v\n%s", r, err, out)
	}
	if !strings.Contains(out.String(), "box: utils belongs to another repo, so this run uses a throwaway box (utils-ab12)") {
		t.Fatalf("followQueued output missing origin-conflict warning:\n%s", out)
	}
}
