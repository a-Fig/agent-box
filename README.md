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

A coding agent running a full test suite, `-race`, or a Gradle build on your laptop slows everything
else down. Two agents at once make it worse.

Project Fano offloads that work to disposable Linux containers ("boxes") on a machine you already
own. The agent makes one call: its worktree (uncommitted and untracked files included) syncs to a box,
the command runs there, and the agent gets back the exit code and a short digest of any test
failures. A repo's box stays warm between runs, and nothing in a box is permanent.

On a Windows gaming PC, a tray icon lets you choose how much capacity agents get:
- **My PC** freezes every box and queues new runs.
- **Shared** gives agents part of the machine so the PC stays responsive.
- **Full** makes room for almost three times as many boxes at once.

A box keeps the same CPU and memory size in every mode.

`box join` sets up **Claude Code, Codex, and Antigravity** (in [T3 Code](https://github.com/pingdotgg/t3code)
or a terminal). Cursor and other stdio MCP clients connect with a one-entry config.

> **Early work in progress.** Built for daily use on one setup first and not ready for outside users
> yet. The repository and CLI are still called `agent-box` and `box`.

## Get started

**1. Set up a host.** Ubuntu or Debian, Linux 6.12 or newer, 6 GiB RAM, and 75 GiB free disk, run as
root. Ubuntu 24.04 ships kernel 6.8; install `linux-generic-hwe-24.04` and reboot first.

```sh
sudo apt install -y git
git clone https://github.com/a-Fig/agent-box && sudo agent-box/provision/setup-host.sh --build-base
```

`setup-host.sh` installs Incus and the `agents` project, builds the `agent-base` image, and prints
the `incus remote add` command for clients. Setup takes about 10 minutes (mostly the image build).
The storage pool uses 80% of free disk under `/var/lib` and needs at least 60 GiB: 30 GiB for the
shared cache plus one medium box ([provision/README.md](provision/README.md#a-linux-server) lists
the caps). To set up a Windows gaming PC with the tray, see [provision/README.md](provision/README.md).

**2. Install `box` on each machine your agents run on** (Linux, macOS, or Windows).

```sh
curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | sh
```

```powershell
# Windows PowerShell
irm https://raw.githubusercontent.com/a-Fig/agent-box/main/install.ps1 | iex
```

The installer goes on into `box setup`, which lets the machine's coding agents use your host. It
installs the `incus` command-line client (not Incus itself) if it's missing, finds your host on your
tailnet or takes the line its setup printed, gives Claude Code, Codex, and Antigravity box's tools, and
runs one tiny job to check it all. After a problem, `box setup send` goes on from there; `box setup`
shows what's on and turns it off. If the installer only names the next steps, its release is from before
`box setup`: follow the steps it prints.

You can also hand your agent [docs/agents/join.md](docs/agents/join.md) (which asks before
installing and includes Cursor). From then on, agents offload heavy runs themselves.

## How fast

Measured runs through `box run`:

| Run | Box | Time | Date |
|---|---|---|---|
| Murmur's `go test -race ./internal/daemon` (913 tests) | large | 420s (vs. 1,013s on the laptop) | 2026-11-25 |
| pi-vi's daemon, UI, and vm/provision suites (5,716 tests) | medium | ~4 min | 2026-11-25 |
| pi-vi's `:vi:testDebugUnitTest --rerun` (Android, Robolectric), cold caches | medium | 6m18s | 2026-11-24 |
| Same run, warm caches, in a new throwaway box | medium | 1m05s (80s with launch and sync) | 2026-11-24 |
| PyTorch 4096×4096 matmul, CPU vs. RTX 3070 | gpu | 590ms vs. 10ms | 2026-11-25 |

## What agents get

| Tool | What it does |
|---|---|
| `box_status` | Reports each host's mode, room per size, GPU, queue, and this repo's box. With `note`, appends a dated observation to a host's notes log. |
| `box_run` | Syncs the worktree to a box and runs a command with a required owner-visible reason. Short runs return inline; long runs background in Claude Code, push back to T3 threads, or follow via `box_job`. A run that finds no room waits in a queue, and moves if another host gets room first. |
| `box_job` | Follows a job to completion, reads a slice of its log (`offset`/`limit`), or lists fleet jobs. |
| `box_cancel` | Stops a running job (exit 130) or removes a queued job. |
| `box_pull` | Copies a file or directory (such as coverage or build artifacts) from a job or box back to the laptop. |
| `box_expose` | Publishes one port of the worktree's box at an owner-only HTTPS tailnet URL, or closes it. |

Results start with the job ID, exit code, timing, resource usage, and any warnings. For `go test` or
vitest, they lead with a failure digest (at most 3 KiB): each failed test with its `file:line` and
failing assertion or panic, followed by counts.

| Client | When a long run ends |
|---|---|
| Claude Code (after `box join`) | `box_run` stays open, moves to a background task after 1 minute, and returns the result on completion |
| Codex (or Claude Code without auto-backgrounding) in a T3 Code thread | The result arrives as a new turn, so the agent can end its turn and wait; a busy Claude Code session sees it after its next tool call |
| Any other client, or in a terminal | `box_job` waits up to 10 minutes per call and returns the digest and output tail |

`box join` also installs the [box skill](skills/box/SKILL.md), which tells agents when and how to
offload runs.

## For humans

| Command | What it does |
|---|---|
| `box status` | Shows host availability, mode, room per size, and this repo's box. |
| `box run --reason "..." -- <cmd>` | Runs a command on a box (`--new` throwaway, `--size mini\|small\|medium\|large`, `--gpu` with any size). |
| `box jobs`, `box job <id>` | Lists fleet jobs, or reattaches to one after Ctrl-C. |
| `box cancel <id>` | Stops a running job or removes a queued job. |
| `box pull <id> <path> <dir>` | Copies files out of a job's checkout. |
| `box cloud pause\|resume\|stop` | Pauses or resumes a cloud runner, or pauses and stops all its running jobs. |
| `box setup`, `box setup send` | Shows whether this machine's agents can use your hosts, and on Ubuntu or Debian whether it runs jobs itself, and turns either on or off; `send` turns it on, or adds what is missing and checks it again. |
| `box setup modal`, `box setup cloudflare` | Deploys the Modal cloud runner ($25/mo default cap) or the free Cloudflare fleet manager after showing costs (`--dry-run` previews). Run `setup modal` again to update the runner's code; it keeps your cap. `setup cloudflare --redeploy` updates the manager's code and keeps its tokens. |
| `box setup daytona` | Adds Daytona sandboxes as metered overflow with an API key and nothing to deploy ($25/mo default cap, [docs/cloud.md](docs/cloud.md#box-setup-daytona)). |
| `box setup e2b` | The same with E2B's sandboxes, not tried on E2B itself yet; runs are 50 minutes at most ([docs/cloud.md](docs/cloud.md#box-setup-e2b)). |
| `box setup manager --url <tailnet URL>` | Uses a host's `boxd` as the fleet manager instead of Cloudflare ([docs/cloud.md](docs/cloud.md#a-host-as-the-fleet-manager)). Run `box setup carry` afterward to migrate state ([moving the manager](docs/cloud.md#moving-the-manager)). |
| `box hosts set <name>`, `box hosts remove <name>` | Updates a host's priority, role (`overflow`/`always-on`), waker URL, on/off switch, or cloud limits; removes a host from `hosts.json`. Also editable in `box app`'s Connections page. |
| `box hosts notes <name>` | Views a host's prose, specs, and agent observations (`edit` opens `$EDITOR`; `set --spec k=v` updates specs). Requires a fleet manager. |
| `box new`, `box ls`, `box rm` | Creates, lists, and deletes boxes manually. |
| `box service add <name> --port N -- <cmd>` | Runs a non-expiring service box that restarts on exit and after reboot or My PC ([docs/services.md](docs/services.md)). |
| `box sessions up`, `add`, `pair` | Runs T3 Code threads on the host instead of the laptop, Murmur included; each checkout's commands get a box that stops a minute after the last one ([docs/sessions.md](docs/sessions.md)). |
| `box expose <box> <port>` | Publishes one port of a box at an owner-only HTTPS tailnet URL ([docs/ports.md](docs/ports.md)). |
| `box ui`, `box app` | Opens the dashboard in your browser or in a standalone window on Windows. |
| `box join [--leave]` | Sets up installed coding agents on this machine, or removes the setup. |
| `box help advanced` | Owner-only dashboard controls (such as extending a box) from a terminal. |
| `box update` | Updates `box` now (`--channel off\|stable\|nightly\|host` sets auto-updates; `--rollback` reverts). |

See [docs/box.md](docs/box.md) for every flag, exit code, setting, and multi-host option.

## How it works

**Incus** on the host handles containers, the API, authentication, and raw admin UI. On Windows it
runs inside a WSL2 distro. This repository provides three pieces of glue:

- **`box`** (laptop): CLI and MCP server. Bundles your worktree as a git snapshot without touching
  the index, syncs it to `/work/<repo>`, runs the command, and logs output for reattachment.
- **`boxd`** (host): serves the dashboard, runs the job queue, saves job artifacts, and reaps expired boxes.
- **`boxtray`** (Windows host): sits in the system tray and enforces the chosen mode. Without it, a
  host stays in Shared.

| Size | CPUs | RAM | Disk |
|---|---|---|---|
| mini | 1 | 1 GiB | 18 GiB |
| small | 2 | 2 GiB | 18 GiB |
| medium (default) | 4 | 4 GiB | 30 GiB |
| large | 8 | 8 GiB | 40 GiB |
| gpu (`--gpu` alone: PC's RTX 3070, shared by up to two) | 6 | 8 GiB | 40 GiB |

**Box lifetime.** A repo keeps its box for 2 hours after its last job so the next run starts warm.
After 3 idle minutes, the host stops the box and restarts it on the next run with checkout and
caches intact. When a job ends, files it wrote are copied off the box so `box_pull` can fetch them
for 24 hours. Throwaway boxes stop immediately after saving files and stay reusable for 30 minutes.
When capacity runs short, finished throwaways and idle repo boxes are evicted first. Only `/cache`
outlives boxes: package caches and repos' committed history.

See [docs/DESIGN.md](docs/DESIGN.md) for architecture and [docs/VISION.md](docs/VISION.md) for
long-term direction.

## Trust and safety

- **Your worktree leaves your laptop.** Each run copies the worktree, including uncommitted and
  untracked files (excluding ignored ones), to the host, where anyone with host access can read it.
- **Boxes are compute, not storage.** Boxes expire and `/cache` can be wiped at any time. Push work
  to git.
- **Commands run as root by default.** Unlike most CI, permission tests can skip or pass as root;
  use `--user` (`user: true`) to run as `ubuntu` ([docs/box.md](docs/box.md#running-a-command)).
- **Secrets stay out of `--env`.** Values are visible inside the box, so `box` refuses names
  containing `TOKEN`, `SECRET`, `KEY`, `PASSWORD`, `PASSWD`, or `CREDENTIAL`.
- **Agents are fenced to one project.** Clients join with a single-use token and a certificate
  restricted to the `agents` project, where containers are unprivileged.
- **Cloud sessions hold logins.** `box sessions up` copies your GitHub login and this machine's Incus
  key into a box on the host ([docs/sessions.md](docs/sessions.md#who-can-do-what)).
- **Your PC stays yours.** Nothing touches disks, partitions, or boot config. **My PC** freezes
  every box in one click, and the tray enforces the mode you pick.
- **Auto-updates.** `box mcp`, `box app`, and the host's tray and `boxd` check GitHub hourly and
  install checksum-verified releases on their configured channel. Disable with
  `box update --channel off` or `AGENT_BOX_NO_UPDATE=1`.

## Documentation

Start with the [documentation map](docs/README.md) to find the right page:

- [docs/box.md](docs/box.md): every `box` command, flag, and setting
- [docs/cloud.md](docs/cloud.md): Modal, Daytona and E2B overflow, fleet managers, costs, and `box setup`
- [docs/agents/join.md](docs/agents/join.md): agent-driven client setup
- [provision/README.md](provision/README.md): Linux and Windows host provisioning
- [docs/queue.md](docs/queue.md): how queued runs wait and start
- [docs/ui.md](docs/ui.md): dashboard, Connections, and tray controls
- [docs/testing.md](docs/testing.md) and [docs/releasing.md](docs/releasing.md): testing and shipping releases

## The name

Named for Robert Fano (1917–2016), who founded MIT's Project MAC in 1963 and pioneered time-sharing:
turning one computer into a shared compute utility.

## License

[MIT](LICENSE). The dashboard also includes work from other projects, listed with their licenses in
[THIRD_PARTY_NOTICES](internal/dash/static/assets/THIRD_PARTY_NOTICES).
