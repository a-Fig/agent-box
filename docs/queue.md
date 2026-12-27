# The queue

A run that can't start now waits instead of falling back to the laptop. `box job <id>` follows it,
and `box cancel <id>` takes it off. For the commands, start with [Using `box`](box.md).

There are two lines:

- **The fleet's queue** is the usual one. The [fleet manager](cloud.md#choosing-a-manager) keeps one
  line for every host, PCs and clouds alike (#844).
- **[A PC's own queue](#a-pcs-own-queue)** is in its `boxd`, and is for that PC only. Runs go there
  when there is no fleet manager, or it doesn't answer, and when only that PC can take them. Those
  last keep their place in the fleet's line ([waiting on the PC](#waiting-on-the-pc)).

## Why

Before the queue, a run with no room (the caps were full) or a paused PC (My PC) got exit 75,
and the agent ran the command on the laptop, often the starving laptop that offloading exists to
spare. Once results arrive as a pushed turn (see the push design in [DESIGN.md](DESIGN.md#pushing-results-to-the-agent)), an agent doesn't need
to sit and wait. So it can hand the run to a queue and keep working.

At first each PC had the only queue there was, and a cloud host had none. A job waited in one PC's
line though its run was allowed elsewhere: on 2026-12-24 jobs waited 28 to 42 minutes for the PC
while Modal was starting others. Jobs could then move (#165), but each laptop decided that on its
own, so a run just sent could take the place a job had waited half an hour for. One line for all
hosts replaced that (Tyler, 2026-12-26).

## The fleet's queue

**The order is central, and the code stays with the agent.** The manager holds a ticket for each
run: its size, agent and session, the hosts it may use, and what it needs (a GPU, how long). It has
no code, command or environment. When a place opens, the manager gives it to the next ticket, and
`box` on the agent's computer sends the code to that host and starts the run, as if it had just been
sent.

- **Every run asks first**, even when there is room, so none takes a place another has waited for.
  `--box` runs don't: they go to a box that is already theirs.
- **Whose turn it is:**
  1. Runs the owner moved to the front, the last one moved first.
  2. Runs that smaller runs have passed by at least their own CPUs on a user-managed host, oldest
     first (#847).
  3. The oldest run of the session with the fewest going, so one agent's burst of ten can't hold
     back everyone else.
- **A small run can go ahead of a big one that doesn't fit on a PC or other user-managed host**,
  until smaller runs totaling at least the big run's own CPUs have passed it there (for example,
  two `small` runs past a `medium`, or two `medium` runs past a `large`), or the owner moved it to
  the front. Then it gets the next room on that host: no other run gets a new box there.
  - Any older waiting run blocked only by room on that host gets credit when a smaller new-box run
    starts ahead of it (even when the smaller run went first under fairness), at most one waiting
    run per session per pass so one session's backlog can't override fairer sessions.
  - Runs reusing their repo's own box, runs on cloud hosts (whose slots are one per run and never
    fragment), and same-size runs taking turns under fairness never count. Runs started directly on
    a PC outside the fleet's queue (such as `--box` or an older `box` client) aren't tracked by the
    fleet manager.
  - A reservation that is released, cancelled or expires before `/start` undoes its pass credit;
    `/start` commits it.
  - A job holds at most one user-managed host (one it earned the hold on, or its best one for a
    front-moved run), and never holds a host that room alone wouldn't start it on (My PC, GPU busy,
    offline, or too small). Cloud-eligible smaller runs behind it still spill to Modal or Daytona.
- **Which host:** the highest-priority one it may use that has room, by the
  [tier list](box.md#routing-fleet-tier-list-and-onoff-controls). With the PC full, a run goes to
  Modal at once, then Daytona, if that host can do it and its monthly cap allows.
- **A host can have a queue wait** (#886): how long a run is in line before that host may take it, to
  spare a paid host or a laptop someone is using. It is set on the host's page or with
  `box hosts set <name> --queue-wait 5m`, both with the host token.
  - It counts from the shortest wait among the hosts that can run the job, where a host with none set
    has 0. With a laptop at 2 minutes and a cloud host at 5:

    | Hosts that can run it | The laptop takes it after | The cloud after |
    |---|---|---|
    | the PC, the laptop, the cloud | 2 min | 5 min |
    | the laptop, the cloud | at once | 3 min |
    | the cloud | | at once |
  - A host that is only full or busy counts as one that can. One that is off, not answering, in My PC,
    over its cap or too small doesn't. So when the PC is turned off or goes into My PC, its runs move
    on at the next check. One that loses power or its network counts as full until its last report is
    3 minutes old.
  - It is a floor, not a promise: a run waits longer when every host is full. It is as exact as
    `box`'s checks, which are 15 seconds apart. A run moved to the front waits it too.
  - Runs that [can't wait](#behaviour) skip it: they would get exit 75 beside a free host.
- **A place is kept for a minute** while the code is sent, and `box` renews it for as long as that
  takes. Right before the command starts, `box` confirms with the manager; if the place was given
  away meanwhile, nothing starts and the run is back in line.
- **A host that can't take it after all** (room the manager couldn't see was gone, a cap was
  reached) hands the ticket back, and the run gets the next host or goes back to its place. The
  manager sends nothing else to that host for 2 minutes (15 for a cloud host at its monthly cap), or
  until the host reports or one of its runs ends. A cloud host doesn't report its room, so for the
  next 2 minutes it is offered one run at a time, first in line first.
- **A computer that is asleep misses its turn.** Its run needs the computer to send the code. A
  ticket nobody has asked about for a minute is skipped, keeps its place, and goes when the computer
  is back. A run [waiting on the PC](#waiting-on-the-pc) doesn't need its computer.
- **Something has to follow the run:** the watcher `box` leaves behind in a T3 thread, or the
  `box run`, `box job` or `box_run` call that waits for it. If you stop that with Ctrl-C, the run keeps its
  place, and `box job <id>` follows it again.
- **The ID changes when it starts**, since an ID names its host. The old ID still works on that
  computer in `box job`, `box cancel` and `box pull`, and the result says `(was <old ID>)`.
- **The owner can move a run to the front**, on the dashboard or with `box front <id>` (#470). Both need the
  host token, which agents don't have.
- **After 20 minutes** the agent gets the same nudge as [below](#behaviour), and after 24 hours the
  run is dropped, with a push saying so.
- **When the manager doesn't answer,** a new run goes straight to one of your own hosts, or to a PC's own
  queue, and none goes to a cloud host, whose spend only the manager knows
  ([cloud.md](cloud.md#one-count-for-every-computer)). A run already in the fleet's line waits for the
  manager to come back. A new run then waits out no queue wait, since the manager keeps those.

What can't wait is the same as [below](#behaviour): those runs get exit 75 when no host has room.

**On the agent's computer**, `box` keeps the run in its state directory: `<job>.plan` has what to
run, and the snapshot is a commit in the worktree's own repo that no branch names. `cmd/box/fleet_ticket.go`
lists the other files. All the runs waiting on one computer ask in one request, every 15 seconds.

**On the manager**, nothing runs between requests. Each one that asks for a place works the whole
line out again, from the tickets and each host's last reported state. `internal/controller/queue.go`
and the Worker's `controller/src/queue.js` do the same, and are tested against the same
[scenario](protocol/controller-v1/queue-scenario.json). The routes are in
[controller-protocol.md](controller-protocol.md#the-fleets-queue).

### Waiting on the PC

A run that only one PC can take doesn't need to keep its code on the agent's computer. So when it has
to wait, `box` sends it to that PC's own queue at once, and its ticket stays in the fleet's (#850,
Tyler 2026-12-26). The laptop can then be closed: the PC starts the run by itself, and the result
reaches the agent once its laptop is back.

- **Which runs:** those pinned to the PC with `--host` (`host` on `box_run`), those with `--user`
  while the PC is the only host that isn't a cloud, and every run of a fleet that is just the PC. A
  run with `--keep` can use cloud hosts too, unless the fleet manager
  [can't keep their files](cloud.md#files-cloud-runs-keep). An agent told that its laptop will be
  closed pins the run. The price is that a pinned run can't go to Modal or Daytona when they have
  room first.
- **It doesn't skip the line.** The manager still says whose turn it is, and the owner's front button
  and `box front` still move other runs ahead of it. `boxd` asks about its tickets every 15 seconds,
  as `box` does, and starts a run only on its turn, even if there is room before that.
- **A turn the PC has no room for after all** goes back to the manager at `boxd`'s next check, and the
  run keeps its place.
- **Taken out of either queue, it leaves both.** The dashboard and `box jobs` show it once, and the
  dashboard's row has the reason and command, which `boxd` knows.
- **When the manager hasn't answered for 3 minutes,** the PC goes by its own order below until the
  manager is back. A PC that is off or asleep misses its turns and keeps its runs' places.
- **An overflow host isn't sent runs this way**, since it shuts down when idle, nor is a `boxd` from
  before this (its `/api/state` has no `queueTicket`). Their runs wait on the agent's computer.

## A PC's own queue

`boxd` keeps this one, and it knows only its own PC. It takes the runs `box` sends while the fleet
manager doesn't answer, every run that finds no room in a setup without a manager, and the runs
[only it can take](#waiting-on-the-pc). A run stays in it until it starts there. The code goes along,
so it starts even when the laptop sleeps.

### Behaviour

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
  overflow host that is shutting down after idling refuses too (409 `draining`, [overflow.md](overflow.md)).
- **Order: first in, first out, with one rule for fairness.** When a job can start, the next one is
  the oldest job from the session with the fewest jobs running. One agent's burst of ten can't hold
  back everyone else. A job starts when its size fits, so a small job can start ahead of a waiting
  large one that doesn't fit yet, until smaller runs totaling at least the large one's own CPUs have
  passed it.
- **After smaller runs totaling its own CPUs pass it, a job gets the next room** (#631, #847).
  Until it starts, no job behind it gets a new box, however small, and neither does a run that skips
  the queue or a run waiting on a fleet ticket (whose turn goes back to the manager until the
  holding job starts). Before this rule, small jobs could take each bit of room as it came free: on
  2026-12-22 a GPU job waited 89 minutes while 35 later runs started. Counting passed CPUs replaces
  the earlier 15-minute timer: under a flood of small runs a big job locks room after a few passes
  instead of waiting 15 minutes, transient gaps still take one or two small runs instead of sitting
  idle, and same-size runs taking turns under fairness never override fairer sessions. Each smaller
  run credits at most one older waiting job per session so a single session's backlog can't jump
  ahead of fairer sessions.
  - Direct runs that launch a smaller box while a job waits for room count toward its passed CPUs
    too.
  - Only the first holding job in line holds the room. The next one holds it once that one starts.
  - A job moved to the front of the line still goes ahead of it, and holds the next room itself if
    it doesn't fit yet.
  - A job whose box is already there (the repo's own box) takes no new room, so it still starts and
    counts for nothing against waiting jobs' pass budgets.
  - A job that more room wouldn't start doesn't hold any: every job in My PC, a GPU job while two
    boxes have the GPU, or while one has it and this one is too big to fit beside it (two of the `gpu` size in Shared), a job in the 30 seconds after Incus refused its launch, and a job too big for
    the mode's caps next to the boxes that don't end by themselves (services and held boxes).
  - The cost is idle room until enough boxes end: when CPUs are what is short, up to 3 for a medium,
    5 for a GPU job of the `gpu` size and 7 for a large.
  - `box` checks the `holding` job in `/api/state` before a run that needs a new box or a kept
    throwaway, and sends the run to another host or the queue. Three kinds of run don't check: those
    of a `box` from before this, those with no host registry, and `--box` without `--host`.
- **The nudge.** A job that has waited 20 minutes gets one push: "still queued (why); run it locally
  and box_cancel <job> if you can't wait". The agent decides. Jobs queued over 24 hours are dropped,
  with a push saying so, except one whose cut-short start may have run it (below).
- **Cancel:** `box_cancel` removes a queued job and deletes its snapshot.
- **On the dashboard:**
  - Overview shows both lines: each run's agent, size, how long it has waited and why. The fleet's
    has no reason or command, since those stay on the agent's computer, unless the run
    [waits on the PC](#waiting-on-the-pc).
  - Controls: cancel, and move to front.
  - History counts queued jobs and their wait times, next to refusals.

### Where it lives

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

### API

The types are in `internal/dash` (`QueueRequest`, `QueueReply`). Every POST needs
`X-Agent-Box: 1`.
- **`POST /api/queue`** (multipart/form-data): a `request` part, then a `bundle` part.
  - `request` is `{box, new, size, gpu, checkout, ref, command, env, timeout, meta}`. `meta` is the
    `.meta` box would write. `ticket` is its place in the fleet's queue, if it has one.
  - It returns 201 with `{job, key, position, why}`.
  - A GPU run while the PC is in My PC gets 409 (`frozen`).
- **`GET /api/queue/{job}`:** one job by its name, whether it is waiting, running or finished. This
  is so `box watch` can follow it through its start.
- **`POST /api/queue/{job}/cancel`** (204) and **`/front`** (200, the `Job`): controls. Both get 409
  `not-running` once the job has started, and cancel also while a cut-short start may have run it.
- Queued jobs appear in `/api/state` as `Job.state: queued` with `queuedAt`, `position`, `why`
  (one of the refusal causes) and, on the one that gets the next room, `holding: true`. One with a
  place in the fleet's queue has `ticket`, and its `position` and `why` are that queue's.
- `/api/history` buckets carry `queued: {jobs, started, medianWaitSeconds, p90WaitSeconds}`: the
  jobs queued in the bucket (cancelled and dropped ones too), and the queued jobs that started in it
  with their waits' median (p50) and 90th percentile (p90).
