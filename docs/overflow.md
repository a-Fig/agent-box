# Overflow hosts

An overflow host is a machine someone also uses, lent for runs the always-on hosts can't take
(#439). The PC is an always-on host: WSL, Incus and boxd run all the time and hold RAM even with
no boxes (#365). An overflow host runs none of that while it is idle. Only its waker runs.

This page covers what exists as of 2026-12-09. Starting the runtime on demand, the idle
shutdown and the installer are later steps of #439, and aren't built yet.

## What is built

- **The role.** `"role": "overflow"` in `hosts.json` (`box hosts set <name> --role overflow`). An
  overflow host never takes a queued run, and with no priority of its own it comes after always-on
  hosts and before cloud ones. Its priority decides its place like any host's (`docs/box.md`).
- **The waker, `boxwake`.** A small program that runs outside the host's runtime and answers one
  question: is the runtime up. `box` asks it before anything else, so an idle overflow host shows
  as `asleep` in `box hosts`, `box status` and `box_status`, and nothing is asked of its WSL
  distro. An asleep host takes no run yet.
- **The short teardown.** `"role": "overflow"` in the host's `boxd.json` makes its boxd keep a
  finished box five minutes, not the always-on 30 minutes or 2 hours.

## The waker

`boxwake` listens on loopback (`127.0.0.1:7790`). `tailscale serve` puts it on the tailnet over
HTTPS and adds the caller's tailnet login, and `boxwake` answers only logins on its owner list,
as boxd does. A request that didn't come through loopback, or carries no listed login, gets 403.

Its config is `boxwake.json`, beside the tray's `boxtray.json` (`%APPDATA%\agent-box` on Windows):

```json
{
  "distro": "agents-overflow",
  "owners": ["you@example.com"]
}
```

- `distro` is the WSL distro that holds this host's runtime. `boxwake` looks at that one distro
  and no other.
- `owners` are the tailnet logins allowed to ask. Empty lets nobody in.
- `listen` (default `127.0.0.1:7790`) must be a loopback address.
- `disk` is a folder (not a file) on the drive that holds the distro's disk, for the free-space
  reading. The default is the system drive. One that can't be read stops `boxwake` at start.

`boxwake -config <file> -log <file>` runs it; `-version` prints its build.

### `GET /v1/state`

```json
{
  "runtime": "off",
  "since": "2026-12-10T03:00:41Z",
  "machine": {"at": "2026-12-10T03:00:42Z", "cpuPct": 8.2, "memTotal": 16498810880, "memFree": 5127974912, "diskFree": 17921048576}
}
```

- `runtime` is `off` or `ready` today: whether `wsl.exe -l --running` lists the distro. Listing
  never starts a distro. `starting`, `stopping` and `failed` (with a `reason`) are in the contract
  (`internal/wake`) for the steps that start and stop the runtime.
- `since` is when this waker first saw the runtime in that state, so it starts over when the
  waker restarts.
- `machine` is the whole machine's load, read when someone asks: CPU over 200 ms, physical
  memory, and free disk. It is left out when it can't be read.
- One reading, good or failed, answers every caller for 5 seconds after it ends. A failed one
  is written to the log.
- The answer is 503 when the state can't be told: `wsl.exe` didn't run, or this Windows account
  has no distro of that name (a mistyped `distro`, or `boxwake` started under another account;
  WSL's distros are per account). `box` treats anything but 200 as a waker that didn't answer and
  probes the host as it would any other.
- Anyone who can reach the machine's loopback can ask while claiming a login, as with boxd. That
  shows only this state. It gets a check on the request's host name before the waker can start
  anything.

On the `box` side, the host's `hosts.json` entry names the waker:
`box hosts set <name> --wake https://<host>.<tailnet>.ts.net:7790`.

## The short teardown

An always-on host keeps a box after its last job ended so the next run finds its checkout and
caches: 30 minutes for a throwaway, 2 hours for a repo box. An overflow host's runtime can only
shut down once its boxes are gone, so each of those minutes holds the owner's memory for
nothing. With `"role": "overflow"` in `/etc/agent-box/boxd.json`, boxd keeps a box 5 minutes
after its last job ended, a throwaway and a repo box alike.

- When a job ends, the always-on expiry is written first, as on any host: by boxd, by the
  throwaway pool, or by an older `box`, which doesn't know the host's role. On its next pass, a
  few seconds later, boxd pulls that down to 5 minutes after the job's end. The reaper deletes
  the box once the expiry passes, as it does on any host.
- Only an expiry a job's end gave is shortened. A box with a job running or being set up, a
  service, and a claimed box keep theirs. A hold still stands: `box new`'s own time, or the
  dashboard's.
- A second run inside the 5 minutes can reuse a repo box or a pooled throwaway, and the box gets
  a fresh 5 minutes when that run ends. The 5 minutes count from the last job to end on the box.
- A run's files can be pulled for 5 minutes after it ends; its log and result stay in boxd's
  history. `box` still says a finished box is kept "up to 30 minutes", which is wrong on an
  overflow host until `box` reads the host's own figure.
- An expiry written by hand (`incus config set`) that is no later than the always-on one looks
  the same as a job's, so it is shortened too. A hold isn't.
- A host with no role, the PC included, behaves exactly as before: the keep times, what it
  reports, and the writes it makes are unchanged, and tests hold that.
- The host reports the 5 minutes in its `/api/state` config (`keptAfterJob`). A box launched
  with no job yet keeps the 2 hours it gets anywhere.
- Idle cooling (the stop after 3 idle minutes) is off on an overflow host: the box is deleted
  two minutes later anyway, and a run inside those minutes would have to start it again.

## What it costs while idle

Measured on the laptop on 2026-12-09 (Windows 11, a build of this branch, run by hand on
loopback): about 11 MB of RAM (working set) and no CPU time at all over five idle minutes. It
does nothing between questions: no timers and no polling. Its commit charge is about 47 MB, which
is address space Go reserves and Windows counts, not memory in use. One question costs about
0.3 s, most of it `wsl.exe` and the CPU sample. #234's aim was 10 to 20 MB and under 0.1% of a
core.
