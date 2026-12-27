# Cloud Runner Protocol (`runner-v1`)

`runner-v1` is the HTTP+JSON contract between the `box` CLI / fleet dispatcher and a cloud runner: a remote one (Modal's), or [one inside `box`](#a-runner-inside-box) for a sandbox service. The Go client stays backend-agnostic: it speaks only this protocol and reads opaque auth headers from the host's token file.

Golden fixtures live under [`docs/protocol/runner-v1/`](protocol/runner-v1/).

_Status: frozen v1 contract (2026-11-27), tracking #276, #277, #278, and #280._

## Conventions

- **Protocol version:** `1` (reported by `GET /v1/probe`).
- **Timestamps:** RFC 3339 UTC (`Z` suffix), matching [`internal/dash/types.go`](../internal/dash/types.go). Nullable timestamps are `null` in JSON when unset.
- **Job IDs:** Bare IDs of the form `<repo>.<ref>` accepted by `validJob` (`^[a-z][a-z0-9-]*\.[0-9]{8}-[0-9]{6}-[0-9a-f]+$`, [`cmd/box/box.go`](../cmd/box/box.go)), where `<repo>` satisfies `validBox` (`^[a-z][a-z0-9-]{0,62}$`) and `<ref>` is `YYYYMMDD-HHMMSS-<hex>`. The client chooses `id` before submission so retries are idempotent; fleet qualification (`h1-<tag>~<bare>`, [`cmd/box/job_identity.go`](../cmd/box/job_identity.go)) stays client-side and is never sent on the wire.
- **Sizes:** `mini`, `small`, `medium`, `large`, `gpu` from [`internal/mode/size.go`](../internal/mode/size.go).

## Authentication

Every request carries the extra headers from the host's local token file:

```json
{
  "headers": {
    "Modal-Key": "<key>",
    "Modal-Secret": "<secret>"
  }
}
```

The Go client reads the `headers` map verbatim from the token file and sends every entry on each HTTP request. Backend-specific header names (such as `Modal-Key` / `Modal-Secret`) never appear in Go source code.

## Error Envelope

Non-2xx JSON responses use a uniform error envelope:

```json
{
  "error": "<code>",
  "message": "<human text>"
}
```

| HTTP status | `error` code | Client behavior | Fixture |
| --- | --- | --- | --- |
| `400` | `invalid` | Bad request / malformed spec; exit code `2` (no host fallback) | — |
| `400` | `timeout_cap` | Requested `timeoutSec` exceeds runner `maxTimeoutSec`; exit code `2` | — |
| `401` | `unauthorized` | Invalid or missing auth headers | — |
| `402` | `budget` | Monthly `capUSD` reached; fleet turn-away to next host | [`error-budget.json`](protocol/runner-v1/error-budget.json) |
| `404` | `not_found` | Unknown job ID | — |
| `409` | `busy` | Runner at `maxConcurrent`; fleet turn-away to next host | [`error-busy.json`](protocol/runner-v1/error-busy.json) |
| `409` | `gone` | Sandbox no longer kept (`keepSec` expired or `function` mode); `pull` unavailable | [`error-gone.json`](protocol/runner-v1/error-gone.json) |
| `423` | `paused` | Runner paused (`POST /v1/pause`); fleet turn-away to next host | [`error-paused.json`](protocol/runner-v1/error-paused.json) |
| `303` | — | On a submission: `box` never follows the redirect, and asks for the job by ID for up to 2 minutes; if it doesn't turn up, that is an unconfirmed submission | — |
| `408` / `5xx` / network | — | On a submission: `408` and `5xx` make `box` look the job up; not found, or a network error, is an unconfirmed submission: **do not** retry on another host. While following a job: `408` and `5xx` are retried for up to 2 minutes, or 10 seconds for the last log read once the job has ended | — |

## A runner inside `box`

A sandbox service such as Daytona rents Linux machines and has nowhere to host a runner, so for it
`sandboxHost` (`cmd/box/sandbox_host.go`) answers this protocol inside the `box` process, and the
client code above it is the same as for Modal (#771).

- **State** is `cloud/<host>/` in the state directory beside box's job files: the limits, the pause,
  each job with its cost, and ended jobs' logs. A lock file orders the `box` processes that share it.
  With a fleet manager, that adds up every computer's spend and jobs and checks the cap (#874); `source`
  there is this computer's ID in its count.
- **The job** runs under a script in the sandbox that writes its log, report and exit code to files.
  Any `box` process can read them, so none has to stay. Each sandbox has a time limit at the service,
  set before the job starts, which deletes it if no `box` comes back.
- **A service** is a `sandboxProvider` (create, delete, run a command, copy a file) and an entry in
  `sandboxKinds` (`cmd/box/sandbox_kinds.go`), which gives it a `box setup` command and a place on the
  Connections page. The image is `provision/sandbox/toolchain.sh`, shared by all of them.
- **Two more errors**: `424 provider` when the service refused something, with its own message, and
  `502 unavailable` when it couldn't be reached.

## Endpoints

### `GET /v1/probe`

Reports runner availability, supported sizes, concurrency, pause state, timeout cap, and monthly budget status.

- **Response:** `200 OK`, [`probe.json`](protocol/runner-v1/probe.json)
  - `protocol` (`int`): `1`
  - `sizes` (`[]string`): supported sizes (subset of `mini`, `small`, `medium`, `large`, `gpu`)
  - `running` (`int`): active jobs count
  - `maxConcurrent` (`int`): configured concurrency ceiling
  - `paused` (`bool`): whether new submissions are turned away (`423 paused`)
  - `maxTimeoutSec` (`int`): maximum allowed `timeoutSec`
  - `keepSec` (`int`, optional): how long a sandbox is kept after its job; a runner from before 2026-12-26 leaves it out
  - `spentAdjust` (`object`, optional): the correction in `spentUSD`, as `PUT /v1/config` has it; a runner from before #838 leaves it out
  - `budget` (`object`):
    - `month` (`string`): `YYYY-MM`
    - `spentUSD` (`number`): settled spend this month, with this month's `spentAdjust` in it and never below 0: what is left of a negative one comes off `runningUSD`
    - `runningUSD` (`number`): estimated accrued spend for active jobs
    - `capUSD` (`number`): configured monthly cap
    - `creditUSD` (`number`): remaining or monthly credit reference
    - `warnAt` (`number`): warning threshold fraction (e.g. `0.75`)
    - `settledUSD` (`number`, optional): `spentUSD` without the correction, from [box as the runner](#a-runner-inside-box)

With a fleet manager that counts spend, box reports these figures to it and goes by its answer (#874,
[controller-protocol.md](controller-protocol.md#post-v1hostsidspend)).

### `POST /v1/history`

Optional: which of a repo's commits the runner has, so that a submission can leave them out (#876). `box` asks before sending a bundle of 1 MiB or more, about the last 1,000 commits of the worktree's `HEAD`. Any answer but a `200` that names some gets the full bundle, so a runner without this endpoint works as before.

- **Request:** `{"key": "<historyKey>", "commits": ["<commit>", ...]}`
- **Response:** `200 OK`, `{"have": ["<commit>", ...]}`: those the runner has, with all the commits before them.

Modal's runner keeps each repo's commits in a bare git repo on its Volume, `_history/<historyKey>.git`. The job's own container puts what is missing back into the bundle before the checkout, and adds what a large bundle brought. If a history is deleted between the question and the job, the job is `lost` and its log says to run it again. The next full bundle starts the history over.

For Daytona, `box` answers from what this computer's last job of that repo found in the history, since only a sandbox can look ([cloud.md](cloud.md#repo-history-on-a-daytona-volume)). If the commits are gone by the time the job starts, the submission gets a `409` and `box` forgets them.

### `POST /v1/jobs`

Submits a job for execution. Uses `multipart/form-data` with two parts:

1. `spec` (`application/json`): job specification matching [`job-spec.json`](protocol/runner-v1/job-spec.json):
   - `id` (`string`): client-chosen bare job ID (`<repo>.<ref>`)
   - `repo` (`string`): repository/box name (`validBox`)
   - `ref` (`string`): bundle ref suffix (`YYYYMMDD-HHMMSS-<hex>`); commit lives at `refs/agent-box/<ref>` in the bundle
   - `cmd` (`[]string`): command argv (one string runs via shell, matching `box run`)
   - `env` (`map[string]string`): environment variables
   - `timeoutSec` (`int`): run timeout in seconds; `0` selects the runner's `maxTimeoutSec`
   - `size` (`string`): one of `mini`, `small`, `medium`, `large`, `gpu`. A GPU run is always `gpu`, whatever size it asked for (#748)
   - `reason` (`string`): agent's reason for running remotely
   - `source` (`dash.SourceRevision`): exact JSON fields `commit`, `dirty`, `snapshotCommit` from [`internal/dash/types.go`](../internal/dash/types.go)
   - `reportCmd` (`string,omitempty`): bash that the runner runs in the checkout once the command ends or times out, for at most 10 seconds; what it prints comes back as the job's `report`. `box` sends the script that cuts the job's test reports down for the [failure digest](DESIGN.md#failure-digest), its output packed with gzip and base64 (#719). In sandbox mode without `keepSec`, the sandbox can end with the job's timeout before this runs, and then there is no `report`. A runner from before this ignores it, and its jobs have no digest
   - `historyKey` (`string,omitempty`): which repo this is, the SHA-256 of its origin's URL. A runner that keeps history adds the commits of a bundle of 1 MiB or more to that repo's, all but the snapshot. Left out for a repo without an origin; other runners ignore it
   - `counted` (`bool`, optional): the fleet manager has checked the cap and jobs at once. Sent only to [box as the runner](#a-runner-inside-box), which then skips its own check of both, but takes no job at a cap of `0`. Modal's runner always checks its own
2. `bundle` (`application/octet-stream`): `git bundle` bytes containing the worktree snapshot at `refs/agent-box/<ref>`. It may leave out commits the runner said it has (`POST /v1/history`).

- **Responses:**
  - `201 Created`: new job accepted, returning `{"id": "<id>", "state": "queued"}` ([`job-queued.json`](protocol/runner-v1/job-queued.json)).
  - `200 OK`: duplicate `id` (idempotent retry); returns the existing Job object (`{"id", "state", ...}`). [box as the runner](#a-runner-inside-box) starts a job it turned away anew, with `201`.
  - `402 budget` / `409 busy` / `423 paused`: fleet turns away to the next configured host (and exits `75` if all hosts turn away).
  - `400 invalid` / `400 timeout_cap`: client error; `box` exits with code `2` without falling back.
  - `303`: Modal's proxy sends it when a request, its upload included, has taken [over 150 seconds](https://modal.com/docs/guide/webhook-timeouts), and the runner goes on with the request. Four such jobs started 6 to 7 seconds after it (2026-12-26, #876), so `box` keeps asking `GET /v1/jobs/{id}` for up to 2 minutes and follows the job once it is there. It doesn't follow the redirect, which would send the auth headers on. A refusal (`402`, `409`, `423`, `400`) behind a 303 can't be seen, so it ends as a job that never turned up.
  - Network error, `408` or `5xx`: the job may already be queued or running on this runner, so `box` **does not** retry on another host. After `408` or `5xx` it asks `GET /v1/jobs/{id}` and follows the job if it is there and not `lost`; otherwise it returns an unconfirmed-submission error. A proxy in front of the runner can answer these too, with no error envelope (seen on Modal, 2026-12-22, #635). Same-runner retries with the identical `id` are safe via `200 OK` deduplication.

### `GET /v1/jobs?limit=20`

Lists recent jobs, newest first.

- **Query:** `limit` (`int`, default `20`).
- **Response:** `200 OK`, `{"jobs": [Job, ...]}` ([`job-list.json`](protocol/runner-v1/job-list.json)).

### `GET /v1/jobs/{id}?wait=25`

Fetches a single job, with optional long-polling.

- **Query:** `wait` (`int`, seconds, up to `25`): server holds the request open up to `wait` seconds until the job reaches a terminal state (`done`, `cancelled`, `lost`) or transitions state, then returns the current Job object.
- **Response:** `200 OK`, [`job-done.json`](protocol/runner-v1/job-done.json):
  - `id` (`string`): bare job ID
  - `state` (`string`): `queued | running | done | cancelled | lost`
  - `exit` (`int | null`): process exit code once finished (`137` on cancel/SIGKILL), else `null`
  - `attempt` (`int`): execution attempt counter (starts at `1`)
  - `startedAt` (`string | null`): RFC 3339 UTC timestamp
  - `endedAt` (`string | null`): RFC 3339 UTC timestamp
  - `logBytes` (`int64`): total log bytes written so far
  - `tail` (`string`): trailing log excerpt (`dash.TailBytes` = 2 KiB)
  - `report` (`string,omitempty`): the first 64 KiB of what `reportCmd` printed; not in the job list
  - `mode` (`string`): `function | sandbox`
  - `cost` (`object`): `{"usd": number, "cpuSec": number, "gpuSec": number}`. `cpuSec` is the
    estimate of the core-seconds billed while the job ran: the higher of what it reserved and what
    it used. `usd` also counts its container's boot and scaledown
  - `budget` (`object`): current monthly budget snapshot (same schema as `/v1/probe`)

### `GET /v1/jobs/{id}/log?offset=&limit=`

Reads a chunk of a job's log using the exact `dash.LogChunk` JSON schema from [`internal/dash/types.go`](../internal/dash/types.go).

- **Query:** `offset` (`int64`, default `0`), `limit` (`int64`, capped at `dash.MaxLogChunk` = `65536` bytes).
- **Response:** `200 OK`, [`log-chunk.json`](protocol/runner-v1/log-chunk.json):
  - `offset` (`int64`): next byte offset to request
  - `data` (`string`): UTF-8 log slice (invalid UTF-8 replaced with `U+FFFD`)
  - `eof` (`bool`): no more bytes currently available
  - `paused` (`bool`): whether the underlying container is paused
  - `stopped` (`bool,omitempty`): true when read from a finished/stopped container
  - `logBytes` (`int64,omitempty`): total log size in bytes
  - `dataBase64` (`string,omitempty`): exact raw bytes when UTF-8 splits or is invalid

### `POST /v1/jobs/{id}/cancel`

Cancels a queued or running job.

- **Response:**
  - `200 OK`, [`cancel.json`](protocol/runner-v1/cancel.json): `{"cancelled": true, "exit": 137}`. For a job that had already ended, `cancelled` is `false` and `exit` is its own.
  - `424 Failed Dependency`, `lost`: the job was lost, so there is no exit code to give. Only the hosts `box` answers for itself (Daytona) send it.

### `GET /v1/jobs/{id}/file?path=rel`

Streams a tar archive of the relative path `rel` from the job's kept sandbox, its entries named from
`rel`'s base name (`out/deep` gives `deep/...`). A Modal runner deployed before #801 names them from the
whole path, and `box` takes both.

- **Response:**
  - `200 OK` (`application/x-tar`): tar stream while the sandbox is kept within `keepSec`.
  - `409 Conflict`: `{"error": "gone", "message": "..."}` ([`error-gone.json`](protocol/runner-v1/error-gone.json)) once `keepSec` expires, or in `function` mode where files are not retained.

### `POST /v1/pause`

Toggles runner admission pause state.

- **Request:** `{"paused": bool}`
- **Response:** `200 OK`, [`pause.json`](protocol/runner-v1/pause.json): `{"paused": bool}`.

### `POST /v1/stop`

Emergency stop: cancels every running and queued job on the runner.

- **Response:** `200 OK`, [`stop.json`](protocol/runner-v1/stop.json): `{"stopped": <int>}`.

### `PUT /v1/config`

Updates mutable runner configuration.

- **Request / Response (`200 OK`):** [`config.json`](protocol/runner-v1/config.json) echoing the applied values:
  - `capUSD` (`number`): monthly budget cap in USD
  - `maxConcurrent` (`int`): concurrent job ceiling
  - `maxTimeoutSec` (`int`): maximum job timeout in seconds
  - `keepSec` (`int`): post-job sandbox retention in `sandbox` mode
  - `spentAdjust` (`object`): `month` (`YYYY-MM`) and `usd`, the provider's own figure for that month less the runner's estimate (#838), so later jobs add to it. It can be negative. In any other month it does nothing
  - `mode` (`string`): `function | sandbox`
