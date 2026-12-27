# Fleet Controller (`controller/`)

Cloudflare Worker + SQLite Durable Object implementing the [`controller-v1`](../docs/controller-protocol.md) fleet state cache. It also serves the dashboard behind Cloudflare Access ([dashboard-cloud.md](../docs/dashboard-cloud.md)): the page from `internal/dash/static`, `GET /api/state` from the cached host states, the page's controls queued for each host to collect, and the pause on cloud launches. Files that cloud jobs keep go through it to an R2 bucket.

## Local Tests

Requires Node 22+ (uses built-in `node:test` and `node:sqlite`, zero `npm ci` dependencies):

```sh
node --test controller/test/*.test.mjs
```

## Deploy

From `controller/`:

```sh
npm install   # wrangler is pinned in package.json; there is no lockfile
npx wrangler secret put HOST_TOKEN
npx wrangler secret put CLIENT_TOKEN
npx wrangler secret put ACCESS_AUD
npx wrangler secret put ACCESS_TEAM
npx wrangler secret put OWNERS
npx wrangler r2 bucket create agent-box-kept
npx wrangler deploy --keep-vars
```

`--keep-vars` keeps the Worker's existing vars. Without it, `wrangler deploy` deletes every var the deployed `wrangler.jsonc` doesn't name. The committed one names none, so a later deploy from this checkout would drop `ACCESS_TEAM` or `OWNERS` set as vars in Cloudflare's dashboard, and the dashboard would answer `503 not_configured`. Secrets survive any deploy.

The bucket holds [files cloud jobs keep](../docs/cloud.md#files-cloud-runs-keep). On an account without R2, take `r2_buckets` and `triggers` out of `wrangler.jsonc` before deploying, as `box setup cloudflare` does. The cron is one of the five a Workers Free account gets (2026-12-26).

The dashboard needs a Cloudflare Access application first (Zero Trust → Access → Applications → Self-hosted), covering the Worker's hostname (its `workers.dev` one, or a custom domain), with a policy that allows the owner's email only. Then add a second Access application for the same hostname with the path `v1`, and a **Bypass** policy for Everyone: hosts and `box` reach `/v1/*` with bearer tokens, not an Access login, and without the bypass Access sends their requests to its login page and every host's pushes stop. (Access picks the application with the most specific path, so `/v1/*` gets the bypass and everything else the login.)

The first application's settings:

- `ACCESS_AUD` is the application's Audience (AUD) tag, from its overview.
- `ACCESS_TEAM` is the Zero Trust team name: `myteam` in `myteam.cloudflareaccess.com`.
- `OWNERS` is the emails allowed in, comma-separated, like `owner@example.com`. They should match the Access policy.

`ACCESS_TEAM` and `OWNERS` aren't secret, so they can be `vars` in a local, uncommitted `wrangler.jsonc` instead; this repo is public, so the committed one names no team or email. Until all three are set, `/api/*` answers `503 not_configured`, and the page loads but has no data.

Check bundle validity without deploying:

```sh
npx wrangler deploy --dry-run
```
