# Overflow hosts

An overflow host is a machine someone also uses, lent for runs the always-on hosts can't take
(#439). The PC is an always-on host: WSL, Incus and boxd run all the time and hold RAM even with
no boxes (#365). An overflow host runs none of that while it is idle. Only its waker runs.

This page covers what exists as of 2026-12-10. The installer and the runtime ran that day on a
16 GB Windows 11 laptop (WSL 3.0.5), by the live test in `docs/testing.md`; the measurements
below that carry that date are from it.

## What is built

- **The role.** `"role": "overflow"` in `hosts.json` (`box hosts set <name> --role overflow`). An
  overflow host never takes a queued run, and with no priority of its own it comes after always-on
  hosts and before cloud ones. Its priority decides its place like any host's (`docs/box.md`).
- **The waker, `boxwake`.** A small program that runs outside the host's runtime and answers one
  question: is the runtime up. `box` asks it before anything else, so an idle overflow host shows
  as `asleep` in `box hosts`, `box status` and `box_status`, and nothing is asked of its WSL
  distro.
- **Waking on demand.** When `box run` picks an asleep host it asks the waker to start the
  runtime, waits for `ready`, and runs there as on any host.
- **Room.** A run wakes the host only when its box fits in what the machine has free now, and
  the boxes' caps are set from that at each start.
- **The short teardown.** `"role": "overflow"` in the host's `boxd.json` makes its boxd keep a
  finished box five minutes, not the always-on 30 minutes or 2 hours.
- **The idle shutdown.** Once the runtime has held nothing for two minutes, the waker asks boxd
  to refuse new runs and shuts the distro down. A run that arrives meanwhile wakes it again.

## What a run may take

The machine is its owner's, and in use. Three things keep a run inside what is free
(`internal/wake/room.go`). None of them polls: the machine is read when a run asks.

- **A run goes there only when it fits now.** The waker's state carries the machine's free
  memory, CPU load, CPU count and free disk, read from Windows when someone asks. A box fits when
  its memory is free beyond 3 GiB kept back (2 GiB for the owner, 1 GiB for the runtime itself:
  WSL's VM, Incus, Tailscale, boxd), its CPUs are idle beyond 2 kept back, and the
  distro's drive has 10 GB free. A medium box (4 GiB, 4 CPUs) needs 7 GiB free; a small one 5.
  Otherwise the host is full for that run: `box` says
  `asleep, and its machine is in use: 4.1GiB RAM free, and a medium box needs 4GiB with 3.0GiB kept back`
  and the run goes to the next host or the queue. `box hosts` shows what would fit.
- **The waker checks again before it starts anything.** `POST /v1/start` names the run's size.
  The waker reads the machine for that start and answers 409 with the reason when the box
  doesn't fit, so a reading `box` took earlier can't wake a machine that has filled up since.
  A machine it can't read starts nothing.
- **WSL's own ceiling counts too.** WSL's VM may have half the machine's memory unless the
  owner's `.wslconfig` says otherwise (`[wsl2] memory=`; the waker reads that file and never
  writes it), and boxes get 3/4 of the VM, in whole GiB. On a 16 GB machine that is about 5 GiB
  for boxes, so a large box (8 GiB) never fits there however much is free, and `box hosts`
  says `room for a medium box`.
- **The boxes' caps follow what was free.** When a start succeeds, the waker sets the Incus
  project's `limits.memory` and `limits.cpu` from that same reading: free memory less the 3 GiB,
  in whole GiB, and the idle CPUs less 2.
  They are held inside what the distro has: 3/4 of the VM's memory, its CPUs. Runs that
  arrive while the runtime is up are placed by Incus's own room, like on any host, so together
  they fill what was free at the start and no more. The caps `setup-host.sh` wrote are only the
  ceiling a first start replaces.

What this doesn't do, as of 2026-12-09:

- The caps are set once per start. If the owner starts something heavy while a box runs, the box
  keeps its memory until its job ends; nothing is taken from a running box.
- Incus refuses a cap below what the host's stopped repo boxes already hold. The caps then stay
  as the last start left them, and the log says so.
- A run that arrives while the host is shutting down is fitted against a machine whose runtime
  still holds its memory, and again right after the distro stops. Both readings can show less
  free than there will be, so on a tight machine such a run goes elsewhere. The caller is told
  why.
- The 3 GiB and the 2 CPUs are constants in `room.go`. The runtime's own 1 GiB held up in the
  live test (2026-12-10): with the runtime up and no box, Windows had 0.7 and 1.5 GiB less
  free than with it off (two readings, on a machine in use). With one small box that had just
  built this repo it had 3.0 GiB less (6.2 to 3.2), which is the box's 2 GiB and that 1.

### Giving memory back

- **WSL's VM grows by itself**, up to its ceiling (half the machine's RAM unless `.wslconfig`
  says otherwise), as boxes use memory. Nothing here sets that ceiling.
- **The idle shutdown gives everything back.** About seven minutes after the last job the distro
  is terminated. If no other distro runs, WSL's VM goes with it; if one does (Docker Desktop's),
  the VM stays, and what it hands back depends on the next point. With no other distro up, the
  live test had the memory back two minutes after the shutdown: 6.2 GiB free before the wake,
  3.2 with a box up, 6.0 after (2026-12-10). With Docker Desktop up it wasn't tried.
- **`autoMemoryReclaim` can't be scoped to this distro.** It is a `[experimental]` key in
  `%USERPROFILE%\.wslconfig`, which is global: every WSL 2 distro on the machine runs in one VM
  ([Microsoft's wsl-config page](https://learn.microsoft.com/en-us/windows/wsl/wsl-config));
  a distro's own `/etc/wsl.conf` has no memory key. Current WSL lists its default as
  `dropCache`, so a recent WSL may already return cached memory. The installer doesn't touch
  it. Setting `gradual` is the owner's choice, and not a free one: users report hangs with
  Docker Desktop's Resource Saver under both `gradual` and `dropCache`
  ([microsoft/WSL#11066](https://github.com/microsoft/WSL/issues/11066), closed unfixed).

### Disk

The distro's disk is one VHDX file that grows as it is used, and Incus's pool inside it is the
most the boxes, their images and the cache can ever take. `-PoolGB` sets that, and `-CacheGB`
the cache volume inside it.

- The installer measures the Windows drive itself. Inside WSL the distro's disk shows its
  nominal 1 TB, so `setup-host.sh` can't tell what the drive has.
- Unset, the pool is 80% of the drive's free space, at most 200 GB, and the cache 30 GB, as on
  the PC. The pool must hold the cache and one medium box (30 GB), so the defaults need 75 GB
  free.
- The smallest setup inside today's floors is `-PoolGB 40 -CacheGB 10`: 50 GB free on the drive
  (the pool and 10 GB to spare). What it would really use is less: on the PC, after two weeks of
  daily use, the pool held 29 GiB, 14 GiB of that cache (2026-12-09). On the laptop the VHDX
  was 9.7 GB after the install with the base image, and 10.4 GB after the live test's dozen
  short runs, one of them a build of this repo (2026-12-10).
- The waker keeps 10 GB of the drive free: with less, no run wakes the host.
- The VHDX is made sparse where `wsl --manage <distro> --set-sparse true` is supported (a
  per-distro setting WSL still calls experimental), so space the boxes free goes back to
  Windows.

## Setting one up

On Windows, from an Administrator PowerShell in a checkout's `provision` folder, or the
one `box setup files <folder>` writes:

```powershell
Set-ExecutionPolicy -Scope Process RemoteSigned    # Windows refuses scripts by default; this window only
$env:TS_AUTHKEY = 'tskey-auth-...'    # or -TailscaleAuthKey; joins the distro to your tailnet
.\install-pc.ps1 -Overflow -BoxdPath C:\...\boxd -BoxwakePath C:\...\boxwake.exe -BuildBase
```

`boxd` is the release's `boxd-linux-amd64` and `boxwake.exe` its `boxwake-windows-amd64.exe`, which
releases after v0.2.0 carry (#571).

The auth key must not be an ephemeral one: Tailscale removes an ephemeral node soon after it
goes offline, and this distro is offline most of the time.

`-Overflow` is the same installer as the PC's with these differences, each because the machine
is someone's own:

- The distro is `agents-overflow`, beside any `agents` distro, which it doesn't touch. It joins
  the tailnet as `agent-box-<remote>` (`agent-box-laptop`).
- `%USERPROFILE%\.wslconfig` is left alone. That file is shared with every WSL distro on the
  machine (Docker Desktop's too), so the installer sets no memory, swap or reclaim in it.
- WSL itself is left alone: no `wsl --update` and no default version, since both act on the
  WSL the owner's other distros run on. Incus needs WSL's kernel to be 6.12 or newer, and
  `setup-host.sh` stops and says so if it isn't; updating WSL is then the owner's to do.
- The boxes' ceiling is sized from what the distro sees, as on a Linux server
  (`provision/README.md`): 3/4 of its RAM, a box per 2 GiB, its CPUs. Each start then
  lowers the CPU and memory caps to what the machine has free
  ([What a run may take](#what-a-run-may-take)).
- No keep-alive task and no tray. Nothing starts the distro but the waker, for a run.
- No GPU: the project doesn't allow the devices a GPU box needs.
- boxd's config gets `"role": "overflow"` (the short teardown and the idle shutdown) and the
  host's own `machineId`.
- `boxwake.exe` is copied to `%LOCALAPPDATA%\agent-box`, `boxwake.json` is written with the
  distro's name, its drive and the owner's tailnet login (read from the distro), and a Scheduled
  Task starts `boxwake` at logon. The task has no window and no stored password; once started it
  runs until the machine restarts.
- The certificate timer fires a minute after each start, not 10: the distro is rarely up that
  long. The update timer fires after 2 minutes, as on every host.
- The distro is shut down when setup ends (`wsl --terminate agents-overflow`).

It needs 30 GB free on the drive that holds the distro, like the PC's install, and with the
default cache 75 GB ([Disk](#disk)). `-InstallDir` picks another drive. `-BoxdPath` and
`-BoxwakePath` are both required.

Three steps are left to the owner, and the installer prints them:

1. `tailscale serve --bg --https=7790 http://127.0.0.1:7790` on Windows puts the waker on the
   tailnet. Serve is tailnet-only (Funnel is what opens a port to the internet, and nothing here
   uses it), and the waker lets in only the logins in `owners`.
2. Add the client. The distro is off by then and the add needs it up, so first hold it up from
   a window on the host: `wsl -d agents-overflow --exec sleep 600`. It goes off by itself when
   that ends. Then make the client's token, with the line the installer prints
   (`setup-host.sh --remote <name> --overflow --client-only` in the distro), and run the
   `incus remote add` line that prints on the machine that runs `box`. The token is made here
   and not at install because Incus keeps a pending token only while it runs, and the distro
   is shut down when the install ends (the first live install's token was dead by this step,
   2026-12-10).
3. List the host in the client's `agent-box/hosts.json`, beside the hosts already there. Without
   a `hosts.json`, `box` uses only its default host, so a new file names that one too:

   ```json
   {"hosts": [
     {"name": "pc", "remote": "pc"},
     {"name": "laptop", "remote": "laptop", "role": "overflow", "wake": "https://<machine>.<tailnet>.ts.net:7790"}
   ]}
   ```

   The `wake` address is the Windows machine's own tailnet name, not the distro's.

Things on the machine that aren't the installer's doing, seen in the live test (2026-12-10):

- WSL forwards a distro's loopback ports to Windows's loopback by default, so boxd (7766) and
  Incus (8443) answer on `127.0.0.1` on Windows while the distro is up, as they do on the
  PC. Incus asks for a client certificate. boxd believes the login header from loopback, so a
  program on the machine can use boxd's page as its owner. The machine's programs are its
  owner's own; on a machine lent by someone else that is their programs.
- All of a machine's WSL distros share one VM and its network. This distro adds its own
  Tailscale and an Incus bridge inside that VM.

### Taking it off again

On the host, in an Administrator PowerShell of the same Windows account:

```powershell
Stop-Process -Name boxwake -Force      # as Administrator: the waker is in another logon session, and one that updated itself is no longer its task's
Unregister-ScheduledTask agent-box-boxwake -Confirm:$false
tailscale serve --https=7790 off
wsl --unregister agents-overflow      # deletes the distro and its disk
Remove-Item $env:APPDATA\agent-box\boxwake.json, $env:LOCALAPPDATA\agent-box\boxwake*
```

Then delete the install folder (`<drive>:\agent-box\wsl\agents-overflow`), remove the
`agent-box-<remote>` node in the Tailscale admin console, and on the client take the host out of
`hosts.json` and run `incus remote remove <remote>`.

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
- `owners` are the tailnet logins allowed to ask. Empty lets nobody in. An install with no
  Tailscale key can't know the login, so it writes none here or in boxd's config; once the
  distro has joined, running `setup-host.sh` and then the installer again fills both in.
- `listen` (default `127.0.0.1:7790`) must be an IPv4 loopback address. When another program
  holds the port, `boxwake` says so once in its log and asks again every 30 seconds until it is
  free: nothing restarts the task, so one that gave up left the host asleep until the next
  logon (seen on the first live install, 2026-12-10).
- `idleShutdown` (default `"2m"`) is how long the runtime holds nothing before it is shut down;
  `"off"` never shuts it down. See [the idle shutdown](#the-idle-shutdown).
- `disk` is a folder (not a file) on the drive that holds the distro's disk, for the free-space
  reading. The default is the system drive. One that can't be read stops `boxwake` at start.

`boxwake -config <file> -log <file>` runs it; `-version` prints its build. One from a release keeps
itself current, on the channel of the `box` on the same machine, and restarts into the new build
only while its distro is off or is its owner's ([releasing.md](releasing.md#how-each-part-updates)).
`boxwake -update <tag>` installs a release by hand. A second waker for the same `listen` address
leaves it to the first.

`boxwake.json` is read at start. To apply a change, in an Administrator PowerShell:
`Stop-Process -Name boxwake -Force`, then `Start-ScheduledTask agent-box-boxwake`. Stopping the task
alone doesn't stop a waker that updated itself, which runs outside it.
Do it while the distro is off (`wsl -l --running`): a waker that starts while it is up never shuts it
down ([the idle shutdown](#the-idle-shutdown)).

### `GET /v1/state`

```json
{
  "runtime": "off",
  "since": "2026-12-10T03:00:41Z",
  "machine": {"at": "2026-12-10T03:00:42Z", "cpuPct": 8.2, "memTotal": 16498810880, "cpus": 16, "memFree": 5127974912, "runtimeMax": 8249405440, "diskFree": 17921048576}
}
```

- `runtime` is one of five states.
  - `off`: `wsl.exe -l --running` doesn't list the distro. Listing never starts a distro.
  - `ready`: the distro runs. Whether its services answer could only be asked inside it, and
    asking a distro that has just stopped starts it, so a look doesn't ask. A start does, once,
    before it calls the runtime ready; after that `box`'s own probe of the host is what finds a
    broken one, and the host then reads as unreachable.
  - `starting`: a start is under way.
  - `failed`, with a `reason`: the last start failed. It stays until the next start, or until
    the distro runs. `since` is when that start failed.
  - `stopping`: an idle shutdown is under way. A start asked for now is kept, and follows it.
- `since` is when this waker first saw the runtime in that state, so it starts over when the
  waker restarts.
- `machine` is the whole machine's load, read when someone asks: CPU over 200 ms, the CPU
  count, physical memory, the most memory WSL's VM may have (`runtimeMax`), and free disk. It is left out when it can't be read. It is what a
  run is fitted against ([What a run may take](#what-a-run-may-take)).
- One reading, good or failed, answers every caller for 5 seconds after it ends. A failed one
  is written to the log.
- The answer is 503 when the state can't be told: `wsl.exe` didn't run, or this Windows account
  has no distro of that name (a mistyped `distro`, or `boxwake` started under another account;
  WSL's distros are per account). `box` treats anything but 200 as a waker that didn't answer and
  probes the host as it would any other.

### `POST /v1/start`

Starts the runtime and answers with its state, without waiting for the start: `ready` (200) if
the distro already runs, else `starting` (202). The caller then reads `/v1/state` until it says
`ready` or `failed`. The waker reads the machine afresh first, so the answer can take a few
seconds on a busy machine.

- `?size=mini|small|medium|large` is the box the run wants; without it, medium. When that box
  doesn't fit in what the machine has free, the answer is 409 with the reason and nothing is
  started ([What a run may take](#what-a-run-may-take)). A start that follows an idle shutdown
  is checked again once the distro is down.
- A start that succeeds sets the boxes' CPU and memory caps from the same reading.
- It needs the header `X-Agent-Box-Wake: 1`, and gets 403 without it. A page in a browser on
  one of the owner's devices reaches the waker through serve with the owner's login, and can't
  send that header.
- It starts this host's distro and nothing else: one `wsl.exe -d <distro> --exec sleep infinity`
  that `boxwake` holds, which is how the PC keeps its distro up too. It never runs
  `wsl --shutdown`.
- Only a distro that is off is started. One that already runs is answered `ready` and left
  exactly as it is, whoever started it.
- A start under way is every caller's. Two runs waking the host cause one start.
- The runtime is called ready once the distro's systemd has `incus`, `agent-box-boxd` and
  `tailscaled` all active.
- A start has 3 minutes (a cold WSL start took 20 s on the PC, #370). One that fails or runs
  out of time ends as `failed` with the reason, and the distro it brought up is terminated
  (`wsl.exe --terminate <distro>`), so a failed start doesn't leave a half-started runtime on
  the machine.
- A caller who has gone by the time the waker has read the machine gets no start.
- While a start is under way `/v1/state` answers `starting` without reading the machine.
- A start asked for while an idle shutdown is under way answers `stopping` (202). The shutdown
  isn't called off, because boxd may already refuse runs; once the shutdown has ended the
  waker starts the distro again if it went down, and leaves one that stayed up as it is. The
  caller reads `/v1/state` through `stopping` (and `starting`) to `ready`.
- The `wsl.exe` that holds the distro outlives `boxwake`, so a waker that is restarted finds
  the distro running and reads it as `ready`. It doesn't shut that one down when it idles
  (see [the idle shutdown](#the-idle-shutdown)).

`box` does the asking (`docs/box.md`): it gives a wake the waker's 3 minutes and 3
more, and after a failed start it leaves the host alone for 10 minutes, so that not every run
waits out the same failure.

On the `box` side, the host's `hosts.json` entry names the waker:
`box hosts set <name> --wake https://<host>.<tailnet>.ts.net:7790`.

## The idle shutdown

The runtime is shut down when it holds nothing, and only boxd knows what it holds. So the waker
asks boxd, and boxd has the last word.

- **Only a distro this waker started is shut down.** One its owner started by hand, or one that
  was already running when `boxwake` started, is the owner's: the waker never asks it anything
  and never stops it. A distro the waker started that went off and was started again by hand
  is the owner's too. What that costs: if `boxwake` itself is restarted while its distro is up,
  it no longer knows the distro as its own, and the distro stays up until its owner stops it
  (`wsl --terminate <distro>`) or the machine restarts.
- One case isn't told apart: the waker's distro stops by itself and its owner starts it by hand
  inside the 30 seconds between two looks. The waker still takes it for its own.
- It errs toward leaving a distro up: a `wsl.exe` that fails to list the distros reads as "off",
  and the waker then stops counting the distro as its own.
- While its distro runs, `boxwake` asks every 30 seconds whether the runtime holds anything, by
  running `boxd -idle` inside the distro. It asks nothing while the distro is off, since running
  a command in a distro starts it.
- "Nothing" is no queued job and no box. A box is where a running or paused job lives and where
  a finished one's files wait for `box pull`, so no box covers all of those. With the short
  teardown a finished box is gone five minutes after its job.
- After `idleShutdown` of nothing (default two minutes) the waker runs `boxd -drain`. boxd looks
  again, and if something has arrived it says what and nothing is shut down. Otherwise boxd
  refuses new runs from then on, and the waker runs `wsl.exe --terminate <distro>`. On the
  default times a distro is down about seven minutes after its last job ends.
- A start, a box, a queued job or a question that fails each starts the two minutes over.
- `"idleShutdown": "off"` in `boxwake.json` leaves a started distro running until its owner
  stops it; a time, like `"10m"`, sets the spell (30 seconds at least; the waker looks every
  30 seconds, so the shutdown comes up to that much later).

**A run can't land in a runtime that is going down.** `box` launches its box straight on Incus,
so boxd can't refuse it at the door. They meet on the project instead:

- A drain first sets two keys on the Incus project: `user.agent-box.draining` to `true`, and
  `user.agent-box.draining-until` to the time the drain ends, ten minutes on. It counts the boxes
  second.
- `box`, on an overflow host, reads them after its box exists and before it starts the job. Once
  the time has passed it is no drain; `true` with no time, or one `box` can't read, is one. The time is the runtime's and
  `box` compares it with the laptop's clock, so this assumes the runtime's clock is less than ten
  minutes behind (WSL's can fall behind while the machine sleeps).
- So either boxd counts the run's box and refuses the drain, or `box` sees the drain, starts
  nothing, finds the host `stopping` and wakes it again. The run says so:
  `<host> began shutting down after idling; nothing started`.
- The shutdown can also take Incus away before `box` gets as far as reading the keys, and the
  run's setup then fails. `box` asks the waker, and if the runtime is `stopping` or `off` it
  wakes the host again the same way:
  `<host> shut down after idling as the run was set up; nothing started`.
- Either happens once a run. A host that turns the run away twice is left out like any other.
- `box run --box`, which goes straight to the default host, reads the keys too, but doesn't
  wake the host: it is refused, and says that a run without `--box`, or with `--host`, does.
- boxd's queue refuses with code `draining` (409) during a drain. Overflow hosts take no queued
  runs anyway.
- The keys are in Incus's database, so they outlive the shutdown they were set for. The boxd that
  starts after a wake clears both before it serves, so a run needn't wait out the ten minutes.
- Only a boxd whose `boxd.json` says `"role": "overflow"` drains; any other answers 409.
- boxd counts the boxes of the `agents` project only, so `hosts.json` refuses a `wake` URL on
  a host whose project is another one.
- What isn't covered: `box` reads the keys only on a host its own `hosts.json` calls
  `overflow`. A client that lists the host without the role doesn't read them.
- If the distro isn't shut down after a drain (`--terminate` failed), the drain ends by itself
  at its time, and the host takes runs again. The waker tries again after the next idle
  spell, which on the default times comes first and starts the ten minutes over.
- A `box` or boxd from before 2026-12-25 knows only the `true`. Such a `box` keeps off a host that
  drained and wasn't shut down until its boxd clears the keys: at its next start, or when a later
  drain finds something left.

`boxd -idle` and `boxd -drain` ask the boxd running on the host, on its loopback address as the
host's first owner: exit 0 for nothing held (and, with `-drain`, now draining), 3 with what is
held on standard output, 1 when boxd couldn't be asked. `GET` and `POST /api/drain` are the
same two questions.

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
  history. `box run --new` and the pushed result say 5 minutes when `hosts.json` gives the host
  the overflow role (#561). An older `box` says 30.
- An expiry written by hand (`incus config set`) that is no later than the always-on one looks
  the same as a job's, so it is shortened too. A hold isn't.
- A host with no role, the PC included, behaves exactly as before: the keep times, what it
  reports, and the writes it makes are unchanged, and tests hold that.
- The host reports the 5 minutes in its `/api/state` config (`keptAfterJob`), and its role as
  `overflow: true` there (#528). A box launched
  with no job yet keeps the 2 hours it gets anywhere.
- Idle cooling (the stop after 3 idle minutes) is off on an overflow host: the box is deleted
  two minutes later anyway, and a run inside those minutes would have to start it again.

## What it costs while idle

Measured on the laptop on 2026-12-09 (Windows 11, a build of this branch, run by hand on
loopback): about 11 MB of RAM (working set) and no CPU time at all over five idle minutes. That
build did nothing between questions. Since the idle shutdown it wakes on a timer every 30
seconds, and while the distro isn't one it started that is all it does: no `wsl.exe` runs.
Installed as the task, over five minutes with the distro off (2026-12-10): 9.8 MB working
set, 0.016% of a core on average. Its commit charge is about 47 MB, which
is address space Go reserves and Windows counts, not memory in use. One question costs about
0.3 s, most of it `wsl.exe` and the CPU sample. #234's aim was 10 to 20 MB and under 0.1% of a
core.
