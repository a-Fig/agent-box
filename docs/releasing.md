# Releasing and updating

Cut a stable release by tagging `main`; every shipped part then checks for a newer release on its
channel (stable by default) and updates itself.
Use [Cutting a release](#cutting-a-release) for the steps, and [Safety](#safety) before changing
the process.

_History: planned 2026-11-25. Tyler asked for a release process "clean and auto-updating, like
Murmur's" (2026-11-25). Murmur's is in a-Fig/murmur `docs/releasing.md` and `internal/update`._

## Why

On 2026-11-25 alone, agent-box shipped five releases by hand. Each one meant rebuilding
`box.exe` into `C:\Users\smash\bin`, copying the skill into three agent configs, and pushing
boxd to the PC. Two things went wrong that a release process would have prevented:

- The PC's boxd unit file had drifted from the repo, so every job scan failed.
- A setup re-run put back a stale boxd.

The tray has never been updated since it was installed. A second laptop, or the friend's
machine (#8), would multiply all of this.

## What ships

There are five parts. Each one updates itself.

| Part | Runs on | Held open by | Updated by |
|---|---|---|---|
| `box.exe` (CLI, MCP server, hook, watcher) | laptop | every agent session's MCP server | `box` itself (below) |
| box skill (`skills/box/SKILL.md`) | laptop, 3 agent configs | nothing | `box`, with the binary |
| `boxtray.exe` (tray and headless enforcer) | PC, Windows | the tray, the `agent-box-enforcer` task | the tray itself |
| `boxwake.exe` (an overflow host's waker, [overflow.md](overflow.md)) | an overflow host, Windows | its scheduled task | boxwake itself |
| `boxd` and its systemd unit | PC, `agents` distro | systemd | a timer in the distro, through `install-boxd.sh` (#46) |

The `agent-base` image changes rarely and takes minutes to rebuild. It stays manual
(`setup-host.sh --rebuild-base`), and a release says when it needs a rebuild.

## Cutting a release

A release is a pushed tag `vX.Y.Z` on `main`, as in Murmur.

1. Merge reviewed PRs into `main`, with CI green.
2. Choose the commit on `main` that passed CI and was published as a nightly, then push a stable
   tag at that commit. `.github/workflows/release.yml` builds the parts below, runs `govulncheck`, and
   publishes a GitHub release with `SHA256SUMS`:
   - `box-windows-amd64.exe`, `box-linux-amd64`, `box-linux-arm64`, `box-darwin-arm64`,
     `box-darwin-amd64` (`install.sh` and `install.ps1` download these)
   - `boxtray-windows-amd64.exe`
   - `boxwake-windows-amd64.exe` (#571)
   - `boxd-linux-amd64`
   - `agent-box-boxd.service`, `install-boxd.sh`
3. The version is the tag, built in with `-X` (`version.Tag`). Each binary's `--version` says it
   as its second word, `box v0.3.0 (e823842, 2026-11-25 07:12 UTC)`, and a plain `go build` says
   only its commit and never updates itself, as in Murmur. The release checks that box and boxd
   say the tag before it publishes.
4. `govulncheck` stops a release that reaches a known vulnerability. Its first run (2026-11-25)
   found twelve in Go 1.27.1's standard library, so `go.mod` moved to 1.27.4. Newly listed ones
   can stop a release that changed nothing: four in 1.27.4 did on 2026-12-10, fixed by 1.27.5.

**Nightlies are automatic, stable releases are by hand** (Tyler, 2026-11-25).
- A push to `main` that passes CI is tagged `vX.Y.Z-nightly.YYYYMMDD.N` and published as a
  prerelease (`.github/workflows/nightly.yml`, on test.yml's run; it fires only from `main`'s copy
  of the file). X.Y.Z is the latest stable release with its patch raised by one, `v0.0.1` while
  there is none, and N counts that day's nightlies. A commit already out is not tagged again.
  Pruning keeps the newest seven, as in Murmur.
- A stable `vX.Y.Z` is tagged by hand, on a commit a nightly already ran.

**One branch, `main`** (Tyler, 2026-12-09). A `next` branch held the cloud stack (#281 and the
PRs on it) from 2026-11-28 so it could merge before v0.1.9 without shipping in it. Once it had
all gone into `main`, keeping the two in step cost more than it saved, and `next` was deleted.

**Channels** (#329, from Tyler, 2026-11-28; until then every part followed stable only, his
2026-11-25 rule). Each machine chooses, as Murmur's Settings → About does
(a-Fig/murmur `internal/update/setting.go`):

- **Off**: nothing installs on its own; the by-hand commands below still do.
- **On** (stable, the default): GitHub's latest release, which is never a prerelease.
- **On, nightly**: the newest release by tag, nightly or stable (`update.Client.Newest`); test
  prereleases still install only by hand.

A PC host's choice covers its boxd and tray, and the box on the host's own machine (#553). It is
set on the dashboard's Settings, and boxd keeps it in the `agents` project as
`user.agent-box.updates` (`off`, `nightly`, unset for stable). The tray's updater and
`update-boxd.sh` read it at their hourly checks. The laptop's box has its own,
`box update --channel off|stable|nightly`, in `update.json`, also set from Settings' This laptop
row in box app. An overflow host's boxwake follows the box on its own machine, from the same
`update.json`, and stable where there is none: reading the host's choice from Incus would start
its distro (#571). On a host (the tray keeps `host.json` beside `update.json`), box follows the
host's choice and hold while its own is unset; `box update --channel host` unsets it again.
`AGENT_BOX_NO_UPDATE=1` wins over either, and the page says when it does. The tray, boxwake, boxd and box
pick their release with one rule, `update.Target` (`internal/update/channel.go`);
`update-boxd.sh` asks the installed boxd for it (`boxd -update-target`). box on a laptop has no
hold, so the rule gives its channel's release. If the choice can't be read, a check is skipped
rather than taken for stable. For the tray and box, installing an older release by hand pins the
channel's release, so the hourly check doesn't undo it, on nightly too. `update-boxd.sh` has no
pin: a boxd installed by hand that is older than its channel's release is replaced at the next
hourly run.

Moving from nightly to stable doesn't go back to an older release, as in Murmur: a nightly stays
until a stable release passes it. **Go back to stable** on the dashboard does go back:

- it writes the newer nightly that boxd or the tray runs to `user.agent-box.update-hold`;
- each part running that nightly, or an older one, then leaves it at its next hourly check. On
  the nightly channel it installs the newest release newer than the hold when one is out, and
  goes back to stable only when none is; on the stable channel it installs the latest stable
  release, older or not. Going forward came with #354 (2026-11-29): a host held at a nightly and
  set to nightly once a newer nightly was out went back to v0.1.10, from before #329, which can't
  follow nightly, and stayed there until a newer stable release;
- a rollback pin (`boxtray-update.json`) doesn't stop it, back or forward, as boxd has no pin, and
  a hold is never lowered (a second press, or a stale page, gets 409);
- so the tray rolled back by hand onto a nightly at or below the hold doesn't stay there: at
  its next check it leaves, forward on nightly and to stable on stable. To stay on such a
  nightly, set updates Off first;
- builds from before #329 know no hold (`Version.channels` is false), so they aren't offered it;
- the nightly channel takes no nightly that isn't newer than the hold, so the same nightly doesn't
  come straight back. Murmur hit that loop (its #1197): releases from before its hold didn't know
  the hold, so the stable release it went back to took the nightly again at once. Here, every
  release from before #329 follows stable only, so one gone back to stays there.

The hold stays in the project. Once both parts run something newer, it does nothing more. A
nightly at or below it that is installed by hand leaves it at the next check, as above, unless
updates are Off. The laptop's box has no Go back to stable; `box update --version <tag>`
installs one.

### The crypto module

`release.yml` builds with `GOFIPS140=v1.0.0`, which takes Go's crypto from the frozen v1.0.0 module.
FIPS mode itself stays off (`godebug fips140=off` in `go.mod`). The reason is memory: since Go 1.27
the current module has a 32 MB buffer (`crypto/internal/fips140/drbg`) that only FIPS mode uses,
and Windows charges each running process for it. An idle `box mcp` went from 53 MB of committed
memory to 19 MB (2026-12-22). The cost is that a fix to that module's code reaches a release only
when Go ships a newer frozen module: `ls $(go env GOROOT)/lib/fips140` lists them. Drop the setting
when an idle `box mcp` built without it is as small.

## How each part updates

All of them follow the same steps:
1. Check the channel's release (above) at most hourly.
2. Download the part's asset and verify it against `SHA256SUMS`.
3. Run the new binary with `--version`, and refuse it unless it prints the tag.
4. Swap it in, keeping the old one beside it as `.old`.

A part never moves to an older version on its own, except to go back to stable from a held nightly
when its channel offers nothing newer than the hold,
and `AGENT_BOX_NO_UPDATE=1` turns all of this off.

- **box.exe** (`cmd/box/update.go`, `internal/update`). There's no daemon on the laptop. The
  check runs in `box mcp` and in `box app` (before it opens the window, then hourly in it), and
  on a host the tray's active enforcer runs it hourly as `box update --auto` with the `box.exe`
  on PATH, logging what it says to `boxtray.log` (`boxtray-headless.log` for the headless
  enforcer) (#552):
  - at start, then hourly, under `update.lock` with a stamp (`update.json`, beside the jobs
    folder in `%LOCALAPPDATA%\agent-box`), so all sessions together ask GitHub once an hour. It
    compares the release with the box on disk (its `--version`), since another session may
    have updated it already. A dev build never updates itself;
  - Windows lets a running exe be renamed, so `box.exe` becomes `box.old.exe` and the new file
    takes its name. A `box.old.exe` that a session still runs is renamed aside and removed by
    a later update. Once the box on disk isn't the one `box mcp` runs, it hands
    each tool call to that one (#70), so running sessions get the new code at their next call
    (`box_run` and `box_pull` always go to it, so a session killed mid-call doesn't lose the job
    or leave half a copy);
  - the new box then installs its skill wherever the installed skill is one an update replaced
    (`box skill-sync`; `update.json` keeps their SHA-256s), and leaves a skill someone edited
    alone. A session sees only its own configs (`~/.claude`, `$CLAUDE_CONFIG_DIR`,
    `$CODEX_HOME` or `~/.codex`, and Antigravity's `$GEMINI_HOME`, `~/.gemini` and T3 provider
    homes), and T3 and Codex sessions here use different ones, so every `box mcp` also runs that
    sync hourly;
  - by hand: `box update` checks now, `box update --version <tag>` installs a release, a
    nightly or a test prerelease, and `box status` says when a newer release on its channel is
    out. Installing one older than the channel's latest release pins it like a rollback, until
    `box update` or a newer release.
- **boxtray.exe** (`cmd/boxtray/update.go`). The active enforcer, tray or headless, reads the
  host's channel and hold from the project hourly and installs that channel's newer release (or
  the stable release it goes back to) with the same steps, keeping `boxtray.old.exe`. It reports
  `AGENT_BOX_NO_UPDATE` in its build (`updatesOff` in `user.agent-box.tray-version`).
  - Every boxtray process stats `boxtray.exe` each tick (5 s). When the file has changed and is
    another release than its own, older too (a rollback), the process starts the new one with
    `--after-update` and exits. Restarted processes run outside their scheduled tasks.
    That holds for the active one and the headless one standing aside alike, so both run the new
    code within seconds of a swap. The new process waits up to 20 s for the old one's mutexes.
  - The tray restarts itself, not through its scheduled task: Task Scheduler's restart-on-failure
    doesn't restart a program that exits with an error (#97, tried on the PC 2026-11-25). The
    headless enforcer's gap is a few seconds; the tray's is covered by the headless one, as at
    logon.
  - `boxtray.exe --update <tag>` installs a release, nightly or test prerelease by hand, logging
    to `boxtray.log`. It is also the rollback: one older than the latest stable release pins, so
    the hourly check skips that release until a newer one (`boxtray-update.json`).
- **boxwake.exe** (`cmd/boxwake/update.go`, #571). The waker checks hourly with the same steps,
  keeping `boxwake.old.exe`, and looks at `boxwake.exe` once a minute. When that is another release
  than its own, it starts the new one with `-after-update`, watches it for 2 s, and exits.
  - It does so only while it has no runtime it started, is starting or is shutting down: a waker
    never shuts down a distro another one started ([overflow.md](overflow.md#the-idle-shutdown)).
    A request that arrives during those 2 s may go unanswered.
  - The new process runs outside the scheduled task, so a logon would start a second waker. A
    named mutex lets one serve an address: the task's leaves it to the one that runs.
  - A new build that ends within the 2 s leaves the old one serving, which tries again in an hour.
  - `boxwake -update <tag>` installs a release, nightly or test prerelease by hand, and pins as the
    tray's does (`boxwake-update.json`).
- **boxd.** An `agent-box-update.timer` in the distro runs `update-boxd.sh` 2 minutes after the
  distro starts, so a PC coming out of My PC updates early (#554), then hourly. It reads the
  host's channel and hold, has the installed boxd pick the release (`boxd -update-target`; a boxd
  from before #329 doesn't know it, and the script takes the latest stable release itself), fetches
  the release's `boxd`, unit and `install-boxd.sh`, checks them and probes the new boxd, and runs that
  `install-boxd.sh`, which health-checks the new boxd and rolls back. A boxd that isn't a release
  (`deploy-boxd.sh`'s, or one from before `-version`) is left alone, so a boxd first goes onto
  releases by hand: `agent-box-update-boxd <tag>` as root in the distro. Tried on the PC on
  2026-11-25 against a test prerelease (provision/README.md). `update-boxd.sh` itself is installed
  by `setup-host.sh`, not by a release, so a change to it reaches the PC with a setup re-run.
  boxd reads `AGENT_BOX_NO_UPDATE` from `/etc/agent-box/update.env` when it starts, for the page.

## Safety

- **No canary** (Tyler's simple-first rule, 2026-11-25): a stable tag by Tyler's hand is the
  guard. The 10-minute wait for boxd's health was dropped before it was built.
- **Rollback.** `box update --rollback` swaps `.old` back in, and `boxtray.exe --update <tag>` and
  `boxwake -update <tag>` install an older tag. The hourly
  check then skips the release rolled back from until a newer one comes out.
- **What the checksum proves.** It catches a damaged download. It doesn't prove who built the
  file, as in Murmur. The repo is public, and only Tyler and his agents can push tags.
- **Visible.** The dashboard already shows each part's commit (#52), and will show its version.
  `box status` says when the laptop is behind.

## Order of work

1. `release.yml` and `nightly.yml` (tag on a green main), versions from tags, `box update --version`.
2. boxd's update timer: the easiest part, since #46 did most of it.
3. box.exe's self-update and the skill sync.
4. The tray's self-update, tried live with the tray running and with only the headless enforcer.
5. Retire the manual steps in the `box-rollout` notes and in this doc.

## Decided (Tyler, 2026-11-25)

1. Merges to main are tagged automatically as nightlies. Stable releases are tagged by hand.
2. Installed parts follow stable only. Changed on 2026-11-28 (#329): each machine chooses Off,
   stable or nightly, as in Murmur.
3. Image rebuilds stay manual.
