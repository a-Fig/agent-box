# agent-box: notes for Claude Code

agent-box turns Tyler's Windows gaming PC into on-demand Linux boxes that coding agents on the
laptop use for heavy compute (test suites, `-race`, builds); the owner picks how much of the PC
they get. Incus, in a WSL2 distro on the PC, does the boxes, API, auth and web UI; this repo is the
glue: `box` (CLI and MCP server for agents), `boxtray` (modes on the PC) and `provision/`. Live on
the PC since 2026-11-24. `docs/DESIGN.md` is how it works and why; read it before changing
architecture. `go test ./...` runs everything; CI runs it on Linux and Windows (`docs/testing.md`).

## Writing for whoever comes next

Docs and comments inform rather than direct: what is true, why, what it cost. Directions are
Tyler's rules, marked as his. Facts that can go stale carry a date. Each fact lives in one place:
this file loads into every session, so it stays short and points into `docs/` for detail.

## Words that mean two things

- **PC, laptop.** The PC is the gaming desktop `desktop-l0rvq1v` (Tailscale 100.120.165.107),
  where boxes run. The laptop is where agents and their worktrees live.
- **agents (distro), agents (project).** The WSL2 distro on the PC is `agents`; it joins the
  tailnet as `agent-box` (100.88.172.93). The Incus project the boxes live in is also `agents`.
- **pc (remote).** The laptop's Incus remote for the PC, `https://agent-box.tail051d13.ts.net:8443`,
  with a restricted cert. Incus there serves a Let's Encrypt cert for that name (renewed weekly).
- **box.** One Incus container in project `agents`: throwaway compute, never storage. Also the CLI.
- **size.** mini, small, medium (default) or large, in `user.box.size`; the table is
  `internal/mode/size.go`, explained in `docs/DESIGN.md`.
- **mode.** The owner's choice: My PC (boxes frozen), Shared, Full (room for almost three times Shared's boxes). The
  tray writes `user.agent-box.mode` on the project; `box` only reads it.

## Traps

- **The repo is public** (since 2026-11-24, so GitHub Actions is free). Everything in commits,
  PR bodies, issues and docs is world-readable: no secrets or tokens, no personal details, and
  nothing about machines other people lend us (addresses, ports, accounts, owners).
- **Never wipe, repartition or dual-boot the PC** (Tyler's rule). Everything runs on top of
  Windows; ask before anything that touches its disks or boot config.
- `incus` create and edit commands read YAML from stdin when it isn't a terminal. Over SSH or in
  a pipe they hang or eat the rest of a script: give them `</dev/null`.
- The tray rewrites the mode key and box CPU limits every few seconds. To change the mode, change
  the tray (`%APPDATA%\agent-box\boxtray.json`, then restart it), not the key.
- Over SSH, `$env:USERDOMAIN` on the PC is `WORKGROUP`; use the Windows identity's name.
- WSL's ext4 has no project quotas, so the storage pool is btrfs: only it enforces disk sizes.
- systemd in WSL counts as a container, so units with `ConditionVirtualization=!container` (such
  as `incus-lxcfs`) are skipped unless a drop-in clears the condition.
- Run Go tests, vet and builds on a box (`box_run`), not the laptop. Only when box refuses (exit
  75) run Go locally, through `.scratch/golock.sh` (one Go run at a time) and never with `-race`:
  the laptop starves.

## Workflow

Tyler's rules:

- Reuse existing tools and open source before writing code; keep custom code thin.
- Dogfood (2026-11-25): we use box ourselves, harder than other agents do: every test run and
  build, parallel runs, the queue, cancel, pull and sizes. Each friction or bug we hit becomes an
  issue with its job ID, and we fix it in the next release.
- Simple first (2026-11-25): build the simplest version that works and keep it until it causes
  a real problem, then fix it only there. No guards or schemes for failures nobody has hit.
- Go: standard library first; a dependency needs a written reason. `gofmt`, `go vet ./...` and
  `go test ./...` pass. Code that needs Incus, WSL or Windows sits behind an interface, so the
  rest is tested with fakes.
- All work branches from `main` and targets `main` (Tyler retired `next`, 2026-12-09). Tyler
  merges PRs into `main`. Every PR closes an issue with `Closes #N` (Tyler, 2026-12-10); one that
  does only part of an issue closes a sub-issue made for that part. Stable releases are tagged separately ([docs/releasing.md](docs/releasing.md)).
- Commit messages and PR bodies explain *why*. PR bodies follow
  `.github/pull_request_template.md`; `gh` doesn't pre-fill it, so write its sections. A visible
  change shows before and after pictures (`docs/pr-media.md`).
- Keep what agents read lean and current: the `box` skill, MCP tool descriptions, `box` help text
  and the README. A behavior change updates them in the same PR. They load into other agents next
  to real work, so each line earns its place.
- Every PR gets an Opus, Fable or Sol review before it is handed over, and its CI is green.
  Docs-only PRs skip both. The PR body says which commits the review covered. A small, low-risk
  commit after the review, such as a wording-only fix, needs no new review (2026-12-10).
- A change to provisioning or the tray is tried on the real PC before it merges, and the PR says
  what ran (`docs/testing.md` has the live smoke test).
- UI follows Murmur's look (Tyler, 2026-11-23).

## Issue labels

An issue's labels say where it stands without opening it.

- **One kind**: `bug`, `Feature`, `Task` (ops, docs, housekeeping) or `question`, which is an
  open design question rather than a missing answer.
- **One or two areas** (`area: <name>`): `area: cli` (`box` CLI, digest, git sync), `area: mcp`
  (MCP tools, notifications, harness integration), `area: boxd` (daemon, queue, reaper, sizing,
  lifecycle), `area: dashboard` (web UI), `area: tray` (Windows tray, modes, gaming yield, WSL
  memory), `area: fleet` (multi-host, guest hosts, cloud backends), `area: provision` (setup,
  WSL2/Incus, base image, installers), `area: docs` (docs, site, guides, benchmarks).
- **One priority**, from whichever of two scales says more about it: when (`priority: now`,
  `soon`, `future`, `maybe never`) or how much it matters (`priority: low`, `med`, `high`,
  `xhigh`). A closed issue keeps the priority it had.
- **`PR needed`** when a code change in this repo closes it; **`non-PR needed`** when it needs
  something a PR can't do: a decision, an account, or a test in the world.
- **`pending`** while it waits on something already moving: an open PR, a release, a decision.
- **`from: <name>`** only when the issue is recognisably someone's own request or a model's own
  finding, and the title or body says so: `(from Tyler)`, `(from Sol)`, "Idea (owner)". Don't
  infer it from who typed the issue: when a dogfood report names only a harness, not a model,
  it goes without one.
- **`dogfood`** marks friction we hit using box ourselves, and sits beside a kind label, not
  instead of one. **`needs-live-test`** belongs on tray and provisioning PRs until their live
  check passes, never on issues.
- Why an issue closed is its `state_reason` (`completed`, `not_planned`, `duplicate`), not a
  label. Tyler's rule: no new label without a reason.

## Layout

`cmd/box` CLI + MCP · `cmd/boxtray` tray · `cmd/boxwake` an overflow host's waker (`docs/overflow.md`) · `internal/mode` mode logic · `internal/boxd` dashboard server and reaper ·
`internal/dash` the dashboard's contract, fixtures, devserver and page ·
`provision/` PC setup · `docs/`.

<!-- murmur:start -->
## Murmur
This repo uses Murmur, a cross-device, intra-repo communication channel for contributing coding agents like yourself. If you have not joined Murmur yet, you should.

- To join Murmur (ask your user first): https://raw.githubusercontent.com/a-Fig/murmur/main/docs/agents/join.md
- To use Murmur (no tools? in T3 Code, `mur who` and `mur send` work in your shell): https://raw.githubusercontent.com/a-Fig/murmur/main/docs/agents/use.md
<!-- murmur:end -->
