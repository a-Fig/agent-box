# Testing agent-box

Pick the check by what changed.
Unit tests prove the logic with fakes; they do not prove that Incus, WSL, Windows or the PC still agree with it.

| Change | Check |
|---|---|
| Plain Go logic | `go test ./...` on a box; `go vet ./...` and `gofmt` in the same pass |
| `cmd/box` behaviour | The unit tests, then the live smoke test's job, detach and pull checks |
| Queue or dashboard behaviour | The unit tests and `scripts/browser-tests.sh`, then the matching live check below |
| Provisioning, tray or mode enforcement | The unit tests; the live smoke test on the real PC when it's worth it, before or after the merge |
| Docs only | Links, headings and the reader path; no live run |

If `box` refuses a run with exit 75, use the laptop path below.
Do not run two heavyweight Go jobs on the laptop at once.

## On the laptop

Tests, vet and builds run on a box (`box run`, CLAUDE.md). Go isn't on the laptop's PATH, and
the laptop starves when two Go runs overlap, so when box refuses (exit 75), run Go through the lock
wrapper, one run at a time, and never with `-race`:

```sh
bash .scratch/golock.sh go test ./...
```

`.scratch/` is gitignored; the wrapper is a few lines (`mkdir` lock, Go from `~/sdk/go1.27.3/bin`).
Unit tests use fakes for Incus, git (sometimes real git in a temp repo), WSL and Windows, so they
need no PC.

`TestIncusRunnerLive` compares box's own Incus client with the `incus` command on a real host. It
runs only when it is given a box to try them on, which it writes a few config keys and files to, so
make one for it:

```sh
box new incus-parity --size mini --ttl 30m
BOX_LIVE_INCUS=pc:incus-parity bash .scratch/golock.sh go test -run TestIncusRunnerLive -v ./cmd/box
box rm incus-parity
```

## CI

`.github/workflows/test.yml` runs on every PR and every push to `main`:

- **Linux:** `gofmt`, `go vet` (also for Windows, macOS and `-tags desktop`), `go test -race`, a
  syntax check and shellcheck of `install.sh`, `scripts/pr-media.sh`, the provisioning scripts and
  the scripts inside `provision/*.yaml`, and the Modal runner's Python tests.
- **Dashboard:** `scripts/browser-tests.sh`, the page's browser tests against the devserver. It runs on a
  box too.
- **Windows:** `go vet`, `go test`, a build of `boxtray.exe`, a parse of `install.ps1` and
  `provision/*.ps1`, and the `.wslconfig` merge test. The tests of `cmd/box` are split over
  three runners.
- **Site and controller:** their Node tests.

## Live smoke test on the real PC

A merge doesn't wait for this (Tyler, 2026-12-23). It is for a change to `box`, provisioning or
the tray whose tests leave a real doubt, or for a nightly once it is on the PC. This is the checklist that passed on 2026-11-24 (Incus 7.6, all seven checks). Run it from Windows
PowerShell on the laptop, at the repository root, with the restricted remote `pc` set up and the
tray in Shared or Full. It creates disposable boxes and removes only the ones it creates.

### Build box and make a test box

```powershell
New-Item -ItemType Directory -Force '.scratch/bin' | Out-Null
$box = Join-Path (Resolve-Path .).Path '.scratch/bin/box.exe'
bash .scratch/golock.sh go build -o .scratch/bin/box.exe ./cmd/box
$repo = (Resolve-Path .).Path
incus --version
& $box ls
if ($LASTEXITCODE -ne 0) { throw 'box ls failed' }
$name = 'smoke-' + [Guid]::NewGuid().ToString('N').Substring(0, 12)
& $box new $name
if ($LASTEXITCODE -ne 0) { throw "Creating $name failed" }
```

`box ls` shows names, status and expiry. Leave other boxes alone; the project allows 10 (`limits.instances`).

### Run the repository tests and check the idle expiry

```powershell
function Assert-BoxExpiry([string]$Name, [double]$Hours, [DateTimeOffset]$From = [DateTimeOffset]::UtcNow) {
    $raw = incus --project agents config get "pc:$Name" user.expires
    if ($LASTEXITCODE -ne 0) { throw "Could not read expiry for $Name" }
    if ($raw -notmatch 'Z$') { throw "Expected a UTC expiry for $Name, got $raw" }
    $left = ([DateTimeOffset]::Parse($raw) - $From).TotalHours
    if ([Math]::Abs($left - $Hours) -gt (5.0 / 60.0)) {
        throw "Expected $Name to expire about ${Hours}h from now, got $raw"
    }
    Write-Host "$Name expires at $raw"
}

Assert-BoxExpiry $name 2
Push-Location -LiteralPath $repo
try {
    & $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name -- go test ./internal/...
    if ($LASTEXITCODE -ne 0) { throw 'Remote Go tests failed' }
} finally { Pop-Location }
$ended = [DateTimeOffset]::UtcNow
# Wait for the cleanup timer to observe the end, after setup grace.
Assert-BoxExpiry $name 2 $ended
```

### Detach with Ctrl-C and reattach

```powershell
Push-Location -LiteralPath $repo
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name -- 'echo smoke-job-started; sleep 75; echo smoke-job-finished; exit 7'
```

After `smoke-job-started` appears, press Ctrl-C once. Record the job ID printed by `box`. Keep the PowerShell session open and use its prompt to check the expiry and reattach.

```powershell
& $box ls  # This box should show job protected.
$job = '<job ID printed by box run>'
& $box job $job
if ($LASTEXITCODE -ne 7) { throw 'Reattached job did not return 7' }
Pop-Location
```

The reattached log should end with `smoke-job-finished`. A reusable box can show `job protected` through the 10-minute setup grace. After the timer reconciles it, check that the expiry is two hours from when the job ended.

### Verify My PC mode and restricted access

Use the tray to select My PC and wait until the project reports `mypc`.

```powershell
incus --project agents project get pc:agents user.agent-box.mode
Push-Location -LiteralPath $repo
try {
    & $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name --no-queue -- 'echo THIS_SHOULD_NOT_RUN'
    if ($LASTEXITCODE -ne 75) { throw 'Expected dry fallback exit 75 in My PC mode' }
} finally { Pop-Location }
```

The command should return `75` without printing `THIS_SHOULD_NOT_RUN` in its output. Without
`--no-queue` it would wait in the PC's queue and run once the mode is back. Restore the prior tray mode. With the restricted `pc` remote confirmed, check that Incus refuses the project update. The fallback restores the original limit if the check reveals an unexpectedly privileged client.

```powershell
$original = incus --project agents project get pc:agents limits.cpu
if ($LASTEXITCODE -ne 0 -or $original -notin '12', '32') { throw 'Unexpected project CPU limit. Stop and verify the target.' } # 32 in Full, 12 otherwise
$denial = incus --project agents project set pc:agents limits.cpu=99 2>&1
$code = $LASTEXITCODE
if ($code -eq 0) {
    incus --project agents project set pc:agents "limits.cpu=$original"
    if ($LASTEXITCODE -ne 0) { throw 'The client changed the limit and could not restore it' }
    throw 'The client could change the project CPU limit. The original limit was restored.'
}
if (($denial -join "`n") -notmatch '(?i)restricted|forbidden|not authorized|permission denied') {
    throw "Expected an authorization refusal. Got $denial"
}
& $box rm $name
if ($LASTEXITCODE -ne 0) { throw "Could not remove smoke box $name" }
```

### Verify automatic cleanup of a throwaway

```powershell
Push-Location -LiteralPath $repo
try {
    $log = & $box run --reason "Live smoke test of agent-box (docs/testing.md)." --new -- 'echo throwaway-smoke-ok' 2>&1
    if ($LASTEXITCODE -ne 0) { throw ($log -join "`n") }
} finally { Pop-Location }
$text = $log -join "`n"
$jobLine = [regex]::Match($text, '(?m)^box: job \S+ on (?<box>\S+)')
if (-not $jobLine.Success -or $text -notmatch 'throwaway-smoke-ok') {
    throw "Missing throwaway output or box name`n$text"
}
$throwaway = $jobLine.Groups['box'].Value
$instances = incus --project agents list pc: --format json | ConvertFrom-Json
if ($LASTEXITCODE -ne 0) { throw 'Could not list instances after the run' }
if (-not ($instances | Where-Object { $_.name -eq $throwaway })) { throw "Throwaway $throwaway is already gone" }
& $box rm $throwaway
```

The throwaway is kept for 30 minutes after a run ends, for `box pull`, and the
run's last line says so (since #86). A queued job or a launch short of room may take it sooner.

If a previous step left the named smoke box behind, use `box ls` to confirm the printed name and remove only that box.

### Test status, job control, log pages, and artifact pulls

Run `box status` in the repo and again from a directory outside Git, such as the laptop's temp
directory. Both show mode, capacity and advice. The repo run also shows its named box or tells
you that it has yet to be created.

```powershell
& $box status
Push-Location -LiteralPath $env:TEMP
try { & $box status } finally { Pop-Location }
$name = 'toolsmoke-' + [Guid]::NewGuid().ToString('N').Substring(0, 10)
& $box new $name
if ($LASTEXITCODE -ne 0) { throw "Creating $name failed" }
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name --env SMOKE_LABEL=tools -- 'printf "%s\n" "$SMOKE_LABEL"'
if ($LASTEXITCODE -ne 0) { throw 'Environment smoke failed' }
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name --timeout 1s -- 'sleep 20'
if ($LASTEXITCODE -ne 124) { throw 'Expected exit 124 from the timeout' }
```

The environment check prints `tools`. To test forced termination, repeat the timeout with
`trap "" TERM; sleep 20` as the shell command. It returns `124` after the 10-second grace period.

Start a job that produces a log, leaves two artifacts and waits on a child.

```powershell
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --box $name -- 'echo abcdefghijk; echo file-ok > smoke-file.txt; mkdir -p smoke-tree/sub; echo dir-ok > smoke-tree/sub/result.txt; sleep 180 & child=$!; echo "CHILD_PID=$child"; wait "$child"'
```

After `CHILD_PID` appears, record the job ID and PID and press Ctrl-C to detach.

```powershell
$job = '<printed job ID>'
$child = '<printed child PID>'
& $box jobs --box $name
& $box job $job --offset 2 --limit 4
& $box cancel $job
& $box job $job
if ($LASTEXITCODE -ne 130) { throw 'Cancelled job did not return 130' }
incus --project agents exec "pc:$name" -- ps -o stat= -p $child
$out = Join-Path (Resolve-Path .).Path ".scratch/smoke/$name"
& $box pull $job smoke-file.txt $out
& $box pull $job smoke-tree $out
Get-Content (Join-Path $out 'smoke-file.txt')
Get-Content (Join-Path $out 'smoke-tree/sub/result.txt')
& $box rm $name
```

The jobs list shows the job running before cancellation. The page prints `cdef` and reports
next offset `6`. The same job ID and offsets can be tested with MCP `box_job`, which returns
`nextOffset` in `structuredContent`. Cancellation should report exit `130`, and `ps` should
show no live child. The two pulls should print `file-ok` and `dir-ok`.

### Box sizes

On 2026-11-25, main `0d574a0`: the caps (10, 24, 24GiB in Full), and a small box's size, memory,
disk, `limits.cpu.priority=0` and 2 CPUs in Full after a tick, all as below. Since #597 a box has
its size's CPUs in every mode and `limits.cpu` follows the mode instead (32 in Full since #733, 12 otherwise). The two large boxes
weren't tried, since another agent's job was running.

```powershell
incus --project agents project get pc:agents limits.instances   # 10
incus --project agents project get pc:agents limits.cpu         # 32 in Full, 12 in Shared
$small = 'sizesmoke-' + [Guid]::NewGuid().ToString('N').Substring(0, 8)
& $box new $small --size small
if ($LASTEXITCODE -ne 0) { throw "Creating $small failed" }
incus --project agents config get "pc:$small" user.box.size     # small
incus --project agents config get "pc:$small" limits.memory     # 2GiB
incus --project agents config device get "pc:$small" root size  # 18GiB
Start-Sleep 10
incus --project agents config get "pc:$small" limits.cpu        # 2, in either mode
& $box status   # "room for:" counts the small box. Shared (12GiB): 1 large, or 2 medium, or 5 small, or 9 mini at most
& $box new --size large
& $box new --size large   # in Shared, with 2GiB + 8GiB used, the second large is refused: exit 75, "no room"
if ($LASTEXITCODE -ne 75) { throw 'Expected exit 75 for a launch over the memory cap' }
```

Remove the boxes it made with `box rm` (check `box ls` for the large one's name). Then, in a repo
whose box exists as medium, `box run --size small -- true` should say it uses a throwaway small
box, and leave the medium box as it was.

### Memory cap and reclaim

Needs the tray from the change under test. The cap follows the mode, and never drops below what
boxes hold:

```powershell
incus project get pc:agents limits.memory   # 32GiB in Full, 12GiB in Shared or My PC
```

With a large and a small box (10GiB) plus a medium (4GiB), switching Full to Shared leaves it at
14GiB; removing the large one takes it to 12GiB within a tick.

Reclaim, on the PC: fill a medium box with about 3GiB that stays resident, then pick My PC,
and watch Windows get the RAM back:

```powershell
"{0:N2} GB free, vmmem {1:N2} GB" -f ((Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory/1MB), ((Get-Process vmmemWSL).WorkingSet64/1GB)
wsl -d agents -u root -- cat /sys/fs/cgroup/lxc.payload.agents_<box>/memory.swap.current   # about 3GiB
wsl -d agents -u root -- cat /sys/fs/cgroup/lxc.payload.agents_<box>/memory.swap.max       # the box's limits.memory in bytes
```

On 2026-11-24 a 3.26GB box went to swap in 3.2s, and within 35s vmmem fell by 3.1 GB and Windows'
free memory rose by 3.2 GB. Set one box's `memory.swap.max` to 0 by hand: the tray
puts it back within a tick.

### GPU box

Its parts passed on the PC on 2026-11-25 (nvidia-smi, PyTorch CUDA, one at a time, the stop in
My PC, `box pull` from the stopped box), and two boxes at once with a third refused on 2026-12-23,
though not this checklist end to end. Start in Shared
or Full.

```powershell
incus --project agents project get pc:agents restricted.devices.unix-char   # allow
incus --project agents project get pc:agents restricted.devices.disk.paths  # /usr/lib/wsl/lib,/usr/lib/wsl/drivers
& $box status   # gpu: free
# The CUDA driver API through ctypes: init, a context, a 1 GiB alloc and a copy round trip.
# A here-string without double quotes, because PowerShell 5.1 mangles nested ones.
$check = @'
nvidia-smi && python3 - <<PY
import ctypes
c = ctypes.CDLL('libcuda.so.1')
assert c.cuInit(0) == 0
n = ctypes.c_int()
assert c.cuDeviceGetCount(ctypes.byref(n)) == 0 and n.value >= 1
ctx, d = ctypes.c_void_p(), ctypes.c_uint64()
assert c.cuCtxCreate_v2(ctypes.byref(ctx), 0, 0) == 0
assert c.cuMemAlloc_v2(ctypes.byref(d), 1 << 30) == 0
src, dst = ctypes.create_string_buffer(b'agent-box-gpu-ok', 16), ctypes.create_string_buffer(16)
assert c.cuMemcpyHtoD_v2(d, src, 16) == 0 and c.cuMemcpyDtoH_v2(dst, d, 16) == 0
assert dst.raw == src.raw
print('cuda ok:', n.value, 'device(s), 1 GiB alloc and copy round trip')
PY
'@
Push-Location -LiteralPath $repo
try {
    & $box run --reason "Live smoke test of agent-box (docs/testing.md)." --gpu -- $check
    if ($LASTEXITCODE -ne 0) { throw 'GPU box smoke failed' }
} finally { Pop-Location }
```

`nvidia-smi` lists the RTX 3070 and the check prints `cuda ok: 1 device(s), ...`; the throwaway
is kept 30 minutes for `box pull` (`box ls`), and holds a place on the GPU: `box rm` it first. Then, in
Full, check that two share the GPU, a third is refused, and My PC stops both:

```powershell
Push-Location -LiteralPath $repo
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --gpu -- 'nvidia-smi -l 5'   # press Ctrl-C after the first table; record the job ID
& $box status                           # gpu: in use: job <id>; 1 more fits
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --gpu -- 'nvidia-smi -l 5'   # the same again: a second box, beside the first
& $box run --reason "Live smoke test of agent-box (docs/testing.md)." --gpu --no-queue -- true     # exit 75: pc: GPU is in use
if ($LASTEXITCODE -ne 75) { throw 'Expected exit 75 for a third GPU box' }
Pop-Location
```

A box of another size gets the GPU too: `& $box run ... --gpu --size small -- 'nvidia-smi && nproc'`
lists the RTX 3070 and prints 2 (passed 2026-12-23).

Pick My PC in the tray. Within a tick both GPU boxes show `STOPPED` in `box ls`,
and `nvidia-smi` on Windows no longer lists their processes. Then:

```powershell
& $box job '<job ID>'   # exit 75: the GPU box was stopped because the PC's owner switched it to My PC
incus --project agents config get 'pc:<gpu box>' user.box.stopped   # mypc
incus --project agents config get 'pc:<gpu box>' user.expires       # about 30 minutes from the stop
```

Back in Shared, the box stays stopped, and the next
`box run --gpu` deletes it and launches a fresh one.

## Live test of an overflow host

For a change to `install-pc.ps1 -Overflow`, `boxwake` or boxd's drain. It runs on the lent machine
with its owner's OK, because it starts WSL there and leaves a Scheduled Task. It never runs
`wsl --shutdown`, never edits `.wslconfig`, and doesn't touch other distros.

Before: note `wsl -l -v`, `wsl --version`, free disk, free memory, and `tailscale serve status`,
so the end state can be compared. Build `boxd` (Linux) and `boxwake.exe` on a box and pull them.
The drive needs 50 GB free for the smallest setup (`-PoolGB 40 -CacheGB 10`), 75 for the defaults.

1. **Install.** `install-pc.ps1 -Overflow -BoxdPath ... -BoxwakePath ... -BuildBase` in an
   Administrator PowerShell. Expect: the `agents-overflow` distro, no change to `.wslconfig`
   (compare its hash), other distros still running (Docker Desktop's, if it was up), the
   `agent-box-boxwake` task, and the distro off at the end (`wsl -l --running`). Note the size
   of the VHDX: that and the pool's use after the runs below are the disk number for
   `docs/overflow.md`.
2. **Connect.** Run the three printed steps (serve on 7790; the distro held up with
   `wsl -d agents-overflow --exec sleep 600` while `--client-only` makes the token and the
   client runs its `incus remote add`; the `hosts.json` entry). `box hosts` shows the host
   `asleep` with the machine's load and `room for a <size> box`, and once the `sleep` has ended
   `wsl -l --running` doesn't list the distro: looking didn't wake it.
3. **Idle cost.** With the distro off, read `boxwake`'s working set and CPU over five minutes
   with `Get-Counter '\Process(boxwake)\% Processor Time','\Process(boxwake)\Working Set'`
   (the task's process belongs to another logon session, so `Get-Process` shows no CPU time
   without elevation). #234's aim: 10 to 20 MB, under 0.1% of a core.
4. **Cold start.** With the PC in My PC or full, `box run` a short command. Expect
   `waking laptop`, then the job's output. Time from the command to the first output line.
5. **Two runs, one start.** From off, start two `box run`s at once. `boxwake.log` shows one
   `runtime ready` line.
6. **Pull, then teardown.** `box pull` the first job's files. Five minutes after the last job
   ends its box is gone (`incus list laptop:`).
7. **Idle shutdown.** About two minutes after the last box is gone, `boxwake.log` says
   `shut the runtime down after it idled` and `wsl -l --running` no longer lists the distro.
   Time from the last job's end.
8. **A run during the shutdown.** Start a `box run` as the log line of step 7 appears. It says
   the host began shutting down, wakes it and runs.
9. **The owner's distro is left alone.** Start the distro by hand (`wsl -d agents-overflow`),
   leave it idle for ten minutes: it is still running, and `boxwake.log` has no shutdown line.
   Stop it by hand.
10. **The PC is unchanged.** A `box run` that fits on the PC goes there, and the laptop's distro
    stays off.
11. **A busy machine takes nothing.** With less than 7 GiB of memory free (open what it takes),
    a medium `box run` that would overflow says `asleep, and its machine is in use: ...`, and
    the distro stays off. `curl -X POST -H "X-Agent-Box-Wake: 1" <wake>/v1/start?size=large`
    from an owner's device answers 409 with the reason.
12. **Caps from what was free.** After a wake, `boxwake.log` has
    `boxes capped at N CPUs (limits.cpu) and MGiB for this start`, and
    `incus project get laptop:agents limits.memory` agrees: free memory at the start less 3 GiB,
    and no more than 3/4 of the distro's `MemTotal`.
13. **What the runtime takes, and gives back.** Read Windows's free memory with the distro off,
    with it up and no box, with a box running a build, and two minutes after the idle shutdown;
    once with Docker Desktop running and once without. The second reading less the first is
    `RuntimeMemory` in `internal/wake/room.go` (an estimated 1 GiB until this is measured); the
    last says what comes back without `autoMemoryReclaim`.
14. **Ports on Windows's loopback.** With the distro up, `curl http://127.0.0.1:7766/api/state`
    and `curl -k https://127.0.0.1:8443` from Windows: note whether WSL forwards them
    (`docs/overflow.md`, Setting one up).

After: the same three readings as before. What stays is the distro (off), the task, the serve
entry and `boxwake.json`; `docs/overflow.md` has the commands that remove them.

## Live checks for pushes, the hook, the queue, the dashboard and deploys

Added 2026-11-25. All passed that day against main `e823842`, except where a check says otherwise.
Dashboard, Pushed result, Hook (join and the fake job), Queue and Paused mid-run passed again
against main `0d574a0` (2026-11-25, 07:15-07:25 UTC), and so did the smoke test above except My
PC, memory reclaim and the GPU box. On `0d574a0` the paused job's tail has each line once, and a
`box_run` from a Codex session in T3 reports `push: true` with a notice that the push lasts as long
as box's MCP server, then gets its end pushed.
Shell steps are Git Bash on the laptop. Agent steps are tool calls from a Claude Code session in
T3, so that `T3CODE_THREAD_ID` is set. Set `U=https://agent-box.<tailnet>.ts.net`, and set `BOX` to the built
`box.exe` (outside `%TEMP%`).

The two mode switches below freeze every box while the PC is in My PC. Check first that nothing
runs, then put the PC back in Full:

```sh
curl -s "$U/api/state" | python -c "import json,sys; print([(j['box'], j['state']) for j in json.load(sys.stdin)['jobs'] if j['state'] in ('running','paused','queued')])"   # []
mode() { curl -s -o /dev/null -w "%{http_code}\n" -X POST -H 'X-Agent-Box: 1' -H 'Content-Type: application/json' -d "{\"mode\":\"$1\"}" "$U/api/mode"; }   # 202
now() { curl -s "$U/api/state" | python -c "import json,sys; print(json.load(sys.stdin)['machines'][0]['mode'])"; }
```

### Dashboard

```sh
curl -s -o /dev/null -w "%{http_code}\n" "$U/"                       # 200
curl -s -o /dev/null -w "%{http_code}\n" "$U/api/state"              # 200
mode full; now                                                        # 202, then full within ~10s
curl -s "$U/api/history?range=day" | python -c "import json,sys; b=json.load(sys.stdin)['buckets'][-1]; print(sum(b['jobs']['byResult'].values()), b['queued'])"
```

The last line prints this hour's job count and
`{'jobs', 'started', 'medianWaitSeconds', 'p90WaitSeconds'}`. Both grow after the next two checks. The page shows the same numbers under History.

### Pushed result

Agent: `box_run` with `dir`, command `sleep 40; echo push-smoke-ok`, `new: true`, `size: small`
and a reason. It returns `state: running`, `push: true`. End the turn. A new turn arrives within
seconds of the job ending: `box: job <id> ended, exit 0, after ...`, with `push-smoke-ok` in the
tail. `%LOCALAPPDATA%\agent-box\jobs\<id>.notified` reads `watcher`. If the agent is mid-turn,
the watcher holds the push until the turn ends, unless the hook below tells it first (`.notified`
then reads `hook`) or the agent reads it with `box_job`.

This is the push alone, so the session must not background calls: `CLAUDE_AUTO_BACKGROUND_TASKS=0`
in its settings' `env`, or Codex.

### Held run

Passed 2026-12-22 with Claude Code 2.1.355. A Claude Code session, driven as T3 drives it
(`claude -p --input-format stream-json --output-format stream-json`, stdin kept open), with
`--settings` holding `CLAUDE_AUTO_BACKGROUND_TASKS=1` and `CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS=10000`
in `env`, and `--mcp-config` naming the built `box.exe`. Give that server its own `LOCALAPPDATA`,
or the installed box's hook tells the result first. The agent calls `box_run` with a command of
about 40 seconds:

- It ends its turn once the call moves to the background: a new turn brings the result.
- It keeps making short calls instead: the result comes between two of them.
- The session closes while the job runs: the watcher outlives it and pushes into
  `T3CODE_THREAD_ID`'s thread, up to 90 seconds late if the server was killed. Start this one
  outside an agent's shell (`Invoke-CimMethod Win32_Process Create`): that shell's job object
  takes the watcher along when the session goes, as a session inside T3 does. Close it only once
  the job has started: closing during the box's setup cancels the call, and no job runs.

### Hook

`box join` in a scratch home adds the hook, and `--leave` removes it. Run join only from a built
binary outside `%TEMP%`. The fake `claude` keeps the real Claude config out of it:

```sh
H="$LOCALAPPDATA/Temp/box-join-smoke"; mkdir -p "$H/bin" "$H/.claude" "$H/.gemini/config"; printf '@exit /b 0\r\n' > "$H/bin/claude.cmd"
J() { env -u CLAUDE_CONFIG_DIR -u CODEX_HOME -u GEMINI_HOME -u T3CODE_HOME -u T3CODE_THREAD_ID -u CLAUDE_CODE_SESSION_ID HOME="$H" USERPROFILE="$(cygpath -w "$H")" PATH="$H/bin:/usr/bin:/c/Windows/System32" "$BOX" join "$@"; }
J; J; cat "$H/.claude/settings.json"; cat "$H/.gemini/config/mcp_config.json"   # "added the hook", then "hook already in"; one PostToolUse entry, the two background settings in env, and one Antigravity box entry
J --leave; cat "$H/.claude/settings.json"; cat "$H/.gemini/config/mcp_config.json"; rm -r "$H"   # "removed the hook" and "removed MCP server box"; both files are {}
```

The hook itself, with a fake ended job for a made-up thread:

```sh
D="$LOCALAPPDATA/agent-box/jobs"; T=smoke-hook-$RANDOM; J=widget.20261125-000000-$T
printf '{"job":"%s","thread":"%s","reason":"Hook smoke test.","command":"true","worktree":"C:\\\\tmp"}' "$J" "$T" > "$D/$J.json"
printf '{"code":0,"tookSeconds":5,"tail":"hook-smoke-ok"}' > "$D/$J.ended"
echo '{"session_id":"s"}' | T3CODE_THREAD_ID=$T "$BOX" hook   # {"hookSpecificOutput":{"additionalContext":"box: job ... ended, exit 0 ... hook-smoke-ok ...","hookEventName":"PostToolUse"}}
echo '{"session_id":"s"}' | T3CODE_THREAD_ID=$T "$BOX" hook   # nothing: told once
cat "$D/$J.notified"                                                                 # hook
rm -f "${D:?}/${J:?}".json "${D:?}/${J:?}".ended "${D:?}/${J:?}".notified
```

Not yet run end to end (2026-11-25): a push landing mid-turn as `PostToolUse ... hook additional
context: box: job ...` in a session whose real settings hold the hook. That waits on running `box
join` against the real configs.

### Queue

```sh
mode mypc; now   # 202, then mypc within ~10s
```

Agent: `box_run`, command `echo queue-smoke-ok`, `new: true`, `size: small`. It returns
`state: queued`, `position: 1`, `why: mypc`.

```sh
curl -s "$U/api/queue/<job>" | python -c "import json,sys; j=json.load(sys.stdin); print(j['state'], j['position'], j['why'])"   # queued 1 mypc
mode full; now   # 202, full
```

The job starts within about 10s, and its end is pushed as above. History's `queued` for the hour
counts it, with its wait (`started: 1`, `medianWaitSeconds` about 11 on 2026-11-25; with one wait,
`p90WaitSeconds` is the same).

### Paused mid-run push

Run by lime-sieve on 2026-11-25. Agent: `box_run`, command `echo pause-smoke-start; sleep 150; echo
pause-smoke-finished`, `new: true`, `size: small`. It returns `state: running`. Then:

```sh
mode mypc; now   # mypc within ~6s; <job>.paused appears in the state folder ~11s after the request
```

At the agent's next turn: `box: job <id> paused: the PC's owner took the PC back. It resumes if
they switch back within 15 minutes ..., else it is lost; its end is pushed either way. If box_job
still says paused ...`.

```sh
mode full; now   # full within ~5s
```

About 2 minutes later: `box: job <id> ended, exit 0, after 2m58s`, with `pause-smoke-start` and
`pause-smoke-finished` in the tail. Before #47, `pause-smoke-start` showed twice there; the log
itself, `box job <id> --offset 0`, has it once.

### Android unit tests

From a pi-vi worktree. `gradlew` is mode 644 there, and these `-x` tasks stage APK payloads that
need private release downloads. Agent: `box_run`, `new: true`, `size: medium`, command:

```
cd android/app && bash ./gradlew :vi:testDebugUnitTest --tests 'com.heyvi.vi.assets.SingleFlightTest' --rerun --no-daemon -q -x fetchNodeRuntime -x copyNodeLibs -x stageClaudeRuntime -x copyGoogleBinLibs -x prunePayloadStaleOutputs -x buildPayload && echo ANDROID-SMOKE-OK
```

It exits 0 and prints `ANDROID-SMOKE-OK`. That took under 30s with the SDK and Gradle caches warm
in `/cache`. One SDK XML version warning is expected. `| tail` would hide Gradle's exit code.

### deploy-boxd.sh

```sh
bash provision/deploy-boxd.sh user@pc-host   # builds boxd on a box (#80)
curl -s -o /dev/null -w "%{http_code}\n" "$U/api/state"   # 200
```

It prints `checksums OK`, `kept the running boxd as boxd.old`, `boxd <sha> is active and
answering`, then `deployed boxd <commit>`, and exits 0 in about 25s. boxd is down for about 8s.
On 2026-11-25 these also passed, run by hand in the distro: a checksum mismatch, which changes
nothing, and a fake boxd that exits at once, which rolls back to `boxd.old`, active again.
