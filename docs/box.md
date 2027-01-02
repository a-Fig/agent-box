# Using `box`

`box` is the CLI and stdio MCP server for running work on remote Linux boxes. For a quick start, see
the [README](../README.md); `box --help` prints the short summary.

Install `box` via the [quick start](../README.md#get-started), or build it with `go build ./cmd/box`.
It requires the `incus` client with a remote named `pc` (or a configured `hosts.json`) that can reach
the `agents` project.

```sh
box status                            # check availability, mode, room per size, and this repo's box
box hosts                             # list configured hosts and their current capacity
box hosts set modal --cap 40          # update a host's priority, queue wait, role, waker, or cloud limits
box hosts set pc --off                # stop all laptops from starting runs on pc (--off=false re-enables)
box hosts remove modal                # remove a host from hosts.json
box hosts notes pc                    # show prose, specs, and agent observations for a host
box hosts notes edit pc               # edit prose and specs in $EDITOR
box hosts notes set pc --spec gpu="Example GPU, 8 GB"
box run --reason "Full test suite for the parser change." -- go test ./...
                                      # sync this worktree to the repo's box and run there
                                      # (--reason is required; omitted in examples below)
box run --new -- 'npm ci && npx vitest run'   # throwaway box, kept up to 30m for box pull
box run --new --fresh -- make test    # brand-new throwaway (skip idle-box reuse)
box run --box big -- make test        # run on a named box
box run --size large -- ./gradlew test  # choose box size: mini, small, medium (default), large
box run --gpu -- python train.py      # throwaway box with the PC's RTX 3070 (CUDA); two at a time
box run --gpu --size small -- npm run test:webgl   # the GPU on a smaller box, which fits sooner
box run --env CI=1 --timeout 30m -- npm test  # pass env vars; kill with exit 124 after 30m
box job agent-box.20261123-120000-1a2b  # follow a job to completion (ID printed at start)
box job <id> --offset 65536 --limit 32768  # read a byte slice of the log without waiting
box jobs [--box agent-box]            # list jobs newest first: running, done (exit code), died
box cancel <id>                       # stop a running job (exit 130) or drop a queued job
box later "<task>"                    # wake this agent's T3 thread once the PC stays under 50% for 10m
box pull <id> coverage ./out          # copy /work/<repo>/coverage into ./out/coverage
box cloud pause|resume|stop [--host cloud]  # pause/resume a cloud runner, or pause and cancel all jobs
box new scratch --ttl 2h --size small # launch a box manually (sets user.expires and size)
box ls                                # list boxes, status, and expiry
box rm scratch
box service add search --port 8080 -- docker run --rm -p 8080:8080 some/image
                                      # non-expiring service box published on the tailnet (docs/services.md)
box sessions up                       # T3 Code threads that run on the host (docs/sessions.md); then:
box sessions add                      # put this repo there; box sessions pair adds it to T3 Code
box expose scratch 5173               # publish port 5173 at https://<host>:78xx/ (owner-only; docs/ports.md)
                                      # box expose scratch off closes it
box ui                                # open the host's dashboard in your browser
box app                               # open the dashboard in a standalone window (Windows; pinnable)
box --version                         # print the release tag and commit
box update                            # update box now (--rollback reverts; --channel off|stable|nightly|host)
```

## Running a command

### Reason and metadata

`box run --reason` is required (10–300 characters) and explains why the run needs a box; `box new --reason`
is optional and saved as `user.box.reason`. `box run` writes metadata to `/work/.box/<job>.meta`
(reason, command, repo, branch, commit, size, `--env` names without values, and caller identity) and
best-effort reports exit-75 refusals and job completions to the dashboard. Both are self-reported for
display ([docs/ui.md](ui.md#agent-identity)).

### Syncing, repo boxes, and concurrency

- **Worktree snapshot.** `box run` bundles the worktree, including uncommitted and untracked files
  (excluding ignored files), without modifying your git index. Shallow clones produce snapshots without
  history; checked-out submodules trigger a warning and appear empty in the box.
- **Origin-safe repo box reuse.** By default `box run` reuses a box named after the repo's
  credential-free `origin` URL (or folder name if no `origin` exists) and records a SHA-256 hash of
  that identity in `user.box.origin` at launch (for direct and queued runs). If an existing box with
  that name has a different `user.box.origin` (including an originless repo meeting a tagged box),
  the run leaves it alone, warns, and uses a throwaway instead. Legacy untagged boxes remain reusable
  by name, and explicit `--box <name>` bypasses the origin check without changing `user.box.origin`.
  Older `box` clients ignore `user.box.origin` on direct runs and older `boxd` ignores
  `checkOrigin`/`originKey` on queued runs until updated.
- **Execution and digests.** The snapshot checks out to `/work/<repo>` and logs to
  `/work/.box/<job>.log`. The job ID is printed before the command starts. A single command argument
  runs in `bash` with `pipefail` (so `go test ./... | tail` preserves `go test`'s exit code, and
  `x | head` can exit 141); multiple arguments are quoted word by word. For `go test` or vitest
  (`vitest`, `npx`/`pnpm`/`yarn vitest`, or `npm test`/`npm run <script>` whose script is plain
  `vitest`, including single-directory `-w`/`--prefix`), `box` adds JSON reporting beside the log
  ([details](DESIGN.md#failure-digest)) and leads the result with a failure digest (max 3 KiB: failed
  tests with `file:line`, failing assertion or panic, and counts).
- **Turns on shared repo boxes.** Runs targeting the same repo box take turns: a run that finds
  another active job stays `running`, and its log's first line names the active job and notes that
  `--new` (`new: true`) runs in parallel on a throwaway. `--timeout` starts counting only when the
  command itself starts (#408).

### Queueing, pausing, disconnects, and exit codes

- **Queueing.** Runs that cannot start immediately (no room, GPU busy, or My PC) wait in the fleet's
  queue, and `box run` follows them into their box on whichever host gets room first
  ([queue.md](queue.md)). Pressing Ctrl-C leaves a run its place, and `box cancel` drops it. It
  starts only while something on this computer follows it, so `box job` has to pick it up again. A run
  that only the PC can take, such as one with `--host pc`, waits on the PC instead and starts even
  while this computer is closed ([queue.md](queue.md#waiting-on-the-pc), #850).
  Without a fleet manager they wait in the PC's own queue, which starts them by itself. `--no-queue`
  exits `75` immediately instead. GPU runs never wait out My PC.
- **Exit 75 (refused vs. paused).** `box run` returns the command's exit code, or **`75`** when a
  run was refused (host paused, unreachable, or not queued; nothing started) or when the box is
  frozen mid-run (`job X is paused`).
- **Paused jobs.** A frozen job resumes if the owner switches out of My PC within 15 minutes (or
  4 hours once the tray moves its memory to swap); after that the tray stops the box and the job is
  lost. A job that resumed after a pause reports the pause timestamps in its final result and push
  (`paused` in `structuredContent`) so you can verify network-sensitive steps even on exit 0 (#319).
  Reattach with `box job X`.
- **Connection drops.** If the connection drops while `box run` or `box job` follows a job, `box`
  retries from the last log offset for ~30 seconds. If it cannot reconnect, it warns that the job may
  still be running and exits `130` (or `75` if the host itself is unreachable; here `75` does not mean
  nothing started). Reattach with `box job X`.

### Running as `ubuntu` (`--user`)

Commands run as `root` by default, unlike most CI. Tests that expect permission errors (such as
writing to a read-only directory) can skip or pass as root, and some tools behave differently (one
pi-vi test failed as root and passed as `ubuntu`, 2026-11-25).

Pass `--user` (`user: true` in MCP) to run as the box's `ubuntu` user instead (#317):
- Root still checks out the snapshot and saves job files, then hands ownership of the checkout to
  `ubuntu` and sets `safe.directory = *` in `/etc/gitconfig` so later root runs still work.
- `ubuntu` belongs to the `docker` group, has passwordless `sudo`, and uses its own `/cache/ubuntu`
  cache directory. Output headers say `as ubuntu` and `.meta` records `"user": true`.
- `--user` runs go only to Incus hosts (cloud hosts run as root) and queue only on a `boxd` that
  advertises `"queueUser": true` in `/api/state`; older `boxd` versions refuse with exit 75 so the
  job is not silently run as root (#521). Cancel queued `--user` jobs before rolling `boxd` back.

## How long boxes live

Boxes are disposable compute; only `/cache` survives deletion: package caches, and the committed
history of repos that have run here ([DESIGN.md](DESIGN.md)).

- **Default lifetimes.** Idle repo boxes expire 2 hours after their last job; `--new` throwaways
  expire after 30 minutes (5 minutes on an [overflow host](overflow.md#the-short-teardown)).
- **Idle cooling.** After 3 minutes with no active job, the host stops an idle box; the next run
  restarts it with checkout and caches intact.
- **Active job protection.** In project `agents`, the host protects running jobs from expiry even if
  the client disconnects. Custom projects use a 24-hour job expiry. Use `--timeout` to cap command
  runtime.
- **Manual holds.** `box new --ttl`, dashboard extends, and [`box extend`](#owners-commands) set
  `user.box.hold-until`, which protects the box from expiry, job-end shortening, and eviction until
  that time passes.

## Sizes

| Size | CPUs | RAM | Disk |
|---|---|---|---|
| `mini` | 1 | 1 GiB | 18 GiB |
| `small` | 2 | 2 GiB | 18 GiB |
| `medium` (default) | 4 | 4 GiB | 30 GiB |
| `large` | 8 | 8 GiB | 40 GiB |

Box sizes are identical in every mode; modes change how many boxes fit, not each box's resources
([Box sizes](DESIGN.md#box-sizes)). A box records its size in `user.box.size` and is never resized:
requesting a different `--size` for an existing repo box launches a throwaway of that size and says
so.

**Eviction when capacity is tight.** If Incus refuses a launch for project limits, `box` evicts
replaceable boxes only if deleting them makes the new box fit (never evicting held boxes):
1. Kept throwaways past their pull grace (3 minutes after the job ends; none once its files are saved or it was cancelled, #309), soonest-expiring first.
2. Idle repo boxes, longest-idle first.

Deleted boxes are printed (`deleted idle box murmur to make room`). If the box still does not fit,
`box run` queues (`--no-queue`: exit 75) and `box new` exits 75. `box new` also exits 75 in My PC
(#462). `box status` counts replaceable throwaways and idle repo boxes (stopped included) as free room.

## The GPU box

`--gpu` passes the PC's RTX 3070 into the box via WSL's `/dev/dxg` for CUDA/PyTorch workloads and
WebGL ([The GPU box](DESIGN.md#the-gpu-box)). Alone it makes a box of 6 CPUs, 8 GiB RAM and 40 GiB
disk (`--size gpu`); with `--size mini`, `small`, `medium` or `large` the box has that size and the
GPU (#748). A smaller one waits less for room. A cloud host has one GPU size and uses it whatever
the run asks.

- **Two at a time, always throwaways.** They share the card's speed and its 8 GB of memory, and nothing
  divides either: a job needing most of the 8 GB slows down badly beside another that does. In Shared
  two of the default size don't fit, but it fits beside a medium one, and two medium ones fit. A third GPU run waits in the queue (`--no-queue` exits 75:
  `pc: GPU is in use`). A finished GPU throwaway whose files aren't saved is held for 3 minutes for `box pull`
  unless removed earlier with `box rm X`.
- **My PC stops GPU boxes.** Frozen CUDA processes hold VRAM, so switching to My PC stops a GPU box
  instead of pausing it; any running job is lost (`box job` exits 75). The stopped GPU box stays
  available for `box pull` for 30 minutes.
- **Status and PyTorch.** `box status` reports `gpu:` as `free`, `in use` (and whether one more fits), with the largest size that fits when the default doesn't, or `unavailable` (or
  `none on this host`). `uv run --no-project --with torch python x.py` works out of the box (~3 GB
  download / 7m46s first time on 2026-11-25; ~12s thereafter from `/cache`).
- **WebGL.** Chromium draws on the card when launched with `--use-gl=angle --use-angle=gl-egl
  --ignore-gpu-blocklist` (headless, no display server needed); without them it draws on the CPU. Pin
  the PC with `--host`: a run that goes to a Modal GPU instead still draws on the CPU. A fallback gives no
  error; on the card, WebGL's `UNMASKED_RENDERER_WEBGL` names `D3D12 (NVIDIA`. One WebGL-heavy browser
  suite took 79 s and 88 CPU-seconds on the card, against 290 s and 607 in software on a box of the same
  size (2026-12-23, one run each).

## Throwaway boxes

`--new` launches a throwaway box (`user.box.throwaway=true`). CPU runs may reuse an idle throwaway
for the same HTTP(S) git origin and size; pass `--fresh` (`fresh: true`) for a clean box or an
isolated checkout.

- **Teardown and reuse.** When a job finishes, `boxd` saves what the job wrote (below) and stops the
  throwaway immediately; reuse restarts it. If file saving fails, the box stays up 3 minutes. A
  cancelled job saves no files, and its box stops at once too. Stopped
  boxes still support `box job`, log paging, and `box pull` without starting the box. Throwaways are
  reaped after 30 minutes (5 minutes on an [overflow host](overflow.md#the-short-teardown)), or
  sooner if another launch needs the room. `box rm` deletes one immediately.
- **Saved job output (24 hours).** What a job wrote stays pullable by job ID for 24 hours even after
  its box is deleted (`box pull` falls back to `boxd`'s copy and notes it). The saved copy includes
  files created or modified in `/work`, `/tmp`, `/root`, and `/home/ubuntu`, plus untracked checkout
  files (excluding `node_modules`, `.git`, and home dotfiles). Outputs exceeding 64 MiB compressed or
  10 seconds to pack are skipped (including large ignored build directories left by earlier runs on
  the same box). Pass `--keep` to save specific paths. `boxd` caps saved artifacts at 6 GiB total,
  evicting oldest first.
- **Dropped pulls and launch recovery.** When its connection drops, `box pull` goes on from the byte
  each file reached (#878), and gives up after 40 seconds of refused tries, or up to 4 minutes of
  silent ones. It says how far it is every 10 seconds. A pipe comes as an empty file, since reading
  one makes its box undeletable in Incus. `box` retries a launch once if Incus image
  lookup hits EOF; if a launch still fails after a disconnect, check `box ls` and remove any orphan
  with `box rm`.

## Status and results

### `box status`

`box status` prints a one-line advice summary first (e.g., `available: room for 1 large, or 2 medium,
or 4 small, or 8 mini`, or why offloading is unavailable), followed by mode, free box slots, room
under project caps (32 CPUs / 32 GiB in Full; 12 CPUs / 12 GiB otherwise), sizes, GPU state, and
this repo's box. Exits `75` when offloading is currently unavailable.

### Git state and provenance

In an Incus box, `HEAD` is your worktree's `HEAD` with uncommitted and untracked changes staged on
top, so `git status` and `git diff HEAD` show your edits and `git checkout HEAD -- <file>` restores
`HEAD` (#313); plain `git diff` is empty. (Cloud runners, older `box` clients, and older `boxd`
queues set `HEAD` to the snapshot commit.) Results and pushes report source `HEAD`, dirty state, and
the snapshot commit (also in MCP `structuredContent.source`).

When the full bundle is ≥1 MiB, a direct run first asks the box which of the worktree's last 1,000
commits it has, in its checkout or in the repo's shared history on `/cache`, and sends only the rest
(#242, #721). A new box's sync of a 32 MB repo went from 62 s to 9-11 s (2026-12-22). A queued
run asks any running box about the shared history, if `boxd` advertises `"queueHistory": true` in
`/api/state` (#723). A Modal runner keeps such a history on its Volume and is asked the same way
(#876), and so does Daytona ([cloud.md](cloud.md#repo-history-on-a-daytona-volume)); a Modal runner
deployed before that gets the full bundle.

### Timing and resource usage lines

Finished results, `box job`, and pushes include:
- **Timing** (#255): e.g., `took 1m27s: queue 0s · box 31s (new) · sync 12s · command 44s`.
  - `queue` appears only when queued; `wait` appears when waiting ≥0.5s for another job on the same box.
  - `box` shows how the box was prepared (`new`, `started`, `reused`, or `ready`).
  - `sync` covers snapshotting, upload, checkout, and up to 5s of network wait on new boxes (#152).
  - `command` is timed around the command itself (including paused time). Unmeasured phases from
    older versions show `?` and `took at least`.
- **Usage** (#177, on hosts with `boxd` from #337+): e.g., `used: CPU avg 35% of 4 CPUs, memory peak
  1.1 GiB of 4.0 GiB` (excluding file cache). Adds `out of memory (N killed)` on OOM kills, `waited
  for CPU N% of the time` when CPU pressure ≥25%, and `(shared with another job on the box)` when
  jobs overlapped.

### Local telemetry and `box stats`

`box` records a local JSONL flight recorder in `<cache>/agent-box/telemetry/events-YYYY-MM-DD.jsonl`
(kept 30 days, secret-masked, never sent off this machine; set `BOX_TELEMETRY=0` to turn it off, #916).
It captures per-run setup/sync phases and bundle sizes (splitting snapshot, incremental-history check,
and upload), MCP tool durations, response sizes, and waste signals (validation errors, redundant
`box_job` polls, post-push re-reads, log paging, `safetyNet` fires, client-cancelled holds), and
result delivery latencies across inline, held, push, hook, and `box_job` paths.

`box stats [--days 7] [--repo name] [--json]` summarizes those local events into a Performance,
Agent Experience, and Result Delivery report.

## Browsers and the Android SDK

Boxes include Chromium runtime libraries so headless Puppeteer (`--no-sandbox` as root) and
Playwright run without `install-deps`. The Modal runner includes them too, but lacks `/cache`, so
each Modal job downloads its browser fresh. Daytona's sandboxes are the same.

Browser downloads use shared `/cache` (`PUPPETEER_CACHE_DIR=/cache/puppeteer`,
`PLAYWRIGHT_BROWSERS_PATH=/cache/ms-playwright`), so `npx playwright install chromium` downloads a
Playwright version once per host (~50s / 700 MB for Playwright 1.65.2 on 2026-12-10, #409) instead of
baking a single pinned build into `agent-base`. Playwright's own clean-up is off
(`PLAYWRIGHT_SKIP_BROWSER_GC=1`), as it would delete the versions other boxes use (#731). The Android
SDK is likewise fetched lazily into `/cache` (~1 GB on first build, [DESIGN.md](DESIGN.md)).

## Environment, timeouts, cancel, and pull

- **Environment (`--env K=V`).** Repeatable. Values are visible inside shared boxes, so names
  containing `TOKEN`, `SECRET`, `KEY`, `PASSWORD`, `PASSWD`, or `CREDENTIAL` are refused.
- **Timeouts and cancel.** `--timeout` sends `TERM`, force-kills after 10s, and exits `124`. Without
  it a run has no limit on your hosts; a cloud host ends one at its `maxTimeoutSec` (1h by default).
  `box cancel` stops the job's process session and records exit `130` if no exit was written.
- **Pulling files (`box pull <job|box> <remote-path> <local-dir>`).** Copies into `<local-dir>/<name>`
  without overwriting existing files and drops symlinks. Relative paths start at the checkout;
  absolute paths start with `/` (in Git Bash, set `MSYS_NO_PATHCONV=1`). Once the box is
  gone or a later job replaced the checkout, a pull by job ID gets `boxd`'s copy instead: the
  [saved output](#throwaway-boxes) or the `--keep` paths.
- **Longer retention (`--keep`).** Repeatable (`keep` in MCP, #258). Paths inside the checkout are
  tarred when the job ends, up to 64 MiB compressed, and `box pull` gets them by job ID once the box or
  checkout is gone. They last 48 hours after the job. `--keep-for 7d` (`keepFor`) asks for another time
  for one run, 7 days at most, and `"keep_for"` in [`hosts.json`](#settings-and-several-hosts) changes the default
  for this computer (#855).
  - **On your own hosts** the archive is `/work/.box/<job>.files.tgz` (ones older than 10 minutes are
    cleaned first), and `boxd` copies it to `/var/lib/agent-box/logs` (8 GiB total cap, oldest evicted
    first). A `boxd` from before 2026-12-27 keeps it 7 days whatever the run asked.
  - **On cloud hosts** the job uploads the archive to the fleet controller's R2 bucket
    ([cloud.md](cloud.md#files-cloud-runs-keep)). Without one, a run with `--keep` goes only to your own
    hosts.
- **`/tmp` vs. other paths.** `/tmp` is shared across jobs on a box and cleared whenever the box
  restarts (including after idle cooling); pull `/tmp` files immediately. Other paths outside the
  checkout persist until the box is deleted (#314).

## The MCP server

`box mcp` serves seven stdio tools: `box_status`, `box_run`, `box_job`, `box_cancel`, `box_pull`,
`box_expose` (restricted to the caller's worktree box or its throwaways, [ports.md](ports.md)), and
`box_tell` ([below](#telling-us-things)). Box lifecycle commands (`new`, `ls`, `rm`, `--box`) are CLI-only.

### Output format and log paging

- Results lead with job ID, box, exit code, timing, usage, and warnings, mirrored in
  `structuredContent` (including `tail` or `log`, since Claude Code displays `structuredContent` over
  text).
- Runs of 3+ lines differing only by a leading timestamp fold to the first line plus a repeat count
  (full logs and paged slices stay unfolded, #330).
- Tails cap at 32 KiB, or 4 KiB after a test digest or while the job runs, if the box still holds
  the full log (#331, #714). A run that failed although its tests passed keeps 32 KiB. Use `box_job`
  with `offset`/`limit` to page logs without waiting (`logBase64` preserves invalid UTF-8 bytes), or
  omit `id` to list fleet jobs.
- Cancelling a tool call stops setup or detaches without killing a started job.
- `box` sends `notifications/tools/list_changed` on startup, so a session whose server restarted
  after an update rereads the tools.

### Long runs: backgrounding, push, and queueing

- **Claude Code auto-backgrounding.** Once `box join` enables background tasks, `box_run` stays open
  until the job ends; Claude Code moves it to a background task after 1 minute and notifies the agent
  on completion (subagents wait inline). If the session closes or the task is stopped, the job keeps
  running and its result falls back to push below.
- **T3 push (`push: true`).** Elsewhere, runs finishing within 30 seconds of command start return
  inline; longer runs return `state: running` (`exitCode: null`) and `push: true` when `box` sees a
  T3 thread (`T3CODE_THREAD_ID` or Codex `_meta.threadId`). A detached `box watch` process sends a
  short completion message (`box: job ...`) via `t3 thread send` (job ID, exit code, duration,
  reason truncated to 80 chars, digest if any, plus last 3 lines on exit 0 / test failure or last 10
  lines on other failures; masked like dashboard history). While the thread is busy, notices wait
  (Claude Code sees them mid-turn via `box hook`; `box_job` settles them; remaining notices coalesce
  into one turn). Rerunning the same command/worktree/env supersedes an unnotified earlier run into
  one `(also ended: ...)` line.
- **Waiting (`push: false`).** Without a T3 thread, or when subagents pass `push: false`, call `box_job`,
  which waits up to 10 minutes per call and returns the full digest and tail.
- **Queueing over MCP.** With `push: true`, runs that cannot start immediately queue and return
  `state: queued`, `position`, and `why`. The watcher nudges once after 20 minutes and reports
  completion or 24-hour expiry ([queue.md](queue.md)). It also starts the run when its turn comes,
  and the result then names the new job ID with `(was <old ID>)`. A run that waits on the PC keeps its
  ID, since the PC starts it. `queue: false`,
  GPU runs in My PC, and non-push runs return `state: refused` (exit 75) immediately.
- **Saved logs and safety net.** `box` keeps the exit code and 32 KiB tail locally once read, and
  `boxd` keeps the last 16 MiB of every ended job's log for 7 days (1 GiB cap, failed jobs kept
  longest) so `box_job` paging works from any laptop after the box is gone. Later
  `box_*` calls surface unacknowledged finishes via `finished since you last looked: ...`. Duplicate
  notices can occur only if `box_job` and the watcher race or the watcher dies before recording its
  acknowledgement ([DESIGN.md](DESIGN.md#pushing-results-to-the-agent)).

## Starting when the PC has room

`box later "<task>"` is for a T3 Code agent told to start its work once the PC isn't busy (#873).
The owner says so in any words, such as "start this when the PC has room" or "when it's under 50%
for 5 minutes", and the box skill tells the agent the rest. It replaces "wait 4 hours", which slept
through quiet spells and woke several agents at once.

- **How it waits.** The agent ends its turn, and `box` sends the task to its T3 Code thread as a
  message once the default host (`pc`) stays under 50% active box CPUs for 10 minutes (`--under`,
  `--for`; `--under` accepts `50` or `50%`). Load is the CPUs of boxes with a running job out of
  what the [mode](DESIGN.md#2-tray-app-windows-mode-switch) allows (for example, 16 of 32 CPUs in
  Full or 6 of 12 in Shared; idle boxes don't count). The quiet clock starts when waiting begins,
  not from past idle time. My PC mode, or a PC that can't be reached, counts as busy. Room on a
  cloud host doesn't count.
- **One agent at a time,** the longest waiting first. After each start the 10 minutes begin again, so
  that agent's first jobs count before the next one starts. Seven waiting agents take over an hour.
  If an agent spends more than 10 minutes coding before running its first job, the next agent may
  already have started.
- **The longest wait** is 12 hours (`--max`). The agent then starts even if the PC is busy or in My
  PC mode, and its message says so. Agents that reach `--max` together still start one at a time.
- **Busy or unreachable threads.** If a thread is in a turn, it keeps its place and the next waiting
  agent can go first. If T3 is closed, everyone stays in line for up to 7 days. A thread that can't
  take its message for 7 days (archived, deleted, or T3 closed that long) is dropped.
- **To see or change the line:** `box later` lists waiting agents. `box later -` reads a multi-line
  task from stdin. `box later --cancel` removes this thread, and `box later --cancel <id>` removes
  another. Running `box later "<task>"` again replaces the thread's task and options while keeping
  its place in line.
- **Where it runs.** The line is a file per thread in box's cache folder
  (`%LOCALAPPDATA%\agent-box\jobs\later` on Windows). A detached `box later-watch` polls the PC
  every 30 seconds until the line is empty. On Windows, WMI starts it so T3 doesn't end it when an
  idle session closes. If it dies, as in a reboot, an open `box mcp` takes over and the 10-minute
  clock starts again.

`box later` controls when agents start, not how many jobs they run once started.

## Telling us things

`box tell "the queue message didn't say which host I was waiting for"`, or `box_tell` over MCP, sends
box's developers a note about anything: what was annoying, confusing, broken or missing, or a host
you wish it had. Half a thought is fine, and so is saying it again. Only the developers can read it.

It answers at once and never fails a script. The note is saved on this machine and sent in the
background; one that can't go waits there, and a later command tries again. box says how to send one
when it lets an agent down (a refused run, a lost job, an error of its own), but not when a command
fails. [What a note holds](../README.md#trust-and-safety) is in the README. `box tell --off` turns
all of it off on this computer, `box_tell` included, and `box tell --on` turns it back on.

## Joining agents

`box setup` is the guided way to the same place (#576). It shows one switch, "My coding agents can
use my other computers", on or off as read from what is installed (no file records it), and asks
whether to change it. Turning it on installs the `incus` client with winget, Homebrew or apt, reads
the host's connect line (it runs only the `incus remote add` in it), does what `box join` does, and
runs one small throwaway job as proof; what is there already is kept, so
`box setup send`, which starts with this part, also adds what is missing and checks again (`box join`
sets up an agent again that has the tools but can't start them). A host not called `pc`, or beside
others, is added to `hosts.json`. Turning it off does what `box join --leave` does and leaves
the host connected, because a connect line works once.

On a tailnet no line has to be copied (#757). `box setup send` asks the owner's Linux devices there
whether they are hosts (`GET /api/connect`, answered by `boxd`), and asks the one chosen, or the one
`--connect <name>` names. That host's dashboard shows the request with a 4-digit code, the same one
setup shows, and Approve and Refuse. After Approve the host makes a single-use connect line, limited to
the `agents` project as ever, and setup goes on with it. A request ends after 10 minutes, or 90 seconds
after setup stops waiting. The host's page lists the computers that may use it and removes one. Only
devices signed in as the dashboard's owner can ask or approve, so an approval proves no more than that:
a program on one of them could click too. A box can't: the host keeps boxes off the tailnet
([ports.md](ports.md#what-it-must-not-do)). An overflow host can't be asked, since connecting it takes
its waker's address. Without a terminal it changes nothing and prints the state;
`box setup send --yes [--connect '<line>']` is the form for that case.

A host that is reached only by SSH takes `box setup send --connect ssh:<host>`, with whatever you type
after `ssh` (#762). It runs `box setup run` there, reads the line it prints, and lists the host with
`"ssh": "<host>"` in `hosts.json`. The host's incus remote is then a port on this computer (18443 or
the next free one), forwarded to the host's Incus. `box` opens that forward with the system's `ssh`
before it uses the host, if nothing answers on the port. The forward ends on its own an hour later, or
once nothing uses it after that. A job doesn't depend on it: when it drops, following the job opens it
again. What to know:
- `ssh` has to get in without asking anything, so with a key that is in `ssh-agent` or has no
  passphrase.
- The forward carries Incus alone, not `boxd`: from this computer such a host has no dashboard and no
  queue, so a run that doesn't fit is refused, and `box sessions` can't use it.
- A host whose certificate is renewed (one on a tailnet with HTTPS certificates) is refused, because
  the certificate is pinned. Connect to it over the tailnet.

On Ubuntu and Debian there is a second switch, "This computer runs jobs for coding agents" (#580). Turning it on
checks the machine (Linux 6.12, 6 GB of RAM, 75 GB free), says what it will change,
asks how much disk boxes may use, and runs `provision/setup-host.sh` with sudo, showing its steps;
a failure names the full log, and running it again goes on. It ends with the line that connects
another computer, or connects this one's own agents. `box setup run [--disk <GB>] [--yes]` is the same
without the first question, and on a host it makes one more line. Turning it off stops the boxes and
Incus as a whole, at boot too, and keeps the disk, the limits and the connected computers for turning
it on again; it refuses while containers from outside agent-box are up. A Windows host is still set up
by the steps in `provision/README.md`. `box setup files <folder>` writes the scripts those steps run,
from the same release as `box`, so a host needs no checkout (#578).

On a tailnet such a host is also offered the dashboard and the queue (#581): `boxd` from box's own
release, shown by `tailscale serve` on port 443 to the tailnet login that owns the machine. A page
already there is named before it is replaced, and never replaced with `--yes`. `box setup run` offers
them again while they are missing or not shown.

`box join` configures only agents already installed on the machine (CLI on `PATH` or config folder
present):
- **Claude Code:** `~/.claude`, `$CLAUDE_CONFIG_DIR`, and every Claude provider home in T3 Code's
  `~/.t3/userdata/settings.json`. Registers `box mcp` via `claude mcp` per folder (folders without
  `claude` on `PATH` receive only the skill), installs `skills/box/SKILL.md`, adds `box hook` to
  `hooks.PostToolUse`, and sets `CLAUDE_AUTO_BACKGROUND_TASKS=1` and
  `CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS=60000` in `settings.json`'s `env` unless already set (requires
  Claude Code 2.1.212+, applies next session).
  - *Note on background tasks:* `CLAUDE_AUTO_BACKGROUND_TASKS=1` also moves foreground subagents to
    the background after ~2 minutes; set it to `0` in `settings.json` to disable both. For one-shot
    `claude -p` scripts, pass `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` (shell `CLAUDE_AUTO_BACKGROUND_TASKS=0`
    is overridden by `settings.json`, checked 2026-12-22).
- **Codex:** `~/.codex` or `$CODEX_HOME`. Registers `box mcp` via `codex mcp` and installs the skill.
- **Antigravity:** `$GEMINI_HOME`, `~/.gemini`, and T3 Code Antigravity provider homes
  (`~/.t3/userdata/providers/antigravity/*` or `$T3CODE_HOME`). Writes `config/mcp_config.json` and
  `config/skills/box/SKILL.md`.

Run `box join` from the installed binary at its final path. If no agents are found, it changes
nothing and prints the manual MCP snippet. `box join --leave` removes registered servers, unmodified
skill files, the hook, and the two auto-background env entries (edited skills are preserved).

## Settings and several hosts

`BOX_REMOTE`, `BOX_PROJECT`, and `BOX_IMAGE` override `pc`, `agents`, and `agent-base`. `BOX_TELEMETRY=0`
disables the local telemetry flight recorder (`box stats`). If
`hosts.json` lists Incus hosts and none uses remote `pc`, the first Incus host becomes the default
(#582).

To configure multiple hosts, create `agent-box/hosts.json` in your user config directory (`%APPDATA%`
on Windows, `$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on macOS).
Incus remotes must already exist in `incus remote list`. Two entries for the same remote and project,
or the same cloud runner, are refused; `box hosts remove <name>` takes one of them
out and keeps its token file.

```json
{
  "hosts": [
    {"name": "primary", "remote": "pc", "priority": 10},
    {"name": "overflow", "remote": "spare", "project": "agents", "dashboard_url": "https://spare.example.com"},
    {"name": "cloud", "kind": "modal", "endpoint": "https://runner.example.com", "token_file": "modal-token.json", "mode": "function"}
  ]
}
```

`"keep_for": "72h"` beside `"hosts"` changes how long runs from this computer keep their `--keep`
paths, from 48 hours to anything up to 7 days (`"7d"`). A file with only `keep_for` in it works too.

### Host kinds and probing

- **Incus hosts.** `project` defaults to `BOX_PROJECT`. Without `dashboard_url`, `box` derives the
  dashboard URL from the remote's hostname. `boxd`-capable hosts (`agents` project) report their
  scheduling `priority` (default `0`, higher wins) in `/etc/agent-box/boxd.json` via `/api/state`
  and are always probed together in the first tier. `hosts.json` `priority` acts as a fallback and
  orders non-`boxd` probe tiers; probing stops once a tier can start the run.
- **Cloud hosts (Daytona).** `box setup daytona` writes the entry: `"kind": "daytona"`, `endpoint`,
  `token_file` and `"mode": "sandbox"`, its only mode, at `priority: -2` ([cloud.md](cloud.md#box-setup-daytona)).
- **Cloud hosts (Modal).** Set `"kind": "modal"`, `endpoint` (`https://`, or loopback `http://` for
  tests), `token_file` (`{"headers": {...}}`, relative to the `agent-box` config dir), and optional
  `mode` (`"function"` default, or `"sandbox"`). Omit `remote` and `project`. `box setup modal` sets
  `priority: -2` so owned and overflow hosts run before metered cloud.
- **Status display.** `box hosts`, `box status`, and `box_status` report reachability, mode, room,
  GPU, queue (`unknown` if the dashboard is unreachable), cloud spend/cap/pause, and effective
  priorities (when any host is non-zero).

### Routing, fleet tier list, and on/off controls

- **Host selection.** With a fleet manager, `box run` and `box_run` ask it for a place, and it names
  the highest-priority host with room or keeps the run in line ([queue.md](queue.md#the-fleets-queue), #844).
  Without one, or when it doesn't answer, `box` asks the hosts itself and picks the highest-priority
  host that can start without waiting on another checkout (breaking ties by repo affinity, then
  registry order); if none can, the run waits in the best PC's own queue. Results name the host and
  return a qualified job ID; an absent or empty `hosts.json` keeps bare job IDs.
- **Pinning.** `--host <name>` (`host` in `box_run`) pins a run to one host: it starts, waits, or
  is refused there and goes nowhere else (#536). `--host pc,modal` keeps it to those two. `--box`
  uses the default host unless `--host` is set.
- **Fleet manager tier list (`GET /v1/fleet`, #537).** When a fleet manager is configured, its tier
  list overrides `hosts.json` and `boxd` priorities for every host it names (cached locally for
  offline fallback; never fails closed, unlike the cloud pause). Update it from Connections or
  `box hosts set <name> --priority N` on the laptop holding `controller-host-token` (#539). Status
  commands show when the tier list controls order (#538).
- **Turning a host off (`--off`, #567).** `box hosts set <name> --off` (with a fleet manager and host
  token) stops all laptops from starting or queueing new runs on that host until `--off=false`, even
  when pinned, and refusals report who turned it off and when. Running and queued jobs finish normally.
  Hosts match by `controller_id` (falling back to `name`), so laptops using different local names must
  set `controller_id`. Use `box cloud pause` (which fails closed) rather than `--off` to stop spending.

- **Queue wait (`--queue-wait 5m`, #886).** How long a run waits in the fleet's queue before that host
  may take it, for any host (with a fleet manager and host token); `0` clears it. It counts only while a
  host with a shorter wait can run the job ([queue.md](queue.md#the-fleets-queue)).
- **A cloud host's limits.** With a fleet manager they can be set on the host's page from any browser
  (#564). `box` gives them to the runner before it next starts a run there, and sends no runs to one
  that refuses them ([cloud.md](cloud.md#changing-the-limits-on-the-dashboard)). The manager also keeps the
  month's spend and running jobs, for all laptops together, and no run starts on a cloud host while it
  doesn't answer ([cloud.md](cloud.md#one-count-for-every-computer), #874).

### Overflow hosts and waking on demand

- **Role (`"role": "overflow"`, #439).** Set via `box hosts set <name> --role overflow`. Overflow
  hosts have no queue of their own and default to priority `-1` (after always-on `0`, before cloud `-2`;
  at equal priority overflow still beats cloud).
- **Waker (`"wake": "https://..."`).** Set via `box hosts set <name> --wake <url>` (`--wake ""` clears
  it; requires project `agents`). While the runtime is off, `box` queries only the waker (`GET /v1/state`)
  and shows the host as `asleep` with its machine's free CPU, RAM, and disk. Checking status never wakes it.
  It reports the same to the default host's `boxd`, so the dashboard lists the host while it sleeps (#910).
- **Wake behavior.** When selected, `box run` prints `waking <host>, about 20-30 s`, calls
  `POST /v1/start` (concurrent runs share one wake), and routes once `ready`. Runs whose box does not
  fit free machine resources, `--no-queue`/`queue: false` runs, and GPU runs do not wake asleep hosts
  (`box_run` with `push: false` still wakes since it waits inline). At equal priority, awake hosts beat
  asleep hosts, except asleep overflow hosts still beat cloud hosts. Hosts that just started idling
  down are woken again once; hosts whose start failed are skipped for 10 minutes; unreachable wakers
  fall back to normal host probing ([overflow.md](overflow.md)).

### Cloud controls and capacity hints

- **Cloud runs.** Push completion notices after 30s, print a cost line (and `structuredContent.cost`),
  support `box pull` for `--keep` paths (for any file only in `sandbox` mode, while the sandbox is kept), and respond immediately to `box cloud pause|resume|stop`.
  The dashboard's **Pause cloud launches** blocks new cloud launches globally while running jobs finish;
  in `box app`, a cloud host's page also offers **Stop jobs** and **Resume runner** (#459).
- **Fleet job listing.** `box jobs` and `box_job` (no `id`) list jobs across all configured hosts,
  queues, and clouds with qualified IDs. A run in the fleet's queue has no host yet, so its ID is bare. Asleep hosts are skipped with a warning rather than woken
  (#549). `box jobs --box` targets the default host. `box_job` returns the newest 20 and any older
  job that hasn't ended; `box jobs` lists them all (#716).
- **Capacity diagnostics.** Blocked runs report the limiting resource (`queue` means a waiting job
  holds the next room, [queue.md](queue.md)) and may suggest a smaller size estimate.
  Queued runs always keep their requested size and GPU requirement.

### Host notes

Host notes (#478) store facts `box` cannot measure (owner prose, key/value specs like `gpu`, `reliability`,
`availability`, and a dated log of agent observations) on the fleet manager ([controller-protocol.md](controller-protocol.md)).

- **Reading.** `box hosts`, `box status`, and `box_status` print a one-line summary (key specs plus
  the first 80 chars of prose, cached for 5 minutes to conserve Worker requests; falls back to
  `host-notes.json` with age if the manager is unreachable). `box hosts notes <name>` fetches the full
  prose, specs, and log live.
- **Editing (owner only).** `box hosts notes edit <name>` opens prose and specs in `$VISUAL`/`$EDITOR`
  with optimistic revision locking; `box hosts notes set <name> --spec k=v` updates specs (empty value
  removes one). Both record `owner`, preserve the observation log, and are also available on each
  host's dashboard page ([ui.md](ui.md), #499). `box setup modal` and `box setup daytona` seed initial notes
  only if none exist ([cloud.md](cloud.md#box-setup-modal), #500).
- **Agent observations.** Over MCP, agents can only append one-line observations (max 500 chars) via
  `box_status` with `note` (and optional `host`), signed with harness and session (#498). All timestamps
  are UTC. Redeploy an older Cloudflare manager (`box setup cloudflare --redeploy`) if notes return `404`.

## Owner's commands

These run dashboard controls from a terminal. Agents do not need them, so `box help` hides them under `box help advanced`, and neither the box
skill nor MCP exposes them.

- **`box extend <box> 1h|4h|24h`** extends the box's expiry and sets `user.box.hold-until` (matching
  the dashboard's `+1h`/`+4h`/`+24h` buttons, `POST /api/boxes/{name}/extend`). Job completion and
  eviction respect the hold. Service boxes never expire and are refused. A newly created box may take
  a few seconds to appear in `boxd`; check `box ls` for Incus's live list.
- **`box front <id>`** moves a waiting run to the front of the fleet's queue (#470), so it gets the
  next room on a host it may use. It is for the owner, or an agent the owner put in charge of the
  line. It needs `controller-host-token`, which is on the laptop that ran `box setup`.

## Optional fleet controller (offline status fallback)

To retain last-known host state when hosts are unreachable, configure a `controller-v1` server:
either the Cloudflare Worker (`box setup cloudflare`) or a host's `boxd`
([cloud.md](cloud.md#a-host-as-the-fleet-manager)).

- **Host (`/etc/agent-box/boxd.json`):** add `"controller": {"url": "https://...", "token_file":
  "/etc/agent-box/controller-host.token", "id": "pc"}` (`id` defaults to sanitized `machineId`;
  single-host setups without `hosts.json` should use `"id": "pc"`). Unreadable `token_file` warns and
  disables publishing without blocking `boxd`. Set `"commands": true` (off by default) to execute
  controls queued from the Cloudflare dashboard after verifying the route allowlist and `owners`
  ([docs/dashboard-cloud.md](dashboard-cloud.md)).
- **Client (`agent-box/controller.json`):** add `{"url": "https://...", "token_file": "/path/to/client.token"}`
  (`https://`, or loopback `http://` for tests). Set `"controller_id"` on a `hosts.json` entry if its
  controller ID differs from `"name"`. When every host answers, `box status` makes zero controller
  requests. Before choosing a cloud host, `box run` checks the controller's cloud pause and fails
  closed if paused or unreadable within 2s.
