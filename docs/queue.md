# The queue

A run that cannot start now can wait on the host instead of falling back to the laptop.
`box job <id>` follows it, and `box cancel <id>` takes it off.
For the commands, start with [Using `box`](box.md); this page covers queue
behaviour, storage, scheduling and the API.

_Origin: planned 2026-11-24 at Tyler's request; the design below is Claude's, built first and
reviewed by Tyler afterwards._

## Why

Before the queue, a run with no room (the caps were full) or a paused PC (My PC) got exit 75,
and the agent ran the command on the laptop, often the starving laptop that offloading exists to
spare. Once results arrive as a pushed turn (see the push design in [DESIGN.md](DESIGN.md#pushing-results-to-the-agent)), an agent doesn't need
to sit and wait. So it can hand the run to a queue and keep working.

## Behaviour

- **A run that can't start now is queued, not refused.** `box_run` returns
  `state: queued`, with the job ID, the position ("2nd in line"), why it waits (no room, My PC),
  and `push` as for a running job. The result comes by the same push when the
  job has run.
- **What is never queued:** these still get exit 75 at once, as before:
  - `queue: false` on `box_run`, for "I need the answer now or I'll run it locally";
  - a GPU run while the PC is in My PC: My PC can last hours, and GPU work is rarely urgent
    enough to wait it out;
  - a `box_run` with no push (`push: false`): it couldn't hear when the job starts;
  - `box run --no-queue` on the CLI.
- **`box run` on the CLI queues too** (#93, 2026-11-25). It prints `queued job X, 2nd in line
  (waiting for room)` and follows the job through the queue and then in its box, since that
  process is there to hear when the job starts. Ctrl-C leaves the job queued: `box job X` follows
  it again, and `box cancel X` takes it off. No watcher or push is started for it. A run turned away by My PC (not a GPU run) is queued for a new
  throwaway box, not for the repo's or a named box.
- **The code is snapshotted when the job is queued.** The agent keeps editing after it hands the run
  off, so `box` sends the worktree as it is now. That covers uncommitted and untracked files, as a
  sync does: the snapshot is the git bundle `box run` already makes and pushes, with the commit at
  `refs/agent-box/<ref>`, less the commits the host already has ([box.md](box.md), #723). It goes to `boxd`, which keeps it in
  `/var/lib/agent-box/queue/<job>.bundle` until the job starts, and the job checks it out the way a
  run does. A tar was the first plan. The bundle was picked when it was built (2026-11-24), because
  it reuses `box run`'s snapshot and checkout unchanged. The bundle is deleted when the job starts or
  is cancelled, and it outlives 24 hours only for the restart case below, so the PC stays compute, not storage. The cap is
  2GiB in all; a run that would exceed it isn't queued (507 `queue-full`) and gets exit 75. An
  overflow host that is shutting down after idling refuses too (409 `draining`, docs/overflow.md).
- **Order: first in, first out, with one rule for fairness.** When a job can start, the next one is
  the oldest job from the session with the fewest jobs running. One agent's burst of ten can't hold
  back everyone else. A job starts when its size fits, so a small job can start ahead of a waiting
  large one that doesn't fit yet, until the large one has waited 15 minutes.
- **After 15 minutes a job gets the next room** (`dash.QueueHold`, #631). Until it starts, no job
  behind it gets a new box, however small, and neither does a run that skips the queue. Before this
  rule small jobs could take each bit of room as it came free: on 2026-12-22 a GPU job waited 89
  minutes while 35 later runs started.
  - Only the first such job in line holds the room. The next one holds it once that one starts.
  - A job moved to the front of the line still goes ahead of it.
  - A job whose box is already there (the repo's own box) takes no new room, so it still starts.
  - A job that more room wouldn't start doesn't hold any: every job in My PC, a GPU job while two
    boxes have the GPU, or while one has it and this one is too big to fit beside it (two of the `gpu` size in Shared), a job in the 30 seconds after Incus refused its launch, and a job too big for
    the mode's caps next to the boxes that don't end by themselves (services and held boxes).
  - The cost is idle room until enough boxes end: when CPUs are what is short, up to 3 for a medium,
    5 for a GPU job of the `gpu` size and 7 for a large.
  - 15 minutes comes from the 206 queued jobs of 2026-12-03 to 12-22: 9 in 10 started within 16
    minutes, so most never hold anything, and it is before the 20-minute nudge.
  - `box` checks the `holding` job in `/api/state` before a run that needs a new box or a kept
    throwaway, and sends the run to another host or the queue. Three kinds of run don't check: those
    of a `box` from before this, those with no host registry, and `--box` without `--host`.
- **The nudge.** A job that has waited 20 minutes gets one push: "still queued (why); run it locally
  and box_cancel <job> if you can't wait". The agent decides. Jobs queued over 24 hours are dropped,
  with a push saying so, except one whose cut-short start may have run it (below).
- **It moves if another host gets room first** ([below](#moving-to-another-host)).
- **Cancel:** `box_cancel` removes a queued job and deletes its snapshot.
- **On the dashboard:**
  - Overview shows a Queue section: each job's reason, agent, size, how long it has waited and why
    it waits.
  - Controls: cancel, and move to front.
  - History counts queued jobs and their wait times, next to refusals.

## Moving to another host

A job waits in one host's queue, though its run may be allowed on several. On 2026-12-24 jobs waited
28 to 42 minutes for the PC while Modal was starting others. So a waiting job looks elsewhere (#165):

- About once a minute, whoever follows the job (the laptop's watcher, or a `box run` that waits for
  it) looks for another host the run allows that can start it now. One whose repo box is running
  another job doesn't count: the job would only wait there too. If there is a host, it cancels the
  job where it waits, which `boxd` refuses once the job has started, so it never runs twice. Then it
  submits the same snapshot again.
- **Where it may go:** any host, unless `--host` names some: `--host pc,modal` keeps it to those two,
  and `--host pc` or `--box` to one, so it stays put. A run that a cloud host can't do (`--user`,
  `--keep`) doesn't go to one.
- **The ID changes**, since an ID names its host. The old ID still works on that laptop in `box job`,
  `box cancel` and `box pull`, and the result says `(was <old ID>)`.
- **It moves once.** If another run takes the room in between, the job goes to the back of a queue
  and stays there. If no queue takes it, the result says so (exit 75).
- One job moves at a time per laptop, so ten waiting jobs don't all leave for one free place.
- A job stays where it is while its laptop is asleep or off, and when it was queued by a `box` from
  before this. A cloud host has no queue to wait in (#775).

`box` keeps what a move needs in its state directory, in `<job>.plan`, until the job leaves the queue.

## Where it lives

`boxd` owns the queue. It already sees every box, the mode and the caps, and it is the one place every
laptop and agent reaches.
- The queue is a JSON file per job in `/var/lib/agent-box/queue/`, plus its bundle. It is
  crash-safe: on start, `boxd` reloads it, and drops a job without its bundle or a bundle without its
  job.
- **A start cut short doesn't run the job twice** (#373). `boxd` stopping, or My PC freezing the box
  mid-start, can leave a job queued. Each start leaves two marks in the job's file: `setup` before
  anything is launched, and `script`, with the box's UID, just before the start script runs. If a
  mark can't be written, the start fails there. A job left at `setup` never ran, so it is retried.
  One left at `script` may have run. That includes a start whose script was sent but failed, with no
  `.pid` or `.exit` found right after (#377): the job stays queued instead of being reported as never
  run, since an agent told that may run it again.
  - **It started** if a scan saw it, or if its `.log`, `.pid` or `.exit` is in the box. It isn't run
    again. On a stopped box its `.exit` is its result, and without one it is `lost`.
  - **It didn't start** if none of those files is in the same box. It goes back to `setup` and is
    retried. If its throwaway has stopped, it waits until that box is reaped, then gets a new one.
  - **If `boxd` can't tell** (a read failed, or the box is frozen), the job waits and other jobs go
    ahead. After a failed look, it looks again 30 seconds later or more.
  - **If the box is gone or replaced**, the job is `lost` and isn't run again. It keeps the
    cut-short start's time, so the agent hears that it was lost, not that it never ran.

  Until that's settled, the job can't be cancelled from the queue. `boxd` looks through Incus's file
  API, which mounts a stopped box's disk, and can do so in My PC. In Incus 7.6's source
  (read 2026-11-30), a failed mount is a 500, and a 404 can mean a missing box as well as a missing
  file. So after the reads, `boxd` checks that the box still has the same UID.

  v0.2.0 writes only a start time, so after an upgrade from it the job may have run and is settled
  the same way, without a UID. The box counts as the same one if this job was the last to reserve
  its setup, or if the box was made before the start. v0.2.0 also leaves that time on a job whose
  launch Incus refused for room. If that job has no box when `boxd` is upgraded, it is reported
  `lost` though it never ran.
- **Scheduling.** Each poll (3s), `boxd` works out what each job waits for: My PC, the GPU
  (`gpu-busy`, only while two boxes have it), or room for its size (`full`, for a GPU job too). A job on the repo's existing box needs no room, running or stopped (`boxd`
  starts a stopped one). `boxd` starts at most one job at a time; the caps are read again on the
  next poll.
- **Starting.** `boxd` starts a queued job by doing what `box run` does. It launches the box if
  needed (a throwaway, or the repo's box with box new's 2h expiry) or reuses it, then pushes the
  bundle and the `.meta`, protects the box from expiry, and runs the same start script.
  - The start script, payload and launch flags live in `internal/jobrun`, which both `box` and
    `boxd` use, so a queued job looks like any other.
  - A launch the caps refuse, or a failure in My PC, leaves the job waiting. Any other failure before
    the start script is sent drops it as `lost`; one after leaves it queued for a look in its box
    (#377). A throwaway launched for it is deleted if the start script hadn't been sent.
- **The job's name and key.** The name, `<box>.<id>`, is fixed when the job is queued; a
  throwaway's name gets its random suffix then. Its key changes when it starts:
  - while it waits, the key's time is `queuedAt`;
  - once it runs, the key's time is its real start, which `boxd` writes into the `.meta` as
    `startedAt`, next to `queuedAt`;
  - so the page gets `job-gone` for the waiting key, then `job` for the running one.
- **Throwaways and eviction.**
  - Once a queued job finishes and nothing else runs on its throwaway, `boxd` sets a 30-minute
    expiry so `box pull` and full logs remain accessible (the same applies to unread `box run`
    throwaways, #53; exit code and tail stay in `boxd`'s history once deleted, #90).
  - When a queued job needs room, `boxd` evicts kept throwaways first (soonest-expiring first) once
    their files are saved or their job was cancelled (`jobrun.FilesSaved`), or 3 minutes after job end (`jobrun.PullGrace`, #309).
  - Next come idle repo boxes (longest-idle first, #187), skipping any box with an active/starting
    job or manual hold. `boxd` evicts only the fewest boxes needed (or none), verifies UID, idle
    state, and hold before each delete, and pauses idle cooling during eviction so a stop never
    blocks the delete (#644).
  - Each eviction is recorded as a history control (`evict`), and `GET /api/queue/{job}` sets
    `evicted` to the winning job's name so `box pull` and `box job` explain why the box is gone
    instead of showing Incus's "Instance not found" (#143).
- `boxd` has no T3 access, so it doesn't push. The laptop's `box watch <job>` process (from the push
  design) follows the job while it is queued too, and sends the turn when it ends, or the nudge at 20
  minutes.

## API

The types are in `internal/dash` (`QueueRequest`, `QueueReply`). Every POST needs
`X-Agent-Box: 1`.
- **`POST /api/queue`** (multipart/form-data): a `request` part, then a `bundle` part.
  - `request` is `{box, new, size, gpu, checkout, ref, command, env, timeout, meta}`. `meta` is the
    `.meta` box would write.
  - It returns 201 with `{job, key, position, why}`.
  - A GPU run while the PC is in My PC gets 409 (`frozen`).
- **`GET /api/queue/{job}`:** one job by its name, whether it is waiting, running or finished. This
  is so `box watch` can follow it through its start.
- **`POST /api/queue/{job}/cancel`** (204) and **`/front`** (200, the `Job`): controls. Both get 409
  `not-running` once the job has started, and cancel also while a cut-short start may have run it.
- Queued jobs appear in `/api/state` as `Job.state: queued` with `queuedAt`, `position`, `why`
  (one of the refusal causes) and, on the one that gets the next room, `holding: true`.
- `/api/history` buckets carry `queued: {jobs, started, medianWaitSeconds, p90WaitSeconds}`: the
  jobs queued in the bucket (cancelled and dropped ones too), and the queued jobs that started in it
  with their waits' median (p50) and 90th percentile (p90).

## Implementation layout

1. **`boxd`:** queue store, scheduler, starter, and HTTP API.
2. **`box` (`cmd/box/queue.go`):** queueing on no room or pause, snapshot upload, `box watch`
   following queued jobs, 20-minute nudge, `--no-queue`/`queue: false`, and CLI `box run` queueing (#93).
3. **Dashboard:** Queue section on Overview and Jobs with position, reason, agent, size, wait,
   "nudged" badge, **Move to front**, and **Cancel**; waiting job detail page; `full`/`mypc`
   fixtures; and History queue counts with p50/p90 waits.
