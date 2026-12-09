package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// repoOriginKey hashes a repo's origin identity so a repo box only serves runs
// from the same origin, without storing any URL or credentials in shared Incus
// config. HTTP(S) drops credentials/query/fragment so two clones of the same
// repo share a box; SSH keeps the account username (different accounts can
// resolve relative paths to different repos); local paths resolve relative to
// repoTop and preserve ".git" so sibling dirs like "utils" and "utils.git"
// stay distinct. Returns "" when the repo has no origin.
func repoOriginKey(repoTop, rawOrigin string) string {
	raw := strings.TrimSpace(rawOrigin)
	if raw == "" {
		return ""
	}
	var canonical string
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" {
			canonical = raw
			break
		}
		scheme := strings.ToLower(u.Scheme)
		u.Scheme = scheme
		u.Host = strings.ToLower(u.Host)
		u.RawQuery, u.Fragment = "", ""
		switch scheme {
		case "file":
			u.User = nil
			u.Path = filepath.ToSlash(filepath.Clean(u.Path))
		case "ssh":
			if u.User != nil {
				u.User = url.User(u.User.Username())
			}
			u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
		default:
			u.User = nil
			u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
		}
		canonical = u.String()
	case isSCPOrigin(raw):
		host, p, _ := strings.Cut(raw, ":")
		if user, h, hasAt := strings.Cut(host, "@"); hasAt {
			host = user + "@" + strings.ToLower(h)
		} else {
			host = strings.ToLower(host)
		}
		canonical = host + ":" + strings.TrimSuffix(strings.TrimRight(p, "/"), ".git")
	default:
		p := raw
		if repoTop != "" && !filepath.IsAbs(p) {
			p = filepath.Join(repoTop, p)
		}
		canonical = "local:" + filepath.ToSlash(filepath.Clean(p))
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
}

func isSCPOrigin(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	// Windows drive letter paths like C:\repo or C:/repo are local paths, not SCP remotes.
	if colon == 1 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return false
	}
	return !strings.ContainsAny(s[:colon], `/\`)
}

// throwawayRepoKey scopes reuse to a credential-free origin and keeps the
// URL out of shared Incus config. SSH and local paths can resolve differently
// for different users even when display metadata shows the same origin.
func throwawayRepoKey(origin string, sz mode.Size) string {
	parsed, err := url.Parse(origin)
	if sz.GPU || err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(origin)))
}

func (a *App) claimIdleThrowaway(ctx context.Context, insts []instance, repoKey, ref string, sz mode.Size) string {
	if repoKey == "" {
		return ""
	}
	now := a.Now()
	for _, in := range insts {
		if !validBox.MatchString(in.Name) || in.Config[jobrun.ThrowawayRepoKey] != repoKey ||
			mode.SizeOf(in.Config).Name != sz.Name || !(keptThrowawayConfig(in, now) || stoppedIdleThrowaway(in, now)) {
			continue
		}
		expires, _ := time.Parse(time.RFC3339, in.Config[expiresKey])
		if !expires.After(now) {
			continue
		}
		// Run starts a stopped one after its setup reservation (startIfStopped).
		req := dash.ClaimThrowawayBody{RepoKey: repoKey, Size: sz.Name, Job: in.Name + "." + ref, StartStopped: true}
		status, err := a.poolPost(ctx, in.Name, "claim", req)
		switch {
		case err == nil && status == http.StatusNoContent:
			return in.Name
		case err == nil && status == http.StatusConflict:
			continue // another run or a hold took the box
		default:
			return "" // older or unreachable boxd: launch as before
		}
	}
	return ""
}

func (a *App) poolEnabled(ctx context.Context) bool {
	probe, cancel := context.WithTimeout(ctx, refusalTimeout)
	defer cancel()
	status, _, err := a.boxdDo(probe, http.MethodGet, "/api/throwaway-pool", "", nil)
	return err == nil && status == http.StatusNoContent
}

func (a *App) poolPost(ctx context.Context, box, action string, req any) (int, error) {
	status, _, err := a.poolRequest(ctx, box, action, req)
	return status, err
}

func (a *App) poolRequest(ctx context.Context, box, action string, req any) (int, []byte, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, nil, err
	}
	probe, cancel := context.WithTimeout(ctx, refusalTimeout)
	defer cancel()
	return a.boxdDo(probe, http.MethodPost, "/api/boxes/"+box+"/"+action, "application/json", bytes.NewReader(body))
}

func (a *App) evictPooled(ctx context.Context, in instance) error {
	return a.evictThroughBoxd(ctx, in, "evict-idle")
}

var errDirectEviction = errors.New("kept box eviction can use Incus directly")

func (a *App) evictKept(ctx context.Context, in instance) error {
	return a.evictThroughBoxd(ctx, in, "evict-kept")
}

func (a *App) evictThroughBoxd(ctx context.Context, in instance, action string) error {
	uid := in.Config["volatile.uuid"]
	if uid == "" {
		uid = in.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	status, body, err := a.poolRequest(ctx, in.Name, action, struct{ UID string }{uid})
	canUseIncus := action == "evict-kept" && in.Status == "Running" && in.Config[jobrun.ThrowawayStopKey] == ""
	if err != nil {
		if canUseIncus && ctx.Err() == nil {
			return errDirectEviction
		}
		return err
	}
	switch status {
	case http.StatusNoContent:
		return nil
	case http.StatusConflict:
		return errNotIdle
	case http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if canUseIncus {
			return errDirectEviction
		}
	case http.StatusNotFound:
		var legacy dash.ErrorBody
		if canUseIncus &&
			json.Unmarshal(body, &legacy) == nil && legacy.Code == dash.CodeNotFound && legacy.Error == "no such endpoint" {
			return errDirectEviction
		}
		return errNotIdle
	}
	return fmt.Errorf("boxd eviction returned HTTP %d", status)
}

// The CLI can use Incus even when boxd is unavailable. Its short reservation
// keeps cooling out, and a fresh read catches a stop that reserved first.
func (a *App) evictKeptDirect(ctx context.Context, in instance) error {
	ctx, cancel := context.WithTimeout(ctx, jobrun.EvictTTL/2)
	defer cancel()
	until := a.Now().Add(jobrun.EvictTTL).UTC()
	lease := until.Format(time.RFC3339Nano)
	err := jobrun.RetryETag(ctx, func() error {
		if !a.stillIdle(ctx, in, "") {
			return errNotIdle
		}
		_, err := a.incusOK(ctx, "config", "set", a.target(in.Name), jobrun.DirectEvictKey+"="+lease)
		return err
	})
	if err != nil {
		return err
	}
	return jobrun.RetryETag(ctx, func() error {
		if ctx.Err() != nil || !until.After(a.Now()) || !a.stillIdle(ctx, in, lease) {
			return errNotIdle
		}
		_, err := a.incusOK(ctx, "delete", a.target(in.Name), "--force")
		return err
	})
}

func (a *App) poolExpiry(ctx context.Context, box, job string, ended bool) {
	// boxd also observes the job files, so losing this hint is safe.
	a.poolPost(ctx, box, "pool-expiry", dash.PoolExpiryBody{Job: job, Ended: ended})
}
