# Fleet Controller (`controller/`)

Cloudflare Worker + SQLite Durable Object implementing the [`controller-v1`](../docs/controller-protocol.md) fleet state cache. It also serves the dashboard behind Cloudflare Access ([dashboard-cloud.md](../docs/dashboard-cloud.md)): the page from `internal/dash/static`, `GET /api/state` from the cached host states, the page's controls queued for each host to collect, and the pause on cloud launches.

## Layout

- `src/index.js`: Worker entrypoint (`GET /v1/health`, bearer auth, route/ID/body-size validation, forwarding the buffered body to the `FLEET` Durable Object; the Access check on `/api/*`).
- `src/access.js`: verifies the `Cf-Access-Jwt-Assertion` token (RS256 with WebCrypto, the team's keys cached for an hour and fetched again on an unknown `kid`; `aud`, `iss`, `exp`, and `email` in `OWNERS`).
- `src/fleet.js`: `Fleet` SQLite Durable Object (`hosts`, `usage`, `meta` and `commands` tables, validates the 256 KiB-capped payload once via `JSON.parse`, stores serialized `state`, and embeds it directly on reads; marks `viewer_seen_at` on each owner `/api/*` request; queues controls, hands them to their host, keeps results and the cloud pause).
- `src/http.js`: routes and body limits.
- `src/dash.js`: joins the hosts' cached states into one `dash.State` for `GET /api/state`, and finds a job for `GET /api/jobs/{key}`.
- `wrangler.jsonc`: Worker, `FLEET` SQLite Durable Object migration and Static Assets config (no D1, KV, or R2). The assets are `../internal/dash/static`, the files boxd embeds; its `.assetsignore` leaves out the Go and its `_headers` gives the page boxd's security headers.

## Dashboard API

Every `/api/*` request needs a Cloudflare Access token for an email in `OWNERS`:

| Answer | When |
| --- | --- |
| `503 not_configured` | `ACCESS_TEAM`, `ACCESS_AUD` or `OWNERS` isn't set |
| `401 unauthorized` | no `Cf-Access-Jwt-Assertion`, or its token doesn't verify |
| `403 forbidden` | the token's email isn't in `OWNERS` |
| `200` `GET /api/state` | every host's last state joined, with `source: "controller"` and each machine's `seenAt` and `stale` |
| `200` `GET /api/jobs/{key}` | the job from a host's cached state |
| `202` `POST` a control | queued for the host in `X-Agent-Box-Host`; needs `X-Agent-Box: 1` and a JSON body of at most 16 KiB. Any `POST` the Worker has no route for counts as one, and boxd refuses those it doesn't know |
| `200` `GET /api/commands/{id}` | `queued`, `running`, `done` (with the host's `result`) or `expired` |
| `200` `POST /api/cloud/pause` | sets the pause on cloud launches, `by` the Access email |
| `200` `POST /api/hosts/{id}/off` | turns a host off or on for every laptop, `by` the Access email |
| `404 not_on_controller` | a job no host reported lately, and any other `/api/*` path that isn't a `POST` |

Hosts collect controls with `GET /v1/hosts/{id}/commands` and answer them with `POST /v1/hosts/{id}/commands/{cid}/result`; boxd reads and sets the pause with `/v1/cloud/pause` ([controller-protocol.md](../docs/controller-protocol.md)).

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
npx wrangler deploy --keep-vars
```

`--keep-vars` keeps the Worker's existing vars. Without it, `wrangler deploy` deletes every var the deployed `wrangler.jsonc` doesn't name. The committed one names none, so a later deploy from this checkout would drop `ACCESS_TEAM` or `OWNERS` set as vars in Cloudflare's dashboard, and the dashboard would answer `503 not_configured`. Secrets survive any deploy.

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
