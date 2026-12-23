<div align="center">

<img src="docs/assets/banner.svg" alt="Project Fano" width="860">

**Keep heavy tests and builds off your laptop.**<br>
Your agents send them to a spare Linux server or your gaming PC, and you take the PC back whenever you want it.

[![Latest release](https://img.shields.io/github/v/release/a-Fig/agent-box?color=225BFF&label=release)](https://github.com/a-Fig/agent-box/releases/latest) [![Go](https://img.shields.io/github/go-mod/go-version/a-Fig/agent-box?color=225BFF)](go.mod) [![test](https://img.shields.io/github/actions/workflow/status/a-Fig/agent-box/test.yml?branch=main&color=225BFF&label=test)](https://github.com/a-Fig/agent-box/actions/workflows/test.yml)

[Website](https://fano.afig.dev/) &nbsp;·&nbsp; [Get started](#get-started) &nbsp;·&nbsp; [How it works](#how-it-works) &nbsp;·&nbsp; [Docs](docs/README.md)

<br>

<img src="docs/assets/dashboard.webp" alt="The host's dashboard: a gaming PC in Full mode with three boxes, two agents' test runs in progress with their reasons and live output, and the room left for new boxes" width="860">

<sub>The host's dashboard, here with the sample data its devserver serves: two agents' test runs on a gaming PC in Full mode.</sub>

</div>

---

A coding agent that runs a full test suite, `-race` or a Gradle build on your laptop takes the laptop
with it. Fans spin, everything else slows down, and two agents at once make it worse.

Project Fano gives that work to a Linux box on a machine you already own. The agent makes one call.
Its worktree, uncommitted changes included, goes to a box, the command runs there, and the agent gets
back the exit code and a short digest of the tests that failed. Boxes are throwaway containers: a
repo's box stays warm between runs, and nothing in one is precious.

On a Windows gaming PC, the PC's owner decides how much the agents get, with one click in the tray.
**My PC** freezes the boxes and work waits in a queue, **Shared** gives them part of the machine, and
**Full** gives them twice as much, so twice as many boxes run at once. A box is the same size in
every mode.

It works with **Claude Code, Codex and Antigravity** through `box join`, in
[T3 Code](https://github.com/pingdotgg/t3code) or in a terminal, and with Cursor or any other MCP
client by hand.

> **Early work in progress.** Built for daily use on one setup first, and not ready for outside
> users yet. The repository and CLI are still called `agent-box` and `box`.

## Get started

**1. Set up a host.** Ubuntu or Debian, kernel 6.12 or newer, 6GiB RAM and 75GiB free disk, as root.
Ubuntu 24.04 ships 6.8: first `sudo apt install linux-generic-hwe-24.04` and reboot.

```sh
sudo apt install -y git
git clone https://github.com/a-Fig/agent-box && sudo agent-box/provision/setup-host.sh --build-base
```

`setup-host.sh` installs Incus and the `agents` project, builds the `agent-base` image boxes start
from, then prints the line a client adds the host with. It takes about 10 minutes, most of it the
image build. The pool is 80% of the free disk under `/var/lib` and needs 60GiB: the 30GiB cache and
one medium box ([provision/README.md](provision/README.md#a-linux-server) has the caps). A Windows
gaming PC as the host, with the tray, is set up with [provision/README.md](provision/README.md).

**2. Install `box` on each machine your agents run on** (Linux, macOS or Windows), with the `incus`
client, then add the host with the line setup printed.

```sh
curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | sh
incus remote add pc https://<host>:8443 --token <token>
```

```powershell
# Windows PowerShell
irm https://raw.githubusercontent.com/a-Fig/agent-box/main/install.ps1 | iex
```

**3. Give your agents the tools.**

```sh
box join
```

`box join` registers the box MCP server and installs the box skill for each of Claude Code, Codex and
Antigravity it finds. Or hand your agent [docs/agents/join.md](docs/agents/join.md), which asks you
first and also covers Cursor. From then on, agents offload heavy runs themselves.

## How fast

Measured runs, through `box run`:

| Run | Box | Time | Date |
|---|---|---|---|
| Murmur's `go test -race ./internal/daemon` (913 tests) | large | 420s, against 1,013s on the laptop | 2026-11-25 |
| pi-vi's daemon, UI and vm/provision suites (5,716 tests) | medium | about 4 min | 2026-11-25 |
| pi-vi's `:vi:testDebugUnitTest --rerun` (Android, Robolectric), caches cold | medium | 6m18s | 2026-11-24 |
| the same, caches warm, in a new throwaway box | medium | 1m05s (80s with launch and sync) | 2026-11-24 |
| PyTorch 4096×4096 matmul, CPU against the RTX 3070 | gpu | 590ms against 10ms | 2026-11-25 |

## What agents get

| Tool | What it does |
|---|---|
| `box_status` | Whether offloading is worth it now: the host's mode, the room for each size, and this repo's box. With `note`, it first adds an agent's observation to a host's notes log. |
| `box_run` | Sends the worktree to a box and runs a command there, with a required reason the PC's owner sees. A short run answers inline; a long one becomes a background task in Claude Code, and elsewhere is pushed back when it ends or followed with `box_job`. A run that can't start yet can wait in the host's queue. |
| `box_job` | Follows a job to its result, reads a page of its log, or lists jobs. |
| `box_cancel` | Stops a job and everything it started, or takes a queued one off the queue. |
| `box_pull` | Copies a file or directory, such as coverage or a build output, from a job's checkout back to the laptop. |
| `box_expose` | Publishes one port of the worktree's box at an HTTPS address on the tailnet, which only the PC's owner can open, or closes it. |

Results lead with the job ID, exit code and any warnings. When the command runs `go test` or vitest,
they also carry a digest of at most 3KiB: each failed test with its file:line and failing assertion or
panic, then the counts.

| Agent | When a long run ends |
|---|---|
| Claude Code or Codex in a T3 Code thread | the result arrives in the thread as a new turn, so the agent can end its turn and wait; a busy Claude Code sees it after its next tool call |
| any other, or in a terminal | `box_job` waits up to 10 minutes per call and always returns the result: digest and tail |

`box join` also installs the [box skill](skills/box/SKILL.md), which tells agents when a run is worth
a box.

## For humans

| Command | What it does |
|---|---|
| `box status` | Whether offloading is worth it now, with the mode, the room per size and this repo's box. |
| `box run --reason "..." -- <cmd>` | Runs a command on a box, as the agents do. `--new` for a throwaway box, `--size mini\|small\|medium\|large`, `--gpu`. |
| `box jobs`, `box job <id>` | Lists jobs, or follows one again after Ctrl-C. |
| `box cancel <id>` | Stops a job, or takes it off the queue. |
| `box pull <id> <path> <dir>` | Copies files out of a job's checkout. |
| `box cloud pause\|resume\|stop` | Stops new cloud runs, starts them again, or also stops the running ones. |
| `box setup modal`, `box setup cloudflare` | Deploys the Modal cloud runner, capped at $25 a month, or the free fleet controller, after saying what each costs. `--dry-run` shows the plan; `box setup cloudflare --redeploy` updates the controller's code and keeps its tokens. |
| `box setup manager --url <host's tailnet URL>` | Makes a host's boxd the fleet controller instead of Cloudflare. It writes the laptop's side and prints the steps for the hosts ([docs/cloud.md](docs/cloud.md#a-host-as-the-fleet-manager)). When it replaces a manager, `box setup carry` then copies the cloud pause, tier list, hosts turned off and host notes across ([moving the manager](docs/cloud.md#moving-the-manager)). |
| `box hosts set <name>`, `box hosts remove <name>` | Changes a host's priority, role (`--role overflow`: takes no queued runs, and comes after always-on hosts and before cloud ones unless given a priority) or waker (`--wake <url>`, so an overflow host shows as asleep), or a cloud runner's cap, mode and limits; takes a host out of `hosts.json`. `box app`'s Connections page does the same from forms, and by dragging hosts into order. With a fleet controller, the order is kept there for every laptop, and `--off` stops every laptop's box from starting runs on a host until `--off=false`. |
| `box hosts notes <name>` | Shows what the owner and agents noted about a host. `edit` opens its prose and specs in your editor, and `set --spec k=v` sets specs. Needs a fleet manager. |
| `box new`, `box ls`, `box rm` | Makes, lists and deletes boxes by hand. |
| `box service add <name> --port N -- <cmd>` | Runs a small server in a box that never expires, restarted when it exits and started again after a reboot or My PC ([docs/services.md](docs/services.md)). |
| `box expose <box> <port>` | Publishes one port of a box at an HTTPS address on your tailnet, for your login only ([docs/ports.md](docs/ports.md)). |
| `box ui`, `box app` | Opens the host's dashboard in the browser, or in a window of its own on Windows. |
| `box join [--leave]` | Sets up the agents on this machine, or undoes it. |
| `box help advanced` | Owner commands: the dashboard's controls (such as extending a box), from a terminal. |
| `box update` | Updates `box` now. `--channel off\|stable\|nightly` picks what installs, `--rollback` swaps back. |

[docs/box.md](docs/box.md) has every flag, exit code and setting, and several hosts.

## How it works

**Incus** on the host does the containers, the API, authentication and the web UI. On a Windows PC it
runs in a WSL2 distro, on top of Windows. This repository is the glue:

- **`box`**, on the laptop, is the CLI and MCP server. It bundles the worktree as a git snapshot
  without touching your index, sends it to the box, checks it out in `/work/<repo>` and runs the
  command there, logging so a job can be followed again later.
- **`boxd`**, on the host, serves the dashboard, keeps the queue, and deletes boxes when they expire.
- **`boxtray`**, on a Windows host, sits in the tray and sets the mode. Without it, a host stays in
  Shared.

| Size | CPUs | RAM | Disk |
|---|---|---|---|
| mini | 1 | 1GiB | 18GiB |
| small | 2 | 2GiB | 18GiB |
| medium (default) | 4 | 4GiB | 30GiB |
| large | 8 | 8GiB | 40GiB |
| gpu (the PC's RTX 3070, one at a time) | 6 | 8GiB | 40GiB |

A repo keeps its box for two hours after its last job, so the next run is warm. When a job
ends, what it wrote is copied off its box, where `box_pull` can get it for a day. A throwaway box
then stops at once, and for 30 minutes the next run on the same repo and size can reuse it. A repo's
box that has run no job for 3 minutes is stopped too, and the next run starts it again
with its checkout and caches. When room runs short, idle boxes give way first. Only package caches
in `/cache` outlive a box.

[docs/DESIGN.md](docs/DESIGN.md) is how it works and why, and [docs/VISION.md](docs/VISION.md) is
where it is going.

## Trust and safety

**Your worktree leaves your laptop.** Each run copies it, uncommitted and untracked files included
(not ignored ones), to a box on the host. Whoever runs the host can read it there.

**Boxes are compute, not storage.** They expire, and only `/cache` survives, and that can be wiped at
any time. Push your work to git.

**Commands run as root in the box**, unlike most CI. A test that expects a permission error can pass
or fail differently; [docs/box.md](docs/box.md#running-a-command) shows how to run it as a normal
user.

**Keep secrets out.** Values passed with `--env` are visible in the box, so box refuses names that
look like secrets (`TOKEN`, `SECRET`, `KEY`, `PASSWORD`, `PASSWD`, `CREDENTIAL`).

**Agents get a fenced-off project.** Clients join with a single-use token and a certificate restricted
to the `agents` project, where containers are unprivileged.

**The PC stays yours.** Nothing touches its disks, partitions or boot config. My PC freezes every box
in one click, and the tray holds the boxes to the mode you picked.

**It updates itself.** `box mcp`, `box app` and, on a host, the tray check GitHub hourly and install a newer release on its channel,
checksum checked; the host's `boxd`, tray and `box` follow the channel set on the dashboard.
`box update --channel off`, or `AGENT_BOX_NO_UPDATE=1`, turns it off.

## Documentation

The [documentation map](docs/README.md) finds the right page for the job in front of you:

- [docs/box.md](docs/box.md): every `box` command, flag and setting
- [docs/cloud.md](docs/cloud.md): Modal and Cloudflare, what they cost and how `box setup` deploys them
- [docs/agents/join.md](docs/agents/join.md): setup, written for an agent to follow
- [provision/README.md](provision/README.md): hosts, Linux and Windows
- [docs/queue.md](docs/queue.md): what happens when a run waits
- [docs/ui.md](docs/ui.md): the dashboard and the tray
- [docs/testing.md](docs/testing.md) and [docs/releasing.md](docs/releasing.md): changing and shipping agent-box

## The name

Named for Robert Fano (1917–2016), who founded MIT's Project MAC in 1963 and pioneered time-sharing:
turning one computer into a shared compute utility.
