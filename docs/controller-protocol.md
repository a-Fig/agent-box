# Fleet Controller Protocol (`controller-v1`)

`controller-v1` is the HTTP+JSON contract for the lightweight cloud state cache (Cloudflare Worker + Durable Object SQLite) that lets `box` and `box app` see a host's last known dashboard state when the host itself is asleep or unreachable.

The dashboard on Cloudflare (#340) adds `/api/*` for the owner's browser and `/v1/hosts/{id}/commands` and `/v1/cloud/pause`: see [dashboard-cloud.md](dashboard-cloud.md).

Golden fixtures live under [`docs/protocol/controller-v1/`](protocol/controller-v1/).

_Status: frozen v1 contract (2026-11-27), tracking #276, #277, #278, and #280._

## Who serves it: the fleet manager

The fleet manager is whichever server answers `controller-v1` for a fleet. It is either the
Cloudflare Worker (`controller/`, set up with `box setup cloudflare`) or a host's own boxd (#357,
2026-12-09). Hosts and box only need its URL and tokens, so they work the same with either one.

On a host, boxd serves `/v1/*` from `internal/controller`'s `MemServer` when `boxd.json` has a
`manager` key:

```json
"manager": {
  "host_token_file": "/etc/agent-box/controller-host-token",
  "client_token_file": "/etc/agent-box/controller-client-token"
}
```

- `/v1/*` is checked against the bearer tokens, not boxd's tailnet owner list, because hosts
  push with `HOST_TOKEN`. Everything else stays behind the owner list.
- It's reached at the host's `tailscale serve` address (`https://<host>.<tailnet>.ts.net`), so
  only the tailnet can use it. Modal and guest hosts outside the tailnet can't.
- The manager's own boxd publishes to it over loopback (`"url": "http://127.0.0.1:7766"`).
- Only the cloud pause, host notes, the tier list, which hosts are off, cloud hosts' limits and spend, and the
  fleet's queue are written to disk (`cloud-pause.json`, `notes.json`, `priorities.json`,
  `hosts-off.json`, `limits.json`, `spend.json` and `queue.json` in `/var/lib/agent-box`, the one place boxd can write: `ProtectSystem=strict`). The
  last four are read and written as the pause's is, and one that can't be read makes `GET /v1/fleet` answer `500`, never an
  empty list. Host states
  are kept in memory. A notes file that can't be read answers `500` to every notes route, and
  one that can't be written answers a write `500` and leaves the notes as they were. After the
  manager restarts, hosts push again within about five minutes, which is the publisher's longest
  backoff. If the pause file can't be read,
  `GET /v1/cloud/pause` answers `500`, which box treats as paused. If it can't be written, a
  `PUT` answers `500` and the pause doesn't change. A missing file means not paused.
- Not on a host: the dashboard's queued controls, which the tailnet makes unnecessary (the
  Worker queues them because it can't reach a host, and on the tailnet each host's own page and
  controls answer directly), and one page for every host (`/api/*` across hosts), which only
  the Worker serves. `/v1/usage` counts requests and reports a limit of 100000, which a
  host doesn't enforce. Nor cloud jobs' [kept files](#cloud-jobs-kept-files), which need R2.

[cloud.md](cloud.md#choosing-a-manager) has which manager to choose and what stops while it is
down.

Moving the manager needs no route of its own (#529). box reads `GET /v1/fleet` and
`GET /v1/notes` on the old one, or `GET /v1/cloud/pause` for the pause when `/v1/fleet` answers an
error, and writes the new one with the ordinary routes: `PUT /v1/cloud/pause` when a pause was set,
`PUT /v1/fleet/priorities` when the new one has no tier list, `PUT /v1/hosts/{id}/off` for each host
that was off, `PUT /v1/hosts/{id}/limits` for each cloud host with no limits there, and for each host with no notes there, `PUT
/v1/hosts/{id}/notes` at revision 0 when it has prose, then `POST /v1/hosts/{id}/notes/log` per
spec author and per log entry. Host states, the request count, queued commands, cloud hosts' spend and the fleet's queue stay behind.
[cloud.md](cloud.md#moving-the-manager) has the steps.

## Conventions

- **Protocol version:** `1` (reported by `GET /v1/health`).
- **Timestamps:** RFC 3339 UTC (`Z` suffix), matching [`internal/dash/types.go`](../internal/dash/types.go).
- **Host IDs:** `id` must match `^[a-z0-9-]{1,40}$`.
- **Body size limit:** `PUT /v1/hosts/{id}/state` rejects bodies over `256 KiB` (`262144` bytes) with `413`.
- **Storage:** The Durable Object parses the body once to check the envelope, and stores `state` re-serialized in SQLite without reading its `dash.State` fields. A ~245 KB body takes 1.4–2.8 ms of CPU, under the 10 ms cap (Opus review, 2026-11-29).

## Authentication

Endpoints other than `GET /v1/health` require:

```http
Authorization: Bearer <token>
```

Tokens are validated with constant-time comparison:

- **`HOST_TOKEN`**: authorizes host state writes (`PUT /v1/hosts/{id}/state`), collecting and answering controls (`/v1/hosts/{id}/commands`), setting the cloud pause (`PUT /v1/cloud/pause`) and the tier list (`PUT /v1/fleet/priorities`), turning a host off or on (`PUT /v1/hosts/{id}/off`) setting a cloud host's limits (`PUT /v1/hosts/{id}/limits`) and moving a run to the front of the queue (`POST /v1/queue/{job}/front`): agents hold the client token, and these decide where paid runs go and what they may cost.
- **`CLIENT_TOKEN`**: authorizes client reads (`GET /v1/hosts`, `GET /v1/usage`) and its two kinds of write: host notes (`PUT /v1/hosts/{id}/notes`, `POST /v1/hosts/{id}/notes/log`) and joining [the fleet's queue](#the-fleets-queue) (`POST /v1/queue`).
- **Either token** reads the cloud pause (`GET /v1/cloud/pause`), the fleet (`GET /v1/fleet`) and host notes (`GET /v1/notes`, `GET /v1/hosts/{id}/notes`), and follows a ticket that is in the queue (its other routes): box does for the runs on its own computer, a PC's boxd for those in its own queue (#850).

A missing or invalid token receives `401` (`unauthorized`); presenting a token without the required role (e.g. `CLIENT_TOKEN` on `PUT`) receives `403` (`forbidden`).

## Error Envelope

Non-2xx JSON responses use the same error envelope as `runner-v1`:

```json
{
  "error": "<code>",
  "message": "<human text>"
}
```

| HTTP status | `error` code | Meaning | Fixture |
| --- | --- | --- | --- |
| `400` | `bad_request` | Invalid host ID, malformed JSON, or missing required envelope fields | — |
| `401` | `unauthorized` | Missing or invalid `Authorization: Bearer` token | [`error-unauthorized.json`](protocol/controller-v1/error-unauthorized.json) |
| `403` | `forbidden` | Token lacks permission for this endpoint (e.g. client token on host write) | — |
| `404` | `not_found` | Unknown route, or a control this host didn't collect | — |
| `405` | `method_not_allowed` | Known route, other method; `Allow` lists the ones it takes | — |
| `409` | `conflict` | A notes `PUT` from a revision that's no longer current | — |
| `409` | `cap`, `busy` | A cloud run's `start`: the host is at its monthly cap, or runs all the jobs it may at once | — |
| `409` | `already_kept` | A second upload of a cloud job's [kept files](#cloud-jobs-kept-files) | — |
| `411` | `length_required` | An upload of kept files without its `Content-Length` | — |
| `413` | `too_large` | Request body over the route's limit (`262144` bytes for a state push) | [`error-too-large.json`](protocol/controller-v1/error-too-large.json) |
| `501` | `no_bucket` | The controller has no R2 bucket for kept files | — |
| `500` | `internal` | A manager on a host can't read or save its cloud pause, notes, priorities or off file. The Worker has no such answer: if a setting it saved can't be read, the request fails with Cloudflare's own error page, which isn't JSON | — |

The dashboard's `/api/*` on the same Worker ([dashboard-cloud.md](dashboard-cloud.md)) is checked with Cloudflare Access instead of bearer tokens, and adds `503` `not_configured` (Access isn't set up) and `404` `not_on_controller` (a boxd path the controller doesn't answer, unless it is a `POST`: that is queued as a control). Its controls are in [The dashboard's controls](#the-dashboards-controls) below.

## Endpoints

### `GET /v1/health`

Unauthenticated liveness and protocol check.

- **Auth:** none
- **Response:** `200 OK`, [`health.json`](protocol/controller-v1/health.json): `{"ok": true, "protocol": 1}`

### `PUT /v1/hosts/{id}/state`

Pushes a host's latest trimmed `dash.State` (`State` in [`internal/dash/types.go`](../internal/dash/types.go)).

- **Auth:** `HOST_TOKEN`
- **Path param:** `id` matching `^[a-z0-9-]{1,40}$`
- **Body limit:** `262144` bytes (`256 KiB`); larger payloads receive `413` ([`error-too-large.json`](protocol/controller-v1/error-too-large.json)).
- **Request:** JSON matching [`put-state.json`](protocol/controller-v1/put-state.json):
  - `id` (`string`): host ID (must match `{id}` path parameter)
  - `name` (`string`): human-readable host name
  - `seq` (`int64`): monotonically increasing per-process sequence number
  - `sentAt` (`string`): RFC 3339 UTC timestamp when `boxd` sent the snapshot
  - `state` (`dash.State`): exact `dash.State` JSON (`machines`, `boxes`, `jobs`, `queue`, `updates`, `now`), with `jobs` trimmed to all currently running/paused/queued jobs plus at most the last `20` finished jobs so payloads stay compact. `boxd` masks secrets in each job's command, reason and tail first, as its history does ([ui.md](ui.md)).
- **Response:** `204 No Content` (empty body).

### `GET /v1/hosts`

Returns the latest cached state for all registered hosts.

- **Auth:** `CLIENT_TOKEN`
- **Response:** `200 OK`, [`hosts.json`](protocol/controller-v1/hosts.json):
  - `now` (`string`): controller server RFC 3339 UTC timestamp
  - `hosts` (`[]object`):
    - `id` (`string`): host ID
    - `name` (`string`): host display name
    - `seenAt` (`string`): RFC 3339 UTC timestamp when the controller stored this snapshot
    - `stale` (`bool`): `true` when `now - seenAt > 180s`
    - `state` (`dash.State`): raw `dash.State` JSON last uploaded by the host

### `GET /v1/usage`

Returns daily controller request usage against the free-tier budget.

- **Auth:** `CLIENT_TOKEN`
- **Response:** `200 OK`, [`usage.json`](protocol/controller-v1/usage.json):
  - `day` (`string`): UTC date `YYYY-MM-DD`
  - `requests` (`int`): requests that reached the Durable Object today. Health checks and requests the Worker refuses itself (401, 403, 404, 405, 413) aren't counted, though Cloudflare counts them against the 100k/day too. Durable Object SQLite on Free also allows 100k rows written a day; each `PUT` writes about 2 rows and each read 1, so on a busy fleet that limit comes first.
  - `limit` (`int`): daily request ceiling (e.g. `100000`)
  - A control poll that finds nothing writes no row: it is held in the Durable Object's memory and added with the next request that writes. If the object is evicted in between, those polls go uncounted.
  - A run waiting in the queue writes about 2 rows a minute while its computer asks about it, so that a reload of the object doesn't make a run nobody asks about look awake (#866).

### `GET /v1/hosts/{id}/commands`

Returns the host's waiting controls and marks them collected, so each is handed out once.

- **Auth:** `HOST_TOKEN`
- **Response:** `200 OK`, [`commands.json`](protocol/controller-v1/commands.json):
  - `pollSec` (`int`): when to ask next: `3` while an owner has made an `/api/*` request in the last 5 minutes, else `30`.
  - `commands` (`[]object`), in queue order: `id`, `method` (`POST`), `path` (the boxd API path as the page sent it, which the host has to check), `body` (the page's JSON), `by` (the owner's verified Access email), `createdAt`.
- Only controls queued for this `{id}`, uncollected, and at most 60 s old. Once collected a control doesn't expire.

### `POST /v1/hosts/{id}/commands/{cid}/result`

boxd's reply to a control it collected.

- **Auth:** `HOST_TOKEN`
- **Request:** [`command-result.json`](protocol/controller-v1/command-result.json): `status` (`int`, 100–599) and an optional `body` (any JSON value, at most `16384` bytes encoded; boxd sends a reply that isn't JSON, or doesn't fit, as a JSON string cut to fit). The whole request is at most `17408` bytes.
- **Response:** `204 No Content`. `404` `not_found` when `{cid}` isn't a control this `{id}` collected; `413` when the body is over the limit. A second result replaces the first.

### `GET /v1/cloud/pause`, `PUT /v1/cloud/pause`

The pause on cloud launches, kept in the controller (`meta` key `cloud_pause`).

- **Auth:** `GET` takes either token; `PUT` takes `HOST_TOKEN`.
- **`PUT` request:** `{"paused": bool, "by": "<email>"}` (`by` optional), at most `4096` bytes.
- **Response:** `200 OK`, [`cloud-pause.json`](protocol/controller-v1/cloud-pause.json): `paused`, and `by` and `at` of the last change once someone has made one. Never set, it is `{"paused": false}`.

### `GET /v1/fleet`, `PUT /v1/fleet/priorities`

What the manager holds for the whole fleet (#537): the cloud pause and the tier list, which says
which host box tries first. The Worker keeps the list in `meta` key `priorities`, a host-run
manager in `priorities.json`.

- **Auth:** `GET` takes either token; `PUT` takes `HOST_TOKEN`, as the pause's does: agents
  hold the client token, and the list decides where paid runs go. The client token gets `403`.
- **`GET /v1/fleet` response:** `200 OK`, [`fleet.json`](protocol/controller-v1/fleet.json):
  `cloudPause` as `GET /v1/cloud/pause` answers it, `priorities`, `off` when any host is off
  ([below](#put-v1hostsidoff)), and `spend` when any cloud host's is known ([below](#post-v1hostsidspend)). If one of them can't be read it answers `500`. box reads the order from here (#538), and when the manager doesn't answer it
  uses the last list it fetched; it still reads the pause from `/v1/cloud/pause`, whose `500`
  it treats as paused. `/v1/cloud/pause` stays for older clients.
- **`PUT /v1/fleet/priorities` request:** `{"hosts": {"<id>": n}, "by": "<who>"}` replaces the
  whole list; an empty `hosts` clears it. Each key is a host ID, each value an integer from
  `-1000` to `1000`, higher first, at most `64` hosts. `by` is optional, trimmed, at most `100`
  characters. The body is at most `8192` bytes (`413`); anything else wrong is `400`.
- **Response:** `200 OK`, [`priorities.json`](protocol/controller-v1/priorities.json): `hosts`,
  and `by` and `at` (the manager's time) once someone has set it. Never set, it is
  `{"hosts": {}}`.

### `PUT /v1/hosts/{id}/off`

Turns a host off or on for every laptop (#567). box starts and queues no new run on a host that
is off; jobs already there go on. Any host ID can be off, whether or not it pushes state. The
Worker keeps them in `meta` key `hosts_off`, a host-run manager in `hosts-off.json`.

- **Auth:** `HOST_TOKEN`, as the tier list: turning a free host off can send runs to a paid one.
  The client token gets `403`.
- **Request:** `{"off": bool, "by": "<who>"}`, at most `4096` bytes. `by` is optional, trimmed, at
  most `100` characters. Only this host changes. At most `64` hosts can be off (`400`).
- **Response:** `200 OK`, [`host-off.json`](protocol/controller-v1/host-off.json): `off`, `by` and
  `at` (the manager's time).
- **Reading it:** `GET /v1/fleet` has `off`, host ID to `{by, at}`, as in
  [`fleet-off.json`](protocol/controller-v1/fleet-off.json), left out when no host is off. When the
  manager doesn't answer, box uses the last copy it read, as for the tier list. A manager from
  before #567 answers `404` to the `PUT` and never sends `off`.

### `PUT /v1/hosts/{id}/limits`

Sets a cloud host's limits, monthly cap included (#564). The manager has no runner token, so it only
keeps what the owner wants. box gives it to the runner with
[`PUT /v1/config`](runner-protocol.md#put-v1config) when it probes the host for a run, before the run
starts; a runner that refuses gets no runs until it takes them, since a lowered cap that never
arrived would go on spending. The Worker keeps them in `meta` key `host_limits`, a host-run manager in
`limits.json`.

- **Auth:** `HOST_TOKEN`, as the tier list. The client token gets `403`.
- **Request:** at least one of `capUSD` (`0` to `1000000`, `0` for no cap), `maxConcurrent` (a whole
  number, `1` to `100`), `maxTimeoutSec` (`1` to `86400`), `keepSec` (`0` to `86400`) and `spentAdjust` (#838: `month` as
  `YYYY-MM`, and `usd` from `-1000000` to `1000000`, what to add to that month's spend) and
  `queueWaitSec` (#886: `0` to `86400`), and `by`,
  optional, trimmed, at most `100` characters. A limit left out keeps its value. The body is at most
  `4096` bytes (`413`). At most `64` hosts can have limits (`400`).
- **Response:** `200 OK`, [`host-limits.json`](protocol/controller-v1/host-limits.json): every limit
  the manager holds for the host, `by` and `at` (the manager's time).
- **Reading it:** `GET /v1/fleet` has `limits`, host ID to that object, as in
  [`fleet-limits.json`](protocol/controller-v1/fleet-limits.json), left out when no host has any.
  When `GET /v1/fleet` fails, box starts no run on a cloud host, so none can miss them. A manager
  from before this answers `404` to the `PUT` and never sends `limits`.
- **`queueWaitSec`** is for any host, a PC included, and only the manager's [queue](queue.md#the-fleets-queue) uses it: how
  long a run waits before that host may take it. box doesn't give it to a runner. A manager from before
  it answers a change of it alone with `400`.

### `POST /v1/hosts/{id}/spend`

What a cloud host's month comes to, for every laptop (#874). box sends what the host's runner has counted
each time it probes the host, and the answer takes the place of the runner's own figures.
[`spend-scenario.json`](protocol/controller-v1/spend-scenario.json) shows it, and both managers are tested
against it. The Worker keeps it in the table `spend`, a host-run manager in `spend.json`.

- **Auth:** `CLIENT_TOKEN` or `HOST_TOKEN`: every laptop that starts cloud runs has to report.
- **Request:** `source` (who counted: `runner`, or an ID of the laptop's own where box is the
  runner), `month` (`YYYY-MM`) and `spentUSD` (the ended jobs of the whole month, without the owner's
  correction). Optional: `laptop` (its name), `whole` (the source counts every laptop's jobs),
  `adjustUSD` (a correction the runner has itself, used in a month the owner set none for here),
  `running` (jobs it knows of that `spentUSD` doesn't have yet), `capUSD` and `maxConcurrent` (the runner's own, used where the
  owner set none), and `jobs` (tickets of ended jobs that `spentUSD` has; at most `100`).
- **Response:** `200 OK`: `month`, `spentUSD` (with the correction, never below 0), `runningUSD`, `adjustUSD` (the
  correction), `running`, `capUSD` (`0` for no cap) and `maxConcurrent`.
- **How it adds up:** the last `spentUSD` of each source this month (a report that comes with a job's start
  was read earlier, so it can only raise it), plus jobs that ended or ran out of
  time and no source has yet, plus the queue's started tickets at `rateUSD` for each second since their start, up to
  `maxSec`. A report with `running` at `0` has all its source's jobs, so none of them stays beside it (again
  not one that comes with a start). A
  report for another month changes no figure.
- **Reading it:** `GET /v1/fleet` has `spend`, host ID to that answer. A manager from before this answers
  `404`, and box then goes by the runner's own count. On any other failure box starts no run there.

### The fleet's queue

One line of the runs that want a host (#844, 2026-12-26). [queue.md](queue.md#the-fleets-queue) has the rules,
and [`queue-scenario.json`](protocol/controller-v1/queue-scenario.json) shows each route: boxd's
`MemServer` (`internal/controller/queue.go`) and the Worker (`controller/src/queue.js`) are both
tested against it. The Worker keeps the tickets in the table `tickets`, a host-run manager in
`queue.json`.

A ticket's `state` is `waiting`; `reserved`, with the `host` kept for it `until` a time; `started`; or
`gone`, when the manager has no such ticket. `why` says what a waiting one waits for: `full`,
`gpu-busy`, `mypc`, `off`, `paused`, `offline`, `cap` or `busy` (the cloud host is at its monthly cap, or at
its jobs at once), `queue-wait` (the host's `queueWaitSec` isn't over), or the word box gave with a release.

- **`POST /v1/queue`** joins the line: `job` (`<repo's box>.<id>`), `size`, `agent`, `hosts` (`id`,
  `priority`, `cloud`, `overflow`), and optionally `sizeSet`, `gpu`, `reuse`, `timeoutSec` and
  `noWait`. It never has the code, command or environment. The answer is where the ticket stands,
  often `reserved` at once. Sending the same `job` again changes nothing. At most `200` tickets.
- **`POST /v1/queue/check`** `{"jobs": [...]}` answers for each, gives it its turn if it has come, and
  renews a reservation for another minute. A ticket nobody checks for a minute misses its turns.
- **`POST /v1/queue/{job}/start`** `{"host"}`, right before the command starts. `409` means the
  reservation ran out, so the run must not start. For a cloud host it also checks the monthly cap and the
  jobs at once (`409` `cap` or `busy`) and counts the job, all in this one request. A host refused for either is
  left out of the line until something changes, and offered again 15 minutes after its last report, since its runner's own cap may have been raised. box adds `spend`: a
  [report](#post-v1hostsidspend) with `rateUSD`, what the job costs a second (at most `1`), and `maxSec`, the
  longest it can. Without it, as from an older box, the job counts at $1.50 an hour, or $2.50 with a GPU.
- **`POST /v1/queue/{job}/release`** `{"host", "why", "unfit", "retrySec"}`: the host didn't take it.
  `unfit` takes the host off this ticket; otherwise no ticket goes there for `retrySec`, or two
  minutes, unless the host reports or a run there ends first. With `why` `busy` from an overflow host that
  holds only for runs of that size or larger (#910). The answer is the ticket's next turn.
- **`DELETE /v1/queue/{job}`**: the run was cancelled or ended. With `HOST_TOKEN` a run that started
  is a `409`, since a page cancels it on its host; a boxd whose own run ended adds `?ended=1`.
- **`POST /v1/queue/{job}/front`** `{"by"}` moves it to the front.
- **Reading it:** `GET /v1/fleet` has `queue`, the waiting and reserved tickets in line order
  (`dash.Ticket`), left out when empty. A manager from before this answers `404` to these routes, and
  box then picks a host itself.

### Host notes

What box's numbers don't say about a host (#478): prose the owner writes, short structured specs, and a log of dated observations. They live on the manager so they can be read while the host is down, and any host ID can have them, including hosts that never push state (Modal, the laptop). boxd's `MemServer` (`internal/controller/notes.go`) and the Worker (`controller/src/notes.js`) apply the same rules, and both are tested against [`notes-scenario.json`](protocol/controller-v1/notes-scenario.json).

A host's notes, as every notes route answers them:

- `id`, and `rev`, which goes up on every change. A host with no notes is `{"id": "...", "rev": 0}`.
- `prose`: `{text, by, at}`, the owner's free text. Left out when there is none.
- `specs`: names (`^[a-z0-9-]{1,32}$`) to `{value, by, at}`, such as `gpu` or `reliability`, at most `32` of them, each value at most `200` characters.
- `log`: `{text, by, at}` entries, oldest first, each at most `500` characters. Only the last `50` are kept, and the oldest also go when the notes would pass the size cap below, so the log never locks out the prose or a new entry. An entry that doesn't fit beside the prose and specs even with the rest of the log gone is refused (`413`), not dropped.
- `by` is who made a change, at most `100` characters. The writer names itself: an owner as `owner` or their email, an agent by its harness and thread. `at` is the manager's time, to the second.
- The prose, spec names and values, log entries and every `by` together are at most `16384` bytes (`413` `too_large`). A write's request is at most `32768` bytes.

Routes:

- **`GET /v1/notes`** (either token): `{"notes": [...]}`, every host with notes, by ID.
- **`GET /v1/hosts/{id}/notes`** (either token): one host's notes.
- **`PUT /v1/hosts/{id}/notes`** (client token): `{rev, by, prose, specs}` replaces the prose and specs: an empty or missing `prose` removes it. `rev` is the revision it was read at: if the notes changed since, `409` `conflict`, and nothing changes. A spec left out is removed. A field whose text didn't change keeps who set it and when. It adds nothing to the log, but the oldest entries go if the new prose and specs need their room.
- **`POST /v1/hosts/{id}/notes/log`** (client token): `{by, text, specs}` appends `text` to the log, sets `specs` (an empty value removes one), or both. It needs no `rev` and never changes the prose. This is the write agents get.
- A host's token reads notes but can't write them (`403`). The client token is the one box on the laptop holds, for the owner and for agents alike, so the manager can't tell them apart: what limits agents is that box gives them only the append, and every change records `by`.

### The dashboard's controls

Behind the Access check, for an owner (fixtures [`page-command-queued.json`](protocol/controller-v1/page-command-queued.json), [`page-command.json`](protocol/controller-v1/page-command.json)):

- Any `POST` under `/api/` that isn't one of the Worker's own routes is queued as a control, its path unchecked. boxd has the list of controls ([dashboard-cloud.md](dashboard-cloud.md#from-the-page-to-the-controller)) and answers `403` to any other. It needs `X-Agent-Box: 1` (else `403`), `X-Agent-Box-Host` naming a host that has pushed state (else `400`), and a JSON body of at most `16384` bytes (`400`, `413`). It is answered `202` with `{"id": "c-…", "status": "queued"}`. Another method on such a path is `404` `not_on_controller`.
- `GET /api/commands/{id}`: `id`, `host`, `createdAt`, and `status`: `queued`, `running` (collected), `done` (with `result` as the host sent it) or `expired` (uncollected 60 s after it was queued). `404` once it is gone.
- `POST /api/cloud/pause` `{"paused": bool}`, with `X-Agent-Box: 1`, sets the pause with `by` the Access email, and answers as `GET /v1/cloud/pause`. `GET /api/state` carries `cloudPaused`, and `cloudPausedBy` and `cloudPausedAt` once it has been set.
- `POST /api/fleet/priorities` `{"hosts": {...}}`, with `X-Agent-Box: 1`, replaces the tier list with `by` the Access email, under the same rules as `PUT /v1/fleet/priorities`, and answers as it does.
- `POST /api/hosts/{id}/off` `{"off": bool}`, with `X-Agent-Box: 1`, turns a host off or on with `by` the Access email, under the same rules as `PUT /v1/hosts/{id}/off`, and answers as it does.
- `POST /api/fleet/queue/{job}/front` and `/cancel`, with `X-Agent-Box: 1`, move a waiting run to the front, with `by` the Access email, or take it off.
- `POST /api/hosts/{id}/limits`, with `X-Agent-Box: 1`, sets a cloud host's limits with `by` the Access email, under the same rules as `PUT /v1/hosts/{id}/limits`, and answers as it does.
- Controls are deleted 10 minutes after they were queued, or after their result came if that is later. The deletion runs when a control is queued, the only thing that adds rows.

### Cloud jobs' kept files

`/v1/kept/{job}` holds the archive of what a cloud job kept (#855), in the R2 bucket bound as `KEPT`.
`{job}` is the job's ID on its runner. Without the bucket these routes answer `501` `no_bucket`, and
`GET /v1/fleet` has no `keptFiles`; with it, `keptFiles` is `true`
([`fleet-kept.json`](protocol/controller-v1/fleet-kept.json)). The manager on a host has neither.

- **`POST`**, `CLIENT_TOKEN`: `{"keepSec": 172800}` (1 to 604800) answers `{"path": "…"}`, which
  after the controller's URL is the address the job uploads to. It is signed, works for 25 hours, and fixes the job and how long the files last.
- **`PUT`** to that address, no token: the gzipped tar, with a `Content-Length` of at most 64 MiB
  (`411` without one, `413` over it). `201` with `{"until": "…"}`. A second upload answers `409`
  `already_kept` and changes nothing, so a client that lost the first answer can retry. An address that
  was changed or has expired answers `403`.
- **`GET`**, `CLIENT_TOKEN`: the archive (`application/gzip`), with `X-Box-Kept-Until`. `404` once it has
  expired, or when the job kept nothing. An hourly cron deletes expired archives.

## Push & Read Cadence

- **Host pushes (`boxd`):** `boxd` pushes to `PUT /v1/hosts/{id}/state` on state change at most once every `15s`, plus a `60s` heartbeat when idle (~2k–3k requests/day per host).
- **Failure backoff:** Failed `PUT` attempts back off starting at `60s` up to `5m` (`300s`).
- **Waiting runs:** each computer with a run in the fleet's queue sends one `POST /v1/queue/check` every 15s, however many it has there. A check that changes nothing writes no row, but for the time each waiting run was last asked about, saved about twice a minute. A run that never waits costs four requests.
- **Client reads (`box`, `box app`, `box ui`):** Clients only query `GET /v1/hosts` when a host is unreachable directly over the tailnet, keeping steady-state controller traffic low.
