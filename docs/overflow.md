# Overflow hosts

An overflow host is a machine someone also uses, lent for runs the always-on hosts can't take
(#439). The PC is an always-on host: WSL, Incus and boxd run all the time and hold RAM even with
no boxes (#365). An overflow host runs none of that while it is idle. Only its waker runs.

This page covers what exists as of 2026-12-09. Starting the runtime on demand, the short
teardown, the idle shutdown and the installer are later steps of #439, and aren't built yet.

## What is built

- **The role.** `"role": "overflow"` in `hosts.json` (`box hosts set <name> --role overflow`). An
  overflow host never takes a queued run, and with no priority of its own it comes after always-on
  hosts and before cloud ones. Its priority decides its place like any host's (`docs/box.md`).
- **The waker, `boxwake`.** A small program that runs outside the host's runtime and answers one
  question: is the runtime up. `box` asks it before anything else, so an idle overflow host shows
  as `asleep` in `box hosts`, `box status` and `box_status`, and nothing is asked of its WSL
  distro. An asleep host takes no run yet.

## The waker

`boxwake` listens on loopback (`127.0.0.1:7790`). `tailscale serve` puts it on the tailnet over
HTTPS and adds the caller's tailnet login, and `boxwake` answers only logins on its owner list,
as boxd does.

`tailscale serve` is the only way in, so the login `boxwake` sees is always one Tailscale
checked. Every program on the machine reaches a loopback port and can send the login header
itself, so `boxwake` believes the header only on a connection Tailscale made. It looks the
connection up in Windows's TCP table and checks the process at the other end: the Tailscale
service's own, or the `tailscaled.exe` that service started, after it and in its session
(2026-12-09: the proxy's connections belong to that second process). A connection anything else
made gets 403 whatever it sends, and so does every request while Tailscale isn't running or the
connection's owner can't be told.

- What this stops is claiming someone else's login. It doesn't keep the machine's own programs
  out: one that asks through serve's address (`https://<host>.<tailnet>.ts.net:7790`) is, to
  Tailscale, the machine's own login, whichever Windows account runs it. It gets in if that
  login is in `owners`, and gets 403 if not, as on a machine lent by someone else. An
  administrator on the machine can get past all of it.
- A page in a browser on any of an owner's devices can send a plain request through serve too.
  It can't read the answer. Before the waker can start anything, a request that changes
  something needs a header a page can't send (#439 step 4).
- The serve entry must be the HTTP proxy, which writes the login header itself:
  `tailscale serve --bg --https=7790 http://127.0.0.1:7790`. A TCP forward to that port
  (`--tcp`, `--tls-terminated-tcp`) passes the caller's bytes through, login header included,
  on a connection Tailscale made, so it would undo the check.
- A request costs one read of the TCP table, one service query and usually one list of the
  machine's processes, a few milliseconds together. The TCP table read is IPv4's, which is why
  `listen` must be IPv4.
- A request whose connection can't be traced to its owner is logged, once a minute at most.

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
- `listen` (default `127.0.0.1:7790`) must be an IPv4 loopback address.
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

On the `box` side, the host's `hosts.json` entry names the waker:
`box hosts set <name> --wake https://<host>.<tailnet>.ts.net:7790`.

## What it costs while idle

Measured on the laptop on 2026-12-09 (Windows 11, a build of this branch, run by hand on
loopback): about 11 MB of RAM (working set) and no CPU time at all over five idle minutes. It
does nothing between questions: no timers and no polling. Its commit charge is about 47 MB, which
is address space Go reserves and Windows counts, not memory in use. One question costs about
0.3 s, most of it `wsl.exe` and the CPU sample. #234's aim was 10 to 20 MB and under 0.1% of a
core.
