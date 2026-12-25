# The dashboard on Cloudflare

The fleet controller (`controller/`, [controller-protocol.md](controller-protocol.md)) also
serves the dashboard's page, behind Cloudflare Access, so the page loads from anywhere and
while the PC sleeps. It shows each host's last reported state. Its controls go to the host
through the controller and run there as if pressed on the host's own page.

_Status: planned 2026-11-29 for v0.2 (#340). Tyler asked for the dashboard on Cloudflare ("I thought we
were moving the dashboard to Cloudflare?", 2026-11-28) and chose, on 2026-11-29, to ship the
view-only page first and the controls right after it, both in v0.2._

The tailnet dashboard that boxd serves stays as it is, with its live stream, logs and history.
The Cloudflare page is the one that works when the PC can't be reached.

## Phases

1. **View-only** (A). The Worker serves the page, checks Cloudflare Access, and answers
   `GET /api/state` from the cached host states. boxd doesn't change.
2. **Controls** (B). The Worker queues the page's controls per host. boxd collects them,
   runs them through its own handlers and sends back the result. The cloud-launch pause is
   kept in the controller itself.

## Hosting

- One Worker, the controller's, serves both. `/v1/*` keeps its bearer tokens. `/api/*` and
  the page are for the owner's browser.
- The page's files are `internal/dash/static`, served with Workers Static Assets
  (`"assets": {"directory": "../internal/dash/static", "run_worker_first": ["/api/*"]}`) and
  an `.assetsignore` that leaves out `static.go`. Nothing is copied and there is no build
  step, so both dashboards always serve the same page. Asset requests don't count against
  the Workers request limit.
- The URL is the `workers.dev` one unless the owner adds a custom domain.

## Login: Cloudflare Access

An Access application covers the Worker's hostname, with a policy allowing the owner's email
only, and a second application on the `v1` path with a Bypass policy, since hosts and box reach `/v1/*` with bearer tokens rather than an Access login. Access is free for up to 50 users, and its login is Cloudflare's, so we write no auth
code beyond checking its token.

Access sitting in front isn't relied on alone, since a hostname can be reached without it by
mistake. Every `/api/*` request is checked by the Worker:

- the `Cf-Access-Jwt-Assertion` header must hold a JWT signed RS256 by a key from
  `https://<ACCESS_TEAM>.cloudflareaccess.com/cdn-cgi/access/certs` (cached for an hour, and
  fetched again on an unknown `kid`);
- its `aud` must contain `ACCESS_AUD`, `iss` must be the team URL, and `exp` must be in the
  future;
- its `email` must be in `OWNERS` (comma-separated).

If `ACCESS_TEAM`, `ACCESS_AUD` or `OWNERS` isn't set, `/api/*` answers
`503 {"error":"not_configured"}`. A failed check answers 401 or 403 with the controller's error
envelope. The static page itself is public code, so it needs no check.

## Phase A: what the page reads

`GET /api/state` returns one `dash.State` built from every host's cached state:

- `machines`, `boxes` and `jobs` are the hosts' lists joined together;
- `updates` is taken from the host seen most recently;
- `now` is the controller's clock.

Two optional fields are added to `internal/dash/types.go`. boxd never sets them:

- `State.source`: `"controller"`. The page reads it to know it is on Cloudflare.
- `Machine.seenAt` (RFC 3339) and `Machine.stale` (bool, `now - seenAt > 180s`), taken from the
  host's cache entry. The page says "Last heard from 4 min ago" on a stale host. It doesn't
  call that host down: its mode, boxes and jobs are shown as last reported.

The page, when `source` is `"controller"`:

- opens no `/api/events` stream. It asks `/api/state` every 10 s while the tab is visible, and
  once more when the tab becomes visible again;
- names the copy: a line under the header says the page shows what each host last reported;
- has no logs or history yet (no R2 until #258). The job page and History say they are on the
  PC's dashboard, and link to it when the state names it.
  `GET /api/jobs/{key}` answers from the cached jobs, and `GET /api/notes` and `POST /api/notes`
  read and save the notes of the host named in `X-Agent-Box-Host` themselves, never queued for it,
  saving them as by the owner's Access email (#499); other `GET /api/*` paths answer
  `404 {"error":"not_on_controller"}`;
- in phase A, showed its controls disabled with the tip "Controls arrive with the next release".
  Phase B sends them (below); the page side is in [ui.md](ui.md#live-updates).

`/api/state` is also how the controller counts viewers: an `/api/*` request by an owner marks
"seen a viewer at T", which phase B's poll interval reads.

## Phase B: controls

### From the page to the controller

The page sends its controls as it does to boxd: the same `POST` paths and bodies, with
`X-Agent-Box: 1` and a JSON body of at most 16 KiB. On Cloudflare it also sends
`X-Agent-Box-Host: <host id>`, the controller's id for the host the control concerns (each machine in `/api/state` carries it as `controllerId`, since boxd's `controller.id` can differ from its machine ID): the machine of the box, job or
host page it was pressed on.

These are the controls. boxd has the only list of them (`commandRoutes` in
`internal/boxd/commands.go`):

```
POST /api/mode
POST /api/machine/name
POST /api/machine/updates
POST /api/machine/updates/back
POST /api/machine/history
POST /api/updates/check
POST /api/jobs/{key}/cancel
POST /api/queue/{job}/cancel
POST /api/queue/{job}/front
POST /api/boxes/{name}/delete
POST /api/boxes/{name}/extend
POST /api/boxes/{name}/claim
POST /api/boxes/{name}/evict-idle
POST /api/boxes/{name}/evict-kept
POST /api/boxes/{name}/pool-expiry
```

The Worker doesn't check the path: any `POST` under `/api/` that it doesn't answer itself is
queued as sent. One that isn't a control gets a `403` from boxd as its result, so a new control
needs adding in boxd only. The devserver has its own list, `commandPaths`, for previews.

It answers `202` with
[page-command-queued.json](protocol/controller-v1/page-command-queued.json). The page then
asks `GET /api/commands/{id}` every second, for up to 65 s
([page-command.json](protocol/controller-v1/page-command.json)): 5 s past a control's minute, so
that the controller is the one to call it expired. When `status` is `done`, it
handles `result.status` and `result.body` exactly as it would boxd's reply, so the toasts and
errors stay the same. `expired` means the host didn't collect the control in time: the toast
says the host didn't answer and nothing was done.

**A control expires 60 s after it is queued, uncollected.** A click doesn't wait in the queue
and flip the mode an hour later, when the PC wakes. A host collects only controls younger than
that, and once collected they don't expire.

### From the controller to the host

`GET /v1/hosts/{id}/commands` (`HOST_TOKEN`) returns the host's waiting controls and marks
them collected ([commands.json](protocol/controller-v1/commands.json)). Its `pollSec` sets
when the host asks next:

- 3 while an owner has made an `/api/*` request in the last 5 minutes;
- 30 otherwise.

`POST /v1/hosts/{id}/commands/{cid}/result` (`HOST_TOKEN`) sends the result back
([command-result.json](protocol/controller-v1/command-result.json)), with its body cut to
16 KiB, and answers 204. Results are kept for 10 minutes.

boxd collects controls only when its controller config has `"commands": true`. It is off by
default, because it lets a page outside the tailnet change the PC. For each control, boxd:

1. checks the path against its list, the only check it gets;
2. checks that `by` is in its `owners`, so the Access email must also be a tailnet owner;
3. runs it through `Server.Handler()` in process, as a request from loopback with
   `X-Agent-Box: 1`, `Content-Type: application/json` and the `Tailscale-User-Login` header
   set to `by`. Validation, history records and errors are then exactly the PC page's, and the
   history names the device as `cloudflare`.

A control that fails a check is answered `403` without running it. boxd's poll follows the
Publisher's backoff on errors, and never blocks boxd.

### The cloud-launch pause

The pause on cloud launches (#280, #308) lives in the controller. It is the one control that
doesn't need the PC, and the PC can be off while the cloud spends.

- `POST /api/cloud/pause` `{"paused": bool}` is answered by the Worker itself, never queued.
  `GET /api/state` carries `cloudPaused` (#308's field), plus `cloudPausedBy` and
  `cloudPausedAt`.
- `GET /v1/cloud/pause` (`CLIENT_TOKEN` or `HOST_TOKEN`) and `PUT /v1/cloud/pause` (`HOST_TOKEN`)
  read and set it ([cloud-pause.json](protocol/controller-v1/cloud-pause.json)).
- When box has a controller configured, it reads the pause before it chooses a cloud host. If
  the pause is set, or can't be read within 2 s, cloud hosts are unavailable:
  "cloud paused from the dashboard" or "can't confirm cloud launches aren't paused". It fails
  closed because the pause is about money. Without a controller, #308's pause in boxd applies
  as before.
- When boxd has a controller, its own `POST /api/cloud/pause` (the tailnet page's button)
  sets the controller's pause with `PUT /v1/cloud/pause`, so both pages show one switch. If the
  controller doesn't take it, boxd answers 502 and changes nothing. boxd also reads the pause
  with `GET /v1/fleet` (`GET /v1/cloud/pause` if that answers an error) when it starts and every minute after, so a pause pressed on the
  Cloudflare page shows on the tailnet page within a minute.
- `box cloud pause` (#303) is still the runner's own kill switch, and is unchanged.

### The tier list

The fleet's tier list (#537), host ID to priority, also lives in the controller, so it holds
while any host is off.

- `POST /api/fleet/priorities` `{"hosts": {"<id>": n}}`, with `X-Agent-Box: 1`, is answered by
  the Worker itself, never queued. It replaces the whole list, with `by` the Access email, and
  answers as `PUT /v1/fleet/priorities` does ([priorities.json](protocol/controller-v1/priorities.json)).
  The rules and limits are in [controller-protocol.md](controller-protocol.md#get-v1fleet-put-v1fleetpriorities).
- `GET /api/state` carries the list as `priorities`, left out when it can't be read, so that the
  page can't save over a list it didn't see.
- The page's Connections draws it as tiers to drag hosts between ([ui.md](ui.md), #539).
- `POST /api/hosts/{id}/off` `{"off": bool}`, with `X-Agent-Box: 1`, turns a host off or on the
  same way: answered by the Worker, `by` the Access email
  ([rules](controller-protocol.md#put-v1hostsidoff), #567). `GET /api/state` carries the hosts that
  are off as `hostsOff`, host ID to `{by, at}`, left out when there are none.
- A PC's own dashboard takes the same two `POST`s and sends them on with its host token, `by` the
  tailnet login. boxd mirrors the list and the hosts off with the pause, from `GET /v1/fleet` once a
  minute, for its own page only: it doesn't publish them back (#568).

## Request budget

Workers Free allows 100,000 requests a day. Per host:

| What | Requests a day |
|---|---|
| State pushes (15 s on change, 60 s heartbeat) | 2,000 to 3,000 |
| Control polls at 30 s | 2,900 |
| Cloud pause reads, every minute | 1,440 |
| Control polls at 3 s, for each hour a page is open | 1,200 |
| A page open, `/api/state` every 10 s, each hour | 360 |

With three hosts and a page open for four hours a day, that comes to about 29,000. `/v1/usage`
already counts them, and #308 shows that on the dashboard.

A hibernated WebSocket would push controls without polling, and needs a WebSocket client in
Go. It waits until polling causes a real problem (Tyler's simple-first rule).

## Security

- Two locks guard the controls: Access with the owner's email, then boxd's own `owners`.
  Both must allow the same email.
- The controller can only ask boxd for the controls the PC's page already offers, checked by
  boxd against its own list. Nothing runs commands, and nothing touches Windows.
- `HOST_TOKEN` is shared by all hosts, so one host could read another's controls. That is fine
  while every host is the owner's. Guest hosts (#8) will need a token for each host.
- Tokens stay out of logs, errors, state and the repo. The page never sees a token: Access
  cookies only.

## Work split

Each part was its own PR, and tests against the fixtures in
`docs/protocol/controller-v1/`:

- **Controller (JS, `controller/`).** A: assets, the Access check, `/api/state`, the viewer
  mark, `/api/jobs/{key}`. B: the control queue and expiry, `/v1/hosts/{id}/commands`, results,
  the cloud pause.
- **Page (`internal/dash`).** A: `source` and `seenAt`/`stale` in the types and fixtures, the
  controller mode in `store.js` (polling, no stream), the copy line, stale hosts, logs and
  history on the PC, controls disabled. B: `X-Agent-Box-Host`, the 202-then-poll flow, expired
  controls.
- **boxd and box (Go).** B: `controller.commands`, the poll loop, the checks, running controls
  through the handler, results; box reading the cloud pause; boxd's pause going to the
  controller. `internal/controller`'s client and `MemServer` gain the new endpoints.
