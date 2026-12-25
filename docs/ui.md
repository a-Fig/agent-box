# The dashboard: a page and an app for people

The dashboard shows what machines, boxes and jobs are doing, and gives the owner the same
controls from the laptop, the PC and a phone.
Open it with `box ui` or `box app`; start with [Shape](#shape) for the moving parts, or jump to
[When the PC can't be reached](#when-the-pc-cant-be-reached) when it does not open.

_Origin: planned 2026-11-24, and revised the same day after a Fable review. Tyler: "a UI & app, like I have
with murmur. Something very clean & modern & light weight that gives me visibility & control into
machines, boxes, agents, what they are doing, historical data & use cases", running on the laptop
and on the PC, "both [with] the same level of control"._

## Shape

One server, one page, three ways in.

- **`boxd`** is the server: a Go binary in the `agents` distro on the PC, run by systemd. It is
  the one source of truth: it watches Incus, keeps the history, serves the page and its JSON API,
  and carries out the controls. One server means the laptop, the PC and a phone see the same thing
  and can do the same things, with nothing to keep in sync.
- **Reached over the tailnet only**, at `https://agent-box.<tailnet>.ts.net` (port 443), through
  `tailscale serve`, which gives it HTTPS and tells it who is asking. `boxd` itself listens on
  127.0.0.1 only.
- **The page** is static files embedded in `boxd`: plain HTML, CSS and JS with no framework and no
  build step, like Murmur's `internal/web/static`. It follows Murmur's look (Tyler, 2026-11-23):
  its tokens and components, and its three themes, Dim by default (Tyler's choice) with Light and
  Dark, switched on the Settings page and remembered in the browser's `localStorage`.
- **Ways in:**
  - `box ui` (laptop) opens the page in the browser.
  - `box app` (laptop) opens it in a window of its own, through
    [glaze](https://github.com/crgimenes/glaze), as `mur app` does (see Murmur's
    `docs/design/desktop.md`). On Windows it also keeps an `agent-box` shortcut in the Start
    menu, which carries the AppUserModelID `dev.afig.agentbox` that the window's process takes,
    so the window's taskbar button pins as the shortcut and starts `box app` again
    (`internal/desktop/launcher_windows.go`, ported from Murmur's).
  - The tray on the PC has an **Open dashboard** item, which opens the same window
    (`boxtray.exe --dashboard --url <url>`, a process of its own), or the browser if the window
    can't be made.
  - Any browser on the tailnet, a phone included.

### Why a server on the PC rather than `box ui` serving from the laptop like `mur ui`

- History has to outlive the laptop being asleep.
- The PC's view has to work when the laptop is off.
- A laptop-side server would need a second copy of every control for the PC.

Incus's own UI stays on port 8443, for raw admin.

### When the PC can't be reached

`boxd` lives in the distro, so it is gone whenever the PC is off or asleep, or WSL has stopped. With
the WSL shutdown on, it stays gone in My PC until the mode changes (DESIGN.md, Memory). Otherwise the
tray's **Release memory** stops the distro until the enforcer restarts it, usually within a minute.
When the tray sees the distro running again, it drops the shared WSL VM's cache once (DESIGN.md,
Memory). During the outage, the page shows "PC unreachable", names the
likely reason (asleep, or memory released from the tray), and retries every 10s. A
browser that can't load the page at all shows its own error, so `box ui` only opens the address.
`box app` starts on the page's copy built into `box`, served on loopback, where every `/api` call
fails as the PC's would, and `/api/state` first checks whether the PC answers now: the page's
"Connecting" and "PC unreachable" screens and its 10s retry are the same, and once the PC
answers, the window goes to it (2026-11-24).

## Who may look and act

- **Who gets in.** `tailscale serve` adds `Tailscale-User-Login` to each request and strips any
  copy the client sent. Tagged devices (the Vi phones) and Funnel traffic get no such header.
  `boxd` accepts a request only when that login is in `"owners"` in `/etc/agent-box/boxd.json`;
  `setup-host.sh` writes Tyler's login there.
  - Users from other tailnets who were shared in do get a login header, so the check is an
    allowlist that fails closed when it is empty.
- **The login names Tyler, not a person at a keyboard.** Agents on the laptop also arrive as Tyler,
  so they could call the controls too. This is accepted. Every control is written to the
  history with the caller's tailnet device (from `X-Forwarded-For`, looked up with
  `tailscale whois`), and the page shows it.
- **That includes the mode**, which agents' restricted certs can't change themselves. Tyler is
  fine with that (2026-11-24): the log shows which device switched it.
- **Requests from other sites.** Controls are `POST` only, with a JSON body and an `X-Agent-Box: 1`
  header. Another site can't send that without a CORS preflight, which `boxd` never grants.
- **Agents' text is shown, never run.** Commands, branches and log tails are written by agents.
  The page sets them with `textContent` only, never as HTML, under a strict Content-Security-Policy
  (`default-src 'self'`, no inline script).
- **The spike (step 0) on the PC, 2026-11-24.** `boxd` behind `tailscale serve` answered the
  laptop with its owner's login. A `Tailscale-User-Login` header the laptop sent itself was
  replaced by the real one. A request to `127.0.0.1:7766` with no header got 403 `not-owner`. From
  inside a box, `127.0.0.1:7766`, the bridge gateway's `:7766`, and the node's tailnet address on
  80 and 443 all failed to connect, although the box resolves the `ts.net` name (public DNS
  answers with the tailnet address): `tailscaled` binds its serve listener to `tailscale0`. A
  request from a tagged device wasn't tried (none could run one); `boxd` lets in only listed
  logins, so a tagged device's missing header, or its `tagged-devices` pseudo-login, is refused
  either way (`internal/boxd` tests). Chrome on the laptop (through the Claude in Chrome
  extension) couldn't open the page or Incus's own UI on 8443, while `curl` reached both, so that
  is a browser network setting to look at in step 5, not `boxd`.
- **Boxes can't reach `boxd`.** A test from inside a box checks that neither the distro's
  `127.0.0.1:7766` nor the serve address answers: boxes are on `incusbr0` with no route to the
  host's loopback, and the host keeps them off the tailnet ([ports.md](ports.md#what-it-must-not-do)).
- **The repo is public:** the tailnet name and logins live in config on the PC, never in code.

## What it shows

**Overview**, the first screen, answering "what's happening on my PC right now":
- each machine (today the PC; later guest hosts, #8): its mode (Full, Shared or My PC), a mode
  request waiting to be applied, what fits now (`box status`'s room), the caps against what is allocated, and whether the tray is alive. A host where boxd
  doesn't run in WSL (`noTray`), such as a Linux server from `provision/setup-host.sh`, has no
  tray by design: the page says its mode is fixed, with no mode switch and no "nothing is
  enforcing" warning. A PC whose tray stopped or never started still warns (#379);
- the fleet in one line: its CPUs and memory, what boxes use of them, and what is open to agents
  (#294). On Cloudflare it leaves out hosts not heard from for 3 minutes, whose readings are as old
  as their last report. It counts the machines themselves, while the card's Box CPUs and Box memory
  are what boxes hold of the project's caps, and the CPU cap can be more than the machine's CPUs:
  a box's CPU limit sets no CPUs aside. A host's page splits each of its CPUs, memory and GPU into Windows and apps, WSL, boxes,
  promised to boxes, open to agents and kept for the owner;
- each box: name, repo, size, state, memory and CPU use, and its expiry;
- running jobs: command, agent, repo and branch, how long they have run, and a live log tail.

**Boxes**: every box with its full state, and the host it is on (#753). A row opens in place (a click, or Enter on its name) to
show the job running there now, with its log's last lines, or how long the box has been idle, and
the jobs it ran before, each linked to its page (#184, 2026-11-25).

**Jobs**: running and finished, filterable by repo, agent, kind, host and result. Each says which
host it runs on: a PC, or a cloud host such as Modal or Daytona, whose jobs `box` reports as they start and end
(#753). A cloud job shows only its log's last 2KiB, can't be cancelled here and isn't in History. A
PC's own page lists that PC's jobs and the cloud's; Cloudflare's lists every host's. A PC's job shows
its whole log, from the box or, once that is gone, from the copy `boxd` keeps for 7 days, and only
its last 2KiB after that. While its box runs, a job's page
can also browse its checkout and download a file of it, as `box pull` does (#461): folded until
**Browse files**, a folder at a time, and refused once a later job replaced the checkout. Not on
Cloudflare, which doesn't carry the box's files.

**The sidebar** (#286, 2026-11-27) lists the daily pages (Overview, Boxes, Jobs, History), then
**Fleet**: each PC and configured cloud host (Modal #278, Cloudflare controller #277) as a link to
its page with a one-line status summary, using `hostKind` in `host.js` for per-kind labels and
icons. boxd forgets the cloud hosts when it restarts, until a `box` reports them again, so `box app`
also lists the ones in the laptop's `hosts.json` at once, "Checking…" until each answers. Its foot mirrors Murmur's: connection status, Settings button, and an out-of-step notice
linking to a host's page if its builds have drifted past the 2-hour auto-update window. A newly
published release does not trigger a notice, since both builds install it within the hour.

**Connections** (`#connections`, #410, 2026-12-09), the last entry under Fleet: everything box
runs on, and adding, changing or removing it. What box runs on is the laptop's (`hosts.json`,
token files, the `modal` and `wrangler` CLIs), not the PC's, so the page does this only in
`box app`'s window, whose `window.boxConnections(op, arg)` binding runs `box setup` and
`box hosts set|remove` on the laptop (`cmd/box/connections.go`) and returns what they printed.
The same binding runs `box cloud stop` and `box cloud resume` for a cloud host's page (#459), its
**Stop jobs** and **Resume runner**, which a browser tab leaves out: the runner's token stays on
the laptop. Each
form is a command's flags, drawn from `connKinds` in that file, so a new kind of host is one entry
there plus its setup command. Today Modal, Daytona and the fleet controller connect from the page (the controller with `box setup cloudflare`, #464, or on a host as below, and only while there is none: setting it up again makes new tokens every host must copy, so that stays a terminal command); the PC shows its setup instructions, and every host can be changed (priority, a PC's role and waker, and a runner's limits and
pause) or removed. Secrets go to `box setup` on stdin and never come back to the page. In a browser
tab, the page lists the hosts it knows and the commands.

The page asks for its list in parts, because a host can be slow: a Modal runner that has been idle
took about 9 s to answer, and about 1 s after that (measured 2026-12-25). `hosts` reads the laptop's
files and asks nobody, so every row is there at once. Then `probe` asks one host each and `fleet` the
controller, all at the same time, and each row fills in as its answer comes. Checked again, a row
keeps what it last said until then. The order shows from the laptop's copy, and can be moved once
the controller has answered, and every host it doesn't name. `list` is the whole answer in
one, for a page or a `box` from before
these: the page comes from the PC and the ops from the laptop, so their versions can differ.
`internal/dash/devserver/loading.test.mjs` checks it.

With a fleet controller, Connected is its tier list (#539, `assets/order.js`): numbered tiers in the
order box tries them, hosts that share a number in one tier. A host is dragged into a tier or
between two for one of its own, and arrows do the same one step at a time, for a keyboard or a
touch screen. Each move saves the whole list. Its numbers keep free before metered for hosts it
doesn't name, which have 0 (a PC), -1 (overflow) or -2 (cloud): the first tier with a cloud host
is -1, and with no cloud host the last tier is 1. The list is the manager's, so it holds
for every laptop; the Change form then has no priority. In `box app` the op `order` saves it with
the manager's host token, which `box setup` leaves in `controller-host-token`, beside the client
token, on the laptop it ran on: agents use only the client token, and the order decides when paid
runs start. A laptop without that file shows the order and says why it can't be changed there.

Each host there also has **On/Off** (#568): while one is off, no laptop's box starts or queues a run
on it, and its row says who turned it off and when. `box app` saves it with the op `off`, which is
`box hosts set --off` ([box.md](box.md)).

A browser tab changes both too. The controller's own page on Cloudflare saves them as the signed-in
owner. A PC's own dashboard passes them to the controller with the PC's host token, as its pause on
cloud launches does (Tyler, 2026-12-10), so whoever may press its other controls may change them; an
owner sign-in is #565. boxd keeps a copy for that page (`SyncFleet`, read once a minute) and sends
it as the `fleet` event. Neither page can know a laptop's own priorities, so a host the list
doesn't name is shown apart, below the tiers. A PC with no controller shows the plain list of hosts.
`internal/dash/devserver/order.test.mjs` checks all three.

The fleet controller has one home, Cloudflare or one of the owner's hosts (#357, #530), so its two
kinds share a `slot` in `connKinds`. Its row under Connected says which: "On Cloudflare", or "On
pc's boxd" with the host's name from `hosts.json`; a move not yet carried
([cloud.md](cloud.md#moving-the-manager)) shows there as a warning. With none, **Fleet controller
on a host** sits beside Cloudflare under Add. Its form is one choice among the hosts in
`hosts.json` that have a tailnet `dashboard_url`, and above it the page shows what
`box setup manager` says of each (each is asked what it is), so a host that sleeps is named, and marked "(sleeps)" in the choice, before anything is written. Connect runs
`box setup manager --url`, which writes the laptop's side; the steps for each host stay on the
page, since box can't write a host's `/etc/agent-box`. With a controller set, neither kind offers
Connect: moving it has steps on every host and stays a terminal's job, and each row names the
command.

Below them, **Agents** (#466) lists the coding agents `box join` would set up on the laptop
(Claude Code, Codex, Antigravity, one row per config folder, T3 Code's Claude homes included) and
whether box's MCP server, skill and (for Claude Code) hook are in each, read from the agents' own
config files (`cmd/box/agents.go`), so it runs no agent CLI. **Join** and **Leave** (with a confirm) run `box join` and `box join --leave` for all
of them at once, as the command does; there is no per-agent switch. An agent whose CLI isn't on
PATH can get only the skill, and its row says so. With none found, the section shows the server
entry to add by hand. Like the rest of the page it is in box app only.

**A host's page** (`#fleet/<id>`, #289) holds everything the page knows about one host: its
name, which the pencil beside it changes (#291), the mode switch, caps and room (the card
Overview shows), its running jobs, queue and boxes, its boxd and tray builds with **Check for updates**, the enforcer, box sizes, caps, expiry times and GPU
availability. Check for updates compares the running builds with the latest stable release on
GitHub. It downloads release metadata only. The latest release reads as unknown until the first
check succeeds. Boxd keeps the last successful result in memory, so it starts fresh after a
restart. `Machine.Config` carries the sizes, times and GPU flag (boxd needs `/dev/dxg` and a project that doesn't block GPU devices, as `box` does (`block`, or the key unset on a `restricted=true` project, where Incus defaults it to block); a cap set to 0 reads 0, an unset one "no limit"); a host with no tray or no GPU says so.
`internal/dash/devserver/host.test.mjs` checks it in a browser against the devserver.
Its **Notes** (#499) are what the owner and agents know about the host that box can't measure
([box.md](box.md), "Host notes"): the owner's prose and specs, each with who set it and when, and
agents' observations, newest first. **Edit notes** changes the prose and specs, from the revision
read: a change made meanwhile is refused, the text stays in the form, and **Load their version**
starts again from theirs. The observations stay as agents wrote them. Notes live on the fleet
manager, and a host's token reads them but can't write them, so where they can be changed depends
on who serves the page: on Cloudflare (by the owner's Access email), on a boxd that is the manager
(by the device), and in `box app`, through its window binding with the laptop's client token (by
`owner`, as `box hosts notes edit` records it). Any other boxd shows them read-only and says
where to change them. `internal/dash/devserver/notes.test.mjs` checks the card.

**Settings** (2026-11-26, #158; trimmed by #290) holds only what can be changed here: the
theme and whether running jobs' logs start folded (#325), both saved in this browser, and above
them **Updates** (#329, `updates.js`) and **History** (#337, `keep.js`), saved on each host.
History is how long the host keeps its jobs and usage; a shorter time asks first, since it deletes
what is older, and a boxd from before #337 has no row. A host's name and mode stay on its own
page (Tyler, 2026-11-28). Updates is Murmur's Settings → About and Updates in one row per host
(titled with the host's name): a line with what boxd and the tray run,
"Up to date" or what's out on the host's channel, and when boxd last checked; the switch Off /
On / On, nightly, written only on a press; and **Go back to stable** while either part runs a
nightly that isn't held. Notes under it say when `AGENT_BOX_NO_UPDATE` overrides the switch and
what a hold does. The host's page keeps the builds and Check for updates. Only the tray writes
the mode key; the update keys are boxd's, as the name is (docs/releasing.md, Channels). A boxd
from before #329 sends no `updates`, and its row isn't shown. In box app's window only, a last
row, **This laptop** (#465), does the same for the laptop's own box through
`window.boxConnections` (ops `self`, `update`, `channel`, `rollback` in `cmd/box/connections.go`):
what it runs and what `update.json` last saw (and when a rollback or `AGENT_BOX_NO_UPDATE` keeps
a release out), the same switch (`box update --channel`; not on a dev build), Update now (Check for
updates when up to date) and Roll back (with a confirm) when there is a build to go back to. box
app checks before it opens the window and hourly while it is open, as box mcp does (#551). An
update installed while the window is open is used by CLI calls and the next window, and the row
says to reopen it. A box app from before #551 sends no `running`, and the row then says box mcp
installs. It asks GitHub nothing until a button is pressed, and asks box again each time Settings
opens. These ops skip the Connections binding's lock; `update.lock` keeps updates apart.

**History**: charts over a day, a week or 30 days:
- jobs per day by result;
- box-hours by size;
- what agents use boxes for: jobs by kind (see Use cases below);
- the busiest repos and agents;
- how long passed and failed jobs take: a box plot (p10–p90 whiskers, p25–p75 box, p50 median,
  average, and p1 and p99, or the shortest and longest job when there are under 100) on a log or
  linear scale, figures only for the median and the two ends and the rest on hover over each part,
  with a toggle back to the figures table, by result, size, repo or kind, and the median per repo;
- how full each size gets: its jobs' CPU and RAM at p50 and p90, how many filled them, and how many
  would fit the next size down, without jobs that shared a box or that boxd read too little of;
- how each size's boxes spend their time, the room they hold with no job, and how much of that
  passed while jobs were queued (`usage.js`, #337);
- a mode timeline, with the runs it turned away (refusals) and the runs it queued, so it is
  plain what My PC costs agents;
- how long queued runs waited, per hour or day: a column to the median (p50) with a faint cap to
  p90, and the range's two on the queued tile;
- memory in use against the cap.

## Controls

The same set everywhere, since everywhere is the same page.

| Control | What `boxd` does |
|---|---|
| Mode: Full / Shared / My PC | writes `user.agent-box.mode-request` as `{mode, at, by}` (by = the device) on the project. See the mode handshake below. |
| Rename a host | writes `user.agent-box.name` on the project, or unsets it for an empty name, which goes back to `machineName` in `boxd.json` (#291). At most 40 characters on one line, with no format characters such as bidi overrides. Only a label: agents and `box` address the host by its ID |
| Cancel a job | what `box cancel` does, except that it doesn't leave the `.cancelled` mark that keeps the agent's watcher quiet, and it adds "box: cancelled from the dashboard by <device>" to the log, so the agent hears that the job ended and why |
| Delete a box | `incus delete --force`. The page confirms only when a job on that box is starting, running or paused, or ended within the last 2 minutes (#247); otherwise the first click deletes. boxd rechecks on an unconfirmed request and refuses with the warning when work appeared after the page's last update |
| Publish or close a box's port | sets `user.box.port` on the box, or clears it for port 0, as `box expose` does (#460, [ports.md](ports.md)). From the box's opened row on Boxes; the page asks for the port first. Not on Cloudflare: the controller doesn't carry it |
| Extend a box | adds 1h, 4h or 24h to `user.expires` and holds the box until then (`user.box.hold-until`): a job's end or a launch short of room won't take that time (#198) |
| Make a box or a service box | **New box** on Boxes, in box app only (#462, #463). **Box**: size, the GPU or not (asked when every PC has one), time to keep it, an optional name and reason, as `box new`. **Service**: name, size (no GPU), command, optional port to publish, reason, as `box service add` ([services.md](services.md)). box app runs the same `box` code on the laptop through `window.boxConnections`, so the room, My PC and GPU checks, the spare-box reclaim and the refusals are box's own; the dialog stays open until box answers and says a refusal in plain words. A browser tab has no laptop to run it on and shows no button. It goes to the laptop's default PC, as `box new` does |
| Let a computer use this host | answers a request from `box setup` on a new computer (#757, [box.md](box.md#joining-agents)): a banner on Overview and the host's page with the computer's Tailscale name and its code. Requests live in `boxd`'s memory. Not on Cloudflare |
| Remove a computer | takes its certificate out of Incus's trusted ones, after a confirm. The host's page lists those limited to the `agents` project; one trusted for all of Incus isn't shown |
| Move a queued job to the front | reorders boxd's queue (docs/queue.md) |
| Cancel a queued job | takes it out of the queue and deletes its snapshot, after a confirm on the page |

- **Not on the page:** stop or start a box (a stopped box still holds the caps) or run commands.
  Agents run work; the page watches and steers. Making a box by hand is the exception (#462): to
  hold room for an agent ahead of time, or to get the GPU.
- **Release memory stays tray-only**, because it stops `boxd` itself, briefly.

### The mode handshake

- **The tray stays the only writer of `user.agent-box.mode`.** `boxd` writes only
  `mode-request`. Both patch single keys (`incus project set`, or a PATCH of one key), never a PUT
  of the whole project config.
- **The tray applies a request** within one tick: it saves the request to `boxtray.json`, then
  clears the key.
  - A request older than 10 minutes is dropped, so one written while the tray was down isn't
    applied days later.
- **The chosen mode lives in the project: `user.agent-box.chosen`** (`{mode, at}` JSON), written by
  whichever enforcer is active when a click or a request is applied. The tray and the headless
  enforcer both adopt it when they start enforcing, so a pick made from the page while nobody is
  logged on survives the hand-over in both directions. `boxtray.json` is the tray's local copy: it
  seeds an empty project once, and every adopted pick is saved to it. The headless enforcer's Full is
  only the default until something is chosen.
- **The last choice wins**, whether it was a tray click or a page request. The tray compares the
  request's `at` with the time of its own last click.
- **The tray writes `user.agent-box.tray-seen`** (RFC3339 UTC) every 30s, plus `user.agent-box.enforcer`
  (`tray`, or `headless` while nobody is logged on). That is the dashboard's "tray alive" signal, and it
  explains a request that isn't being picked up. The headless enforcer applies requests too (see
  below), so `enforcer` only says who is in charge.

## Data

### Agent identity

`box run` records who asked, in `/work/.box/<job>.meta` (JSON) next to `.log` and `.exit`:
- the reason: one or two sentences from the agent on why this run needs a box. Tyler asked for it
  (2026-11-24). `box run --reason` and `box_run`'s `reason` are required, from 10 to 300
  characters (a `box_run` from a session with an older tool list that leaves it out is recorded as
  `(no reason given) <command>`, with a notice), and `box new` takes one too (stored as `user.box.reason`). The page shows it as the
  job's headline;
- the command, and its `kind` (see Use cases below);
- the repo (remote URL without credentials), branch and commit;
- the laptop's hostname and the worktree path;
- the client: `box mcp` takes the MCP `initialize` `clientInfo` name and version, for example
  `claude-code` or `codex`; the CLI says `cli`;
- the session, as `session` and `sessionSource`. Murmur has no variable for its session name (its
  daemon gives names out; read 2026-11-24), so none is recorded. In order: `T3CODE_THREAD_ID`
  (`t3`), the T3 thread, which Claude Code and the commands Codex runs see; a tool call's
  `_meta.threadId` (`t3`), since Codex starts MCP servers with a bare environment; then
  `CLAUDE_CODE_SESSION_ID` (`claude-code`) and `CODEX_THREAD_ID` (`codex`);
- `agent.display`, the name the page shows: the Murmur name when there is one, else the
  worktree's folder name (so, for now, always the folder);
- the size and the GPU flag.

It is self-reported by the agent's own cert, so it is for display, never for decisions. `--env`
values are never recorded, only their names.

### Use cases

`kind` comes from the command by a small table of patterns, kept in one place in `internal/dash`.
A command that matches none is `other`.

| kind | patterns |
|---|---|
| `go-test` | `go test` |
| `go-build` | `go build`, `go vet` |
| `js-test` | `vitest`, `jest`, `npm test`, `npm run test` |
| `py-test` | `pytest`, `uv run pytest` |
| `gradle` | `gradle`, `./gradlew` |
| `build` | `make`, `cargo build`, `npm run build` |
| `gpu` | any run on a GPU box |

### Refusals

A run turned away with exit 75 never reaches a box, so `box` also sends `POST /api/refusals`
(`dash.RefusalBody`: `{why, reason, size, gpu, repo, agent}`, where `reason` is the agent's and
`agent` its display name), as a best effort with a 2s timeout, ignoring errors. `why` is a cause
code: `mypc`, `full` (Incus refused the launch for the project's caps) or `gpu-busy`. A refusal that fits none, such as an unreachable PC
or a frozen box outside My PC, isn't sent. Without it the history couldn't show what My PC and
full caps cost.

### Jobs that end with their box

`box` keeps a throwaway box 30 minutes after the run's exit, but a launch short of room can delete
it sooner (#90), even inside `boxd`'s 3s poll: `boxd` would then see the box vanish with no `.exit`
read and record the job as `lost`. So after reading the exit, `box` sends `POST /api/jobs/ended`
(`{box, id, exit, endedAt, tail}`, `dash.JobEndedBody`), as a best effort with a 2s timeout,
ignoring errors, like refusals. `boxd` takes it only for a job it knows is running (404
otherwise), masks the tail as it masks every tail, records the end, and answers 204.

### History

`boxd` writes JSON lines to `/var/lib/agent-box/history/`, in two kinds of files:
- **`events-YYYY-MM-DD.jsonl`**:
  - job started and job ended, with the `.meta`, exit code and duration;
  - box created and box deleted;
  - mode changes and controls (with the device; a mode request is a control);
  - refusals.
- **`samples-YYYY-MM-DD.jsonl`**. Each minute they get:
  - a line for the machine: memory used, the cap, what boxes hold of it, WSL's memory, and how many
    jobs are queued;
  - a line per box (kind `use`, #337): its size, what it used (`dash.Usage`), and how many seconds
    it spent working, running a job under 5% CPU, on with no job, frozen, or stopped.

  Files from before 2026-11-25 also have a line per box of kind `box`, which nothing reads.

A finished job's event also has its `dash.Usage` (#177). `internal/boxd/usage.go` adds both up from
the polls, and as `box` reports a job's end, boxd takes one more reading. Memory is RAM without
the file cache or reclaimable kernel memory, but with tmpfs, which can't be reclaimed. Swap is kept
apart, without pages that are in RAM too: a box swaps before it runs out of memory, so its RAM figure
stops near the limit. What a job needed is `memSwapMax`, the most RAM and swap in one reading. The
highest RAM and the highest swap can't be added, since My PC can move the same memory from one to the
other. Out-of-memory kills are counted from the last good reading, so a
failed scan or a freeze loses none. A boxd restart drops a running job's use so far. Incus's own memory figure includes the cache, as
does the live page's. Time waiting for a core comes from `cpu.pressure`: `cpu.stat` shows no
throttling, since `limits.cpu` pins a box to cores and sets no quota. Two readings more than a
minute apart, or across a change of state, aren't counted.

The box lines are about 0.68 MB a day per running box (a review's estimate, 2026-11-29, not measured
on the PC), so about 1 GB over 180 days with eight boxes. Both kinds of file are kept 30, 90, 180
(the default) or 365 days, set per host in Settings (#337) and kept in the project key `user.agent-box.history-days`, which is unset for 180. A value boxd doesn't know keeps
365, so a typo deletes nothing. Samples were kept 14 days until then, so older ones are missing.
`boxd` prunes only once a poll has read the key (the default would delete what a longer setting
keeps), then whenever the days change, and hourly. What it prunes, expired boxes, modes and refusals included, also leaves its memory, and a scan
skips finished jobs past the limit, as a long-lived box still has its old jobs' files. A boxd from
before #337 doesn't know the setting: going back to one prunes samples to 14 days and events to 180
as it starts.

How the files are written and read:
- Every line has `"v": 1`. A reader skips a truncated last line, so a crash mid-write loses one
  line, not the file.
- After a restart, `boxd` reconciles jobs it recorded as started but never as ended. It checks the
  box: a job whose box is gone is recorded as `lost`.
- JSON lines keep to the standard library. SQLite would need cgo or a large pure-Go port.
- `boxd` reads every events file into memory at start and keeps them there. A busy day is a few
  hundred lines, so 180 days is a few MB. A day's samples are read when a range first
  asks for them and kept as hourly sums, which each new minute is added to.

**Secrets in the history.** Commands and log tails can hold secrets, and the history keeps them
longer than the boxes do. Before writing, `boxd` masks anything that looks like a token in both:
strings matching `box`'s own secret-name rule, `KEY=value` pairs whose name matches it, and
high-entropy strings of 32 characters or more. A job's kept tail is its last 2KiB, kept 30 days,
then dropped from the event.

Whole logs are kept too, apart from the history and unmasked: `boxd` copies each off its box when
the job ends, and the job's page and `box job` read the copy (the `log` endpoint, below).

### Watching Incus

`boxd` talks to Incus's REST API on its unix socket (`/var/lib/incus/unix.socket`, with stdlib
`net/http` and a unix dialer).
- **It polls rather than following events.** `/1.0/events` is WebSocket-only, and the standard
  library has no WebSocket client. `boxd` polls `GET /1.0/instances?project=agents&recursion=1`
  every 3s, then `/state` for each box that isn't stopped, and diffs the result to make its own
  events. After the scans below, a `recursion=1` list (no state) checks that no box was replaced
  by one of the same name meanwhile.
- **What a poll costs** (measured on the PC, 2026-12-09, four boxes, #243). `recursion=2` reads
  every box's state, stopped ones too, at about 20 ms of incusd CPU each: about 90 ms a list,
  against about 15 ms for `recursion=1`. The project and its state take about 34 ms. Each scan
  `exec` takes about 90 ms of incusd CPU, mostly the `incus` command's own requests. So a poll
  with no running box cost incusd about 4% of one core, and each running box adds about 3%.
  Since 2026-12-12 the list is `recursion=1` plus a `/state` read per box that isn't stopped, so
  a stopped box costs almost nothing: by those figures, four stopped boxes poll for about 50 ms
  instead of about 125 ms (estimated, not re-measured). A frozen box still costs a state read, so
  My PC, which freezes every box, saves nothing.
- **Job files are read with `exec`, bounded.** Exec over REST needs a WebSocket too, so `boxd`
  runs the `incus` command for it, with a 3s timeout. Each poll runs one scan in each running box:
  every job's state, exit code and log size, plus the `.meta` and the last 2KiB of the log for
  jobs not yet recorded as ended. A log page is `tail -c +<offset> <job>.log | head -c 65536`. A
  frozen box can't run either, so its jobs are paused and its log is shown as paused, not an
  error. The unit points `INCUS_CONF` at boxd's state directory, since `ProtectHome` hides
  `/root`.
- **A throwaway can go sooner than a poll** when a launch needs its room (#90). So `box` reports each run's
  end (`POST /api/jobs/ended`), and boxd records the job from that; a job whose box went without a
  report is `lost`.
- **Its access.** `boxd` uses the PC's own Incus admin access, not one of the agents' restricted
  certs, and it only ever touches project `agents`.

## API

JSON over HTTPS, on the same origin as the page.

### Conventions

- **Times** are RFC3339 UTC. **Sizes** are bytes.
- **`cpuPct`** is the share of the box's own CPU limit, from 0 to 100.
- **A job's key** is `box/id/startedAt`, since box names and job IDs get reused.
- **Errors** are `{error, code}`:
  - 400 for a bad request;
  - 403 when the caller isn't an owner, or a `POST` lacks `X-Agent-Box: 1`;
  - 404 for something that's gone;
  - 409 for a request that can't be applied now: cancelling a job whose box is frozen
    (`code: "frozen"`, since a frozen box can't run the kill),
    or one that has already ended (`"not-running"`); and a box control for a box whose name a
    newer box now has (`"gone"`, see below);
  - 502 when Incus failed.
  - The codes are constants in `internal/dash` (`CodeFrozen` and the rest).
- **In a path**, a job's key is one segment, escaped (`encodeURIComponent`), since it holds `/`.
- **A job's box** is the box of its name made no later than 10 minutes after the job started
  (`createdAt <= startedAt + 10m`, `dash.JobBoxGrace`): `box run --new` makes the job's ID and
  start before it launches the box, so a throwaway's `createdAt` is a few seconds after its job's
  `startedAt`. A box of the name made later is a reuse of the name, not the job's: the page
  shows the log `boxd` kept, or the `tail` without one.
- **A box's jobs** are the ones whose `boxUid` is its `uid` (`dash.Job.RanOn`). boxd records the
  `uid` (Incus's `volatile.uuid`, else `createdAt` to the nanosecond) with a job when it first finds
  the job's files on a box, so no clock decides it. A time rule can't be right both ways: one loose
  enough for `box run --new` (the ID is stamped before the bundle and launch, and the laptop's clock
  may be off) lets a replacement box made seconds later list its predecessor's jobs, and a tight one
  hides the box's own. Jobs recorded before 2026-11-25 have no `boxUid`; for them alone the old
  rule stands: a start no earlier than `createdAt` less one minute (`dash.BoxJobSkew`); boxd's
  watcher, log endpoint and reaper keep their looser ten minutes (`dash.JobBoxGrace`), since they act
  on running jobs. A scan whose box was replaced after the poll listed it is dropped. The page
  asks boxd with `box`, `machine`, `uid` and `created`, and merges the stream's jobs by the same
  rule. After a reconnect it asks again, since the new snapshot holds only the last 50, and keeps
  showing what it had until boxd answers.
- **A box's idle time** comes from the job of it that ended last, which boxd returns as the page's
  `last` (jobs overlap, so a page ordered by start may not hold it), or a later one from the stream.
  When the history can't load, the row says so with a retry, and states an idle time only from a job
  of the box it knows (from the stream, or the `last` of an earlier answer).
- **A box control names its box** by name and `createdAt`, for the same reason: delete and extend
  send `{createdAt}` (the box the page saw), `boxd` compares it with the box's own under the same
  lock as the change, and answers 409 `code: "gone"` when the name now belongs to another box. The
  page also closes a confirm whose box went or was replaced while it was open.

### Live updates

From boxd the page polls nothing. It opens one `GET /api/events` server-sent-events stream.
- The first event is `state`, the full `/api/state`.
- After that, each event carries one whole object, which replaces the old one: `machine`, `box`,
  `job`, `box-gone`, `job-gone`, `updates`, `cloud` (`{cloud, cloudPaused, controller}`, all three
  at once), `fleet` (`{priorities, hostsOff}`, both at once) and `asks` (the computers waiting to
  connect).
- On reconnect the page starts over from `state`. There is no replay. If `/api/state` fails too, the
  page shows "PC unreachable" and tries again every 10s.
- A running job's `job` events carry its `tail`, so Overview's log tails are live without a call.
- The one exception is an open log: the page asks `/log` again from its `offset` every 2s while the
  job runs and the answer said `eof`, and every 5s while it says `paused`.

On Cloudflare ([dashboard-cloud.md](dashboard-cloud.md)) there is no stream: the page asks
`/api/state` every 10s while the tab is visible. A control there is queued for its host, so the
page asks `GET /api/commands/{id}` every second, for up to a minute and 5 seconds so that the
controller, which counts the minute from when it queued the control, is the one to call it expired:

- `post` names the host in `X-Agent-Box-Host`: the machine of the box, job or host page it was
  pressed on. Each control carries it (`control(key, {host, …})` in `views.js`).
- The host's reply (`result.status`, `result.body`) goes through the same handling as boxd's, so
  the toasts and errors are the same. `expired` toasts that the host didn't answer and nothing was
  done; once the host has taken the control, or an ask went unanswered, the toast says only that
  the host hasn't said how it went. A control sent after the Cloudflare sign-in ended says so.
- A 2xx reply is newer than the controller's copy of the host, which boxd sends at most every 15s.
  Until a copy comes that the controller got 5s after the reply or later (its `seenAt`; boxd sees
  a deleted box gone at its next 3s scan), the page keeps what it shows of that host's mode, boxes
  and jobs, so a deleted box doesn't come back and a mode switch doesn't flip back (#352). The
  host's `seenAt`, `stale` and `controllerId` always come from the controller.
- While it waits the control is disabled and marked `aria-busy`, which breathes. Controls that
  keep their own busy state (Updates, History) pass `working`.
- A host not heard from for 3 minutes keeps its controls; their tip says the click expires if it is
  asleep. Every control that acts on a host names it (the queue's, Check for updates and History's
  included). One with no host, such as retrying a box's earlier jobs, which come from history,
  stays disabled with a tip that it is on the PC's dashboard.
- When the first `/api/state` fails, the controller's error envelope (`{error, message}`: Access not
  set up, a sign-in it refuses) or Access's redirect to its login still says it is the controller,
  and the page says why in place of "PC unreachable".

### Endpoints

| Method and path | Returns or does |
|---|---|
| `GET /api/state` | `{machines, boxes, jobs, updates, cloud, cloudPaused, controller, now}`, the three cloud fields left out while empty. `jobs` holds the running, paused and queued jobs plus the last 50 finished. `updates` is `{latest, checkedAt}`. Before the first successful check, `checkedAt` is omitted. An empty `latest` after a successful check means there is no stable release. |
| `GET /api/events` | SSE, as above |
| `GET /api/jobs?repo=&agent=&kind=&machine=&result=&since=&until=&box=&uid=&created=&q=&before=&limit=` | `{jobs, more, last}`: finished jobs from history, newest first. `repo` is the URL or its last element, `agent` the session, `box` with `machine`, `uid` and `created` (its `createdAt`) one box: its jobs as above, and `last`, the one of them that ended last (400 without all four), `q` a substring of the reason, the command or the branch (each field on its own), with both sides lower-cased by Go's `strings.ToLower` (Unicode's simple mapping, code point by code point; the page folds the same way), `since` and `until` (RFC 3339) the jobs that started in `[since, until)`, which History's charts open, `limit` 1 to 200 (50). Jobs are ordered by `startedAt` and then key, newest first, and `before` is the last job's key: the page after it. Start times have one-second resolution, so a time alone would skip jobs that started together. `more` says there are more. |
| `GET /api/jobs/{key}` | one `Job`, running or from history, for a job the page has let go |
| `GET /api/jobs/{key}/log?offset=` | `{offset, data, eof, paused}`, at most 64KiB per call, cut at a UTF-8 character's start. `offset` is where to ask next. `eof` means nothing more for now. For a finished job whose original box is stopped, boxd reads the file in place and returns `stopped: true` and `logBytes`. `stopped=1` requests only stopped files, with an optional byte `limit` and `dataBase64` when the exact bytes aren't valid UTF-8. Once the box is gone or reused, boxd serves the copy of the log it kept when the job ended (its last 16MiB, kept 7 days, up to 1GiB in all, failed jobs' last to go), with `stopped: true`; a page asked for before the copy starts begins where it does. Without a copy, the page shows the kept `tail`. |
| `GET /api/jobs/{key}/report` | `JobReport`, the test digest and timing of an ended job whose files boxd saved, kept 7 days; `box job` reads it once the box has stopped or gone. |
| `GET /api/jobs/{key}/files?path=` | A folder of the job's checkout, `path` inside it ("" for the checkout) (#461). A script in the box checks the job still owns `/work/<repo>`, as `box pull` does, resolves the path, links included, and refuses one that ends outside the checkout (a job could plant `ln -s /`), then lists the folder. 200 with `FileList` (`{path, entries: [{name, type: dir\|file\|link\|other, size}], more}`, at most 500 entries). 404 when the job, its box or the path is gone; 409 `frozen` or `box-down` while the box doesn't run, `replaced` when a later job replaced the checkout, `in-use` while another job that hasn't ended holds it (this one is queued behind it). |
| `GET /api/jobs/{key}/file?path=` | One file of the checkout, after the same checks, streamed from Incus's files API as `application/octet-stream` with `Content-Disposition: attachment` and `nosniff`, so it never opens as a page of the dashboard's origin. 400 for a folder. |
| `GET /api/history?range=day\|week\|month` | `{range, buckets, segments, queued, previous, runTimes, sizeUse, boxTime}`, where each bucket is `{start, jobs: {byResult, byKind, byRepo, byAgent}, boxHours: {bySize}, refusals: {byWhy}, medianSeconds: {byRepo}, memUsed, memSamples, memCap, queued}`, oldest first. A day has 24 hourly buckets, a week 7 daily ones and a month 30, each a UTC day. `queued` is the range's `{jobs, started, medianWaitSeconds, p90WaitSeconds}`, from the waits themselves rather than the buckets' figures. `previous` is `{byResult, boxHours, refused, queued}` added up over the span just before, cut where now falls in this one (at 18:00, a day's `previous` runs to 18:00 the day before), for the page's change against it. `jobs` counts by start; `memUsed` is the mean of the minute samples and `memSamples` how many there were. A bucket without samples has `memSamples` 0: no data, not no use. `runTimes` (mean, min, p1, p10, p25, p50, p75, p90, p99 and max, in all and by result, size, repo and kind) and `sizeUse` (how much of each size its jobs used) come from the range's passed and failed jobs, not from its buckets, since a percentile can't be rebuilt from theirs. `boxTime` is each size's seconds working, at low CPU, idle, frozen and stopped, from the minute samples, and how much of its idle and stopped time passed while jobs were queued (`internal/dash/summary.go`); `boxTimeSince` is set when that covers only part of the range. The mode timeline is `segments: [{start, end, mode}]`. |
| `GET /api/notes` | `{notes, editable}`: this host's notes on the fleet manager (#499), as `GET /v1/hosts/{id}/notes` answers them ([controller-protocol.md](controller-protocol.md#host-notes)), under `Machine.controllerId`, and whether this page can change them. boxd reads them with its host token, or through its own manager when it is one; only then is `editable` true, since a host's token can't write notes. 404 `no-manager` without a manager, or with one deployed before notes; 502 `controller` when it doesn't answer. |
| `POST /api/notes` | `{rev, prose, specs}`, the revision they were read at; an emptied spec is left out. 200 with `{notes, editable}`, recorded as by the device that asked. 403 `read-only` unless this boxd is the manager; 409 `conflict` when they changed since `rev`; 400 for what the manager refuses, with its message. |
| `POST /api/machine/history` | `{days}`, one of 30, 90, 180 or 365. 200 with the `Machine`. Fewer days than before deletes what is older after the next poll, so the page asks first. |
| `POST /api/mode` | `{mode}`. 202 with the `Machine`, its `modeRequested` set until the tray applies it. |
| `POST /api/jobs/{key}/cancel` | 200 with the `Job`, ended with exit 130 |
| `POST /api/boxes/{name}/delete` | `{createdAt, confirmed?}`. 204. Its running jobs become `lost`. Without `confirmed`, boxd scans a Running or Frozen box fresh and classifies the scan for that request (read-only; a job can start or freeze after the last poll), rechecks identity after the scan, and answers 409 `needs-confirmation` with `{error, code, warning:{active, recent}}` when that box instance has a starting, running or paused job, or one that ended within 2 minutes. When the scan cannot establish the box's state (a probe failure, or a status besides Running, Frozen, or Stopped) and no work is known, it answers 502 `incus` and deletes nothing, so the page retries rather than confirming past an unknown; with `confirmed` it deletes as before. Incus deletes by name: a job or a replacement can arrive after the final recheck and before or during the delete call, and that arrival is not covered (#217) |
| `POST /api/boxes/{name}/extend` | `{hours, createdAt}`, `hours` one of 1, 4 or 24, added to the later of now and `user.expires`, written to `user.expires` and `user.box.hold-until`. 200 with the `Box`. |
| `POST /api/boxes/{name}/port` | `{port, createdAt}`, `port` 1 to 65535, or 0 to close it (#460). Written to `user.box.port` (cleared for 0), as `box expose` does; the ports loop opens or closes the address within seconds. 200 with the `Box`, which asks for the new port, with `publicPort` 0 until it answers. 400 for a port out of range, 404 and 409 `gone` as for extend. Not in the controller's routes. |
| `POST /api/refusals` | from `box`, as above |
| `POST /api/jobs/ended` | from `box`, as above: `{box, id, exit, endedAt, tail}`; 204, or 404 for a job not running |
| `POST /api/cloud/usage` | from `box`, as a best effort (2s): `{host?, controller?, job?}`, a cloud host's last probe (`CloudHost` without `reportedAt`/`reportedBy`, which boxd sets), the controller's `{day, requests, limit}`, or a `Job` that started or ended on a cloud host, its `machine` `cloud/<host>`. 204, or 400 past 32 hosts. Kept in memory only (the newest 50 jobs), so a restart of boxd forgets them until the next report. |
| `POST /api/cloud/pause` | `{paused}`. 200 with `{cloud, cloudPaused, controller}`. While `cloudPaused`, `box` reads it from the `/api/state` it already fetches when probing the fleet and starts no new cloud job ("cloud paused from the dashboard"); running jobs go on, and `box cloud stop` stops them. In memory too: a restart of boxd resumes. When boxd has a fleet controller, the controller holds the pause instead: boxd sets it there first (502 `controller` if the controller doesn't take it, and nothing changes) and reads it back every minute, so a pause pressed on the Cloudflare page shows here and outlives a restart ([dashboard-cloud.md](dashboard-cloud.md#the-cloud-launch-pause)). |
| `POST /api/fleet/priorities` | `{hosts}`, the fleet's whole tier list, sent on to the fleet controller (#568). 200 with `{hosts, by, at}`, 400 for a list it refuses, 404 `no-manager` without a controller, 502 `controller` if it doesn't take it, and then nothing changes. |
| `POST /api/hosts/{id}/off` | `{off}`: turns the host with that ID on the controller off or on, the same way. 200 with `{off, by, at}`. |
| `GET /api/connect` | `{id}`, what `box` calls this host: it can be asked (#757). 404 on an overflow host, and on a boxd from before. |
| `POST /api/connect` | from `box setup` on a new computer: `{name}`. 200 with `{id, code}`: `id` is that computer's secret, `code` what the page shows. 409 while 5 are waiting. |
| `POST /api/connect/{id}` | the same computer, every 2s: `{state, line}`, `state` one of `waiting`, `approved`, `refused` and `gone`. `line` is the connect line, made at the first look after the approval. 502 `incus` when the token couldn't be made; the next look tries again. |
| `POST /api/asks/{code}` | `{approve}`, the owner's answer. 200 with the requests still waiting, 404 when that computer isn't. |
| `GET /api/clients` | `[{name, fingerprint}]`, the certificates Incus limits to the boxes' project. `name` is empty for one added with a pasted line. |
| `POST /api/clients/{fingerprint}/remove` | `{}`. 200 with the ones left. |
| `POST /api/updates/check` | `{}`. Queries GitHub for the latest stable release (read-only, coalescing concurrent clicks), updates `State.updates`, broadcasts `updates` over SSE, and answers 200 with `{latest, checkedAt}` (or 502 `update-check` on lookup failure). |
| `POST /api/queue/{job}/cancel` | `{}`, `job` being `<box>.<id>`. 204. 409 `not-running` unless the job is waiting. |
| `POST /api/queue/{job}/front` | `{}`. 200 with the `Job` at place 1; the others' new places follow as `job` events. 409 `not-running` unless the job is waiting. |
| `GET /api/queue/{job}`, `POST /api/queue` | the queue itself, for `box` (docs/queue.md) |
| `GET /api/drain`, `POST /api/drain` | an overflow host's idle shutdown, for its waker (docs/overflow.md). `{"left": "...", "draining": bool}`: what the host still holds, and with `POST` whether boxd now refuses new runs. 409 on a host that isn't overflow. |

### Shapes

- **`Machine`:** `{id, name, reachable, mode, modeRequested: {mode, at, by} | null,
  trayLastSeen, enforcer: tray|headless|"", caps: {cpu,
  memory, instances, disk}, allocated: {cpu, memory, instances, disk}, room: {mini, small, medium,
  large, gpu, gpuAny}, wslMemory, boxd: Version | null, tray: Version | null, host: HostUsage | null}`.
  `room` is how many more boxes of each size fit; `gpuAny` is how many more could have the GPU, of the
  smallest size (#748; a `boxd` from before it sends none).
  `HostUsage` is `{at, cpus, cpuPct, memTotal, memUsed, gpu: {name, memTotal, memUsed, pct} | absent}`:
  the whole machine as Windows sees it, which boxd can't from inside WSL. The active enforcer reads
  it (memory and CPU from Windows, the GPU from `nvidia-smi`) and writes it with its heartbeat to
  `user.agent-box.host-usage`, every 30s (#294). `null` from a tray older than that.
  `Version` is `{commit, time, modified, tag, since}`, the commit and release a binary was built
  from (`internal/version`). `boxd` is the serving boxd's; `tray` is `user.agent-box.tray-version`,
  which the active enforcer writes when it starts enforcing. `since` is when boxd first saw that build
  run: its own start, or when the tray's key took its value. The host's page shows both, with a
  note when they differ: on 2026-11-25 the PC twice ran a boxd hours older than the repo, and nothing
  showed it. Both update hourly from the host's channel, so the note says which one updates
  ("tray updates at its hourly check"), and it turns to a warning only when the two have differed
  for over 2 hours. Which one is behind is decided by release tag, as the updaters decide
  (`update.After`): a nightly of v0.3.0 is behind v0.3.0 on the same commit. A dev build never
  updates itself, only the nightly channel installs a nightly, updates can be off, and a stopped tray
  checks for nothing; the note says so instead of warning.
  `trayLastSeen` is the active enforcer's heartbeat, and `enforcer` says which one wrote it; `""` is a
  key never written, or one holding a value boxtray doesn't write.
- **`Box`:** `{name, machine, size, gpu, state, throwaway, repo, createdAt, uid, expiresAt, memUsed,
  memLimit, cpus, cpuPct, port, publicPort, service}`. `uid` tells it from other boxes of its name. `port` is
  the box's published port and `publicPort` where it answers on this host's tailnet name
  ([ports.md](ports.md)); both are left out when it publishes none. `service` is true on a service
  box ([services.md](services.md)), which has no `expiresAt`.
- **`Job`:** `{key, id, box, boxUid, machine, state: running|done|paused|lost|queued, exit, startedAt, endedAt,
  reason, command, kind, repo, branch, commit, agent: {client, session, host, worktree}, size, gpu, tail,
  queuedAt, position, why, holding}`. `queuedAt` is set on a job that went through the queue. While it waits,
  `startedAt` is `queuedAt`, `position` is its place from 1, and `why` is one of the refusal causes;
  `holding` is true on the one that gets the next room ([queue.md](queue.md)). Every change to these
  comes as a `job` event. When it starts, `job-gone` takes its waiting key and
  the running job comes under its own key with the same box and ID.
- **`CloudHost`:** `{name, kind, mode: function|sandbox, paused, running, maxConcurrent, budget:
  {month, spentUSD, runningUSD, capUSD, creditUSD, warnAt} | null, reportedAt, reportedBy}`, a cloud
  runner's probe as `box` reported it (`paused` is the runner's own, `box cloud pause`). Its page is
  `#fleet/cloud/<name>`: spend (settled plus running) against the cap, amber from `warnAt`, red at
  the cap, and the page's pause.

### The contract and the devserver

- **The contract** is `internal/dash`: the Go types plus the `kind` table.
- **Fixtures** are generated from those types in a golden test, one per scenario
  (`internal/dash/fixture` builds them; `go test ./internal/dash -run Golden -update` writes
  `internal/dash/testdata/<scenario>.json`, built at 2026-11-24T17:30:00Z):
  - empty;
  - busy (three boxes, two running jobs);
  - My PC, with a job paused and two jobs queued;
  - full, with refusals and three jobs queued;
  - tray down;
  - no tray: a Linux server, whose mode stays Shared;
  - asking: that server, with two computers whose `box setup` asks to use it;
  - headless: nobody logged on, the headless enforcer holding Full, a mode request waiting for the
    tray;
  - a lost job;
  - a week of history;
  - cloud: the PC in My PC and four cloud hosts, one of them Daytona, well under, past the warning, at the cap, and paused
    on the runner, with the controller's requests.
  - controller: the page on Cloudflare (`source: "controller"`, [dashboard-cloud.md](dashboard-cloud.md)),
    with a fresh host and a stale one. The devserver then answers only `/api/state`,
    `/api/jobs/{key}` and the controls the controller carries, as the controller does: each is
    answered 202, and `/api/commands/{id}` says `done` with the devserver's own reply a second
    later for the PC, and `expired` after 3 seconds for the stale host.
- **The devserver** is `internal/dash/devserver`, like Murmur's `internal/web/devserver`. It serves
  the page with a chosen fixture, replays SSE events on a timer, and fakes the controls. The page is
  built against it, so the page and `boxd` are built at the same time.
  - `go run ./internal/dash/devserver -scenario busy` (on 127.0.0.1:7767). `-static
    internal/dash/static` serves the page from disk so an edit shows on reload; `-still` stops the
    replay; `-unreachable` starts with the API down, and `GET /dev/down` and `/dev/up` switch it;
    `-fail` makes every control answer 502.
  - The page is `internal/dash/static`, embedded; `static.Handler` serves it with its
    Content-Security-Policy, which `boxd` reuses.

## Install and run

- `setup-host.sh` installs `boxd` and `agent-box-boxd.service`, and writes `boxd.json`. It also
  runs `tailscale serve --bg --https=443 http://127.0.0.1:7766`; port 7766 was chosen so nothing
  else on the distro takes it.
- The tray's **Open dashboard** item opens `https://agent-box.<tailnet>.ts.net`. It asks the
  distro's Tailscale for that name (`tailscale serve status --json`, then `tailscale status
  --json`), keeps the last answer so a click after Release memory still opens the window (which
  waits on its "PC unreachable" screen), and takes `dashboard_url` in `boxtray.json` over both
  (`cmd/boxtray/dashboard.go`). What goes wrong goes to `boxtray.log`.
- The laptop's `box ui` and `box app` get that address from the `pc` remote's host name.

## Build history (original order of work)

0. **Spike:** `tailscale serve` plus the owner check with a hello page on the real PC.
1. **Contract:** `internal/dash` types, `kind` table, fixtures, devserver, and `.meta`/refusal recording in `box`.
2. **`boxd` read side:** Incus polling, JSONL history, `/api/state`, `/api/events`, logs, and owner check.
3. **Page:** built in parallel against the devserver, then wired live.
4. **Controls:** mode handshake, tray heartbeat, cancel, delete, extend.
5. **Entry points:** `box ui`, `box app`, tray **Open dashboard**, and unreachable screen.
6. **History:** charts, box plots, usage, and mode timeline.

## Not built yet

- Guest hosts (#8). `Machine.id` is already designed for multiple machines.
- Push notifications (for example, on job failure or mode change).
- A separate Agents view (currently a filter on Jobs).
