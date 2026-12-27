# Cloud overflow and the fleet manager

agent-box runs on machines you own first. Three optional components sit beside them:

- **Modal cloud runner** (`kind: "modal"` in `hosts.json`): metered overflow compute when every
  owned host is busy, asleep, or in My PC. Runs `box run` jobs on [Modal](https://modal.com) via
  [`runner-v1`](runner-protocol.md).
- **Daytona sandboxes** (`kind: "daytona"`): the same overflow on [Daytona](https://daytona.com),
  with an API key and nothing to deploy ([below](#box-setup-daytona)).
- **Fleet manager** (also called the fleet controller): holds each host's last dashboard state, the
  global cloud-launch pause, the fleet tier list, host on/off switches, cloud hosts' limits, and host notes over
  [`controller-v1`](controller-protocol.md). Runs in one of two places:
  - **Cloudflare Workers** (`box setup cloudflare`): serves the dashboard from anywhere behind
    Cloudflare Access ([dashboard-cloud.md](dashboard-cloud.md)), never sleeps, and costs $0 on the
    free tier. Usually the best choice.
  - **An owned host's `boxd`** (`box setup manager`, #357): serves the manager on your tailnet with
    no Cloudflare dependency, but goes down whenever that host sleeps or turns off and only answers
    on the tailnet ([below](#a-host-as-the-fleet-manager)).

None of them is required. `box setup modal`, `box setup daytona`, `box setup cloudflare`, and
`box setup manager` all support `--dry-run` to preview every step and config diff without making network calls or
writing files.

## What it costs

The aim is $0 a month. Prices and plan limits are as of 2026-11-27 (Daytona's: 2026-12-24); check
the providers' pages before relying on them.

| | Free part | What needs a card |
| --- | --- | --- |
| Modal runner | Modal's Starter plan includes $30 of compute credit a month. box caps the runner at $25 a month by default, and it keeps no warm containers (`min_containers=0`), so an idle runner costs nothing; its endpoint bills while it answers and for about a minute after. | Spending past the monthly credit. Set a hard limit in Modal too (below). |
| Daytona sandboxes | A new account comes with free credit. After it, a medium sandbox is about $0.27 an hour, billed by the second, and box's image (1.5 GiB) about $0.12 a month. Repos' commits cost about $0.08 per GiB a month. box caps it at $25 a month by default, and nothing runs between jobs. | Spending past the free credit. Set a hard limit in Daytona too ([below](#box-setup-daytona)). |
| Fleet controller | Workers Free: 100,000 requests a day and SQLite Durable Objects, and R2 up to 10 GB for [files cloud runs keep](#files-cloud-runs-keep). A host sends about 2,000 to 3,000 requests a day, so a handful of hosts fit. | Turning R2 on asks for a payment method, and past 10 GB it is $0.015 a GB a month. The rest needs none: past the daily limit Cloudflare refuses requests until the next day; it doesn't bill. |

Modal bills two ways, chosen by the host's `mode`:

- **`function`** (default): Modal Functions at the 1x rate. The container is gone after a run, so
  `box pull` gets only what the run named with `--keep`.
- **`sandbox`**: Modal Sandboxes, about 3x the CPU and memory rate (GPU is the same), which keep
  the job's files for `keepSec` seconds so `box pull` gets any of them.

Each cloud run prints a cost line, and `box status` shows the month's spend against the cap.

## Budget guardrails

With a [fleet manager](#choosing-a-manager), a cloud host's month of spend and its running jobs are
kept there, one count for all your computers and every kind of host ([below](#one-count-for-every-computer), #874).
Without one, the runner's own count holds.

Several limits stack, so one mistake doesn't become a bill. These are the Modal runner's; Daytona
has the same settings, and [its section](#box-setup-daytona) says what differs:

- **`capUSD`** (default 25): the runner's monthly cap. Once spent plus running cost reaches it,
  the runner answers `402 budget` and `box run` moves on to your other hosts (exit 75 if none can
  take the run). `box status` shows "cap reached". Jobs already running then go on, so
  the total can pass the cap: by about $2 at most for four busy large jobs of an hour, or $6 in
  sandbox mode. Spent is the runner's own estimate at Modal's
  list rates (`provision/modal/rates.py`), meant to err high (#362). It counts:
  - each job's container, from its boot (30 s allowed) and, for a Function, through its 60 s
    scaledown after the job;
  - for a sandbox job, its supervisor Function, from a minute before the job through its
    scaledown;
  - the runner's web endpoint, for as long as its container is up, plus its boot and two
    minutes ahead.

  Modal bills CPU and memory at the higher of what a container reserves and what it uses, so
  the runner gives every container limits (`(request, limit)` pairs). A job may use its size's CPUs,
  the same number as on your own hosts (#782), and twice its memory; past that memory it is killed.
  A Function job reserves an eighth of its CPUs and a quarter of its memory, so a job that waits on
  one test or the network costs far less than a busy one (#770). The CPU and memory above the
  reservation depend on Modal's machine having them to spare; measured on 2026-12-25, busy medium
  jobs got 3.8 to 3.9 of 4 CPUs and large ones 7.3 to 7.5 of 8, in runs of a few seconds. The runner reads the
  container's CPU and memory about twice a second, and the estimate counts the higher of that and
  the reservation, or the limits for any seconds it couldn't measure. The container can't see all
  the CPU it is billed for, so what it reads is raised by half: Modal billed three busy jobs for
  1.23 to 1.51 times their reading (2026-12-24). The boot and the 60 s scaledown count as idle. A
  sandbox and the runner's own containers aren't measured: their CPU is held to what they reserve,
  and the estimate counts their memory limit. Modal's own bill can still differ, since it adds
  things box doesn't see. `modal billing report --show-resources` gives the bill itself, but only in whole
  hours or days, so it can check the estimate and not replace it.
- **`warnAt`** (default 0.75): the fraction of the cap at which `box status` shows "warning".
- **`maxConcurrent`** (default 4): most runs at once; more get `409 busy` and go elsewhere.
- **`maxTimeoutSec`** (default 3600): the longest run allowed, and the limit of a run
  that sets none. `box` sends a run with a longer `--timeout` to another host or its queue; one
  pinned to this host alone with `--host` is refused.
- **It shares the fleet's queue** ([queue.md](queue.md#the-fleets-queue)): a run waits there while
  `maxConcurrent` runs are going, also one pinned to this host.
- **`priority: -2`**: `box setup modal` adds the runner below owned hosts (priority 0) and an
  overflow host's default (-1), so cloud runs happen only when no owned host can start them. An
  entry an older `box setup modal` wrote at `-1` ties with an overflow host, which wins the tie.
- **`box cloud pause | resume | stop [--host modal]`**: pause turns new runs away at once,
  resume undoes it, stop pauses and cancels every running job.
- **A hard limit in Modal itself.** It's the backstop box can't bypass, and it holds even if
  box's estimate is short. A workspace Owner or Manager sets it on Modal's Usage & Billing page
  ([Modal's budgets guide](https://modal.com/docs/guide/budgets)):
  - a **workspace spend limit** caps what you pay after credits: at that limit, Modal stops
    workloads that would cost more out of pocket. Set one at what you are willing to pay
    past the free credit. Without a custom one, Modal uses the cycle's usage limit minus credits.
  - a **workspace budget**, shown as the usage limit, caps all usage in the billing cycle,
    counted before credits. Modal calls it the workspace's hard outer cap.

`box setup modal` sets `capUSD`, `maxConcurrent`, `maxTimeoutSec`, `keepSec` and `mode` through
the runner's `PUT /v1/config`. Running it again changes only the settings you give flags for, so
a rerun for a new token or newer runner code keeps your cap.

## `box setup modal`

You need the `modal` CLI signed in (`pip install modal`, then `modal setup`) and a proxy-auth
token for the runner's endpoint (`modal workspace proxy-tokens create`, or the Modal dashboard:
Settings, Proxy Auth Tokens). The token's ID and secret become the `Modal-Key` and `Modal-Secret`
headers on every request.

Modal can create the token with no access to any environment (seen 2026-12-22), and then refuses it
with a 401. Allow it in the one the runner is deployed to, usually `main`:

```sh
modal workspace proxy-tokens allow <wk-id> main
```

Save the token to a file, one value per line (ID, then secret), or as
`{"headers":{"Modal-Key":"…","Modal-Secret":"…"}}`, and pass the file. box never takes a secret
as a flag value, which would leave it in shell history and process lists:

```sh
box setup modal --dry-run --token-in modal-token.txt   # see the plan first
box setup modal --token-in modal-token.txt             # or --token-in - to read stdin
```

Flags: `--name modal`, `--cap 25`, `--max-concurrent 4`, `--max-timeout 1h`,
`--mode function|sandbox`, `--keep 5m` (how long a sandbox stays after its job so `box pull`
can copy from it, billed at the sandbox rate; the runner's `keepSec`), and `--endpoint URL` when
`modal deploy` doesn't print the URL.

A Modal workspace has one runner, so a second `--name` for it is refused before anything is
deployed. To add a runner in another workspace, first switch the `modal` CLI to that workspace
(`modal profile activate <workspace>`), then give its URL too:
`--name <other> --endpoint https://<workspace>--agent-box-runner-web-app.modal.run`. If the deploy
prints another URL, setup stops there and writes nothing.

What it does:

1. Explains the costs above and checks `modal --version`.
2. Reads the token, then writes the runner's source (embedded in `box`, so no checkout is
   needed) to a temporary directory and runs `modal deploy` on it. The directory is removed
   afterwards.
3. Writes the token to `<config>/agent-box/<name>-token.json`, readable only by you (0600).
   `<config>` is `%APPDATA%` on Windows, `~/Library/Application Support` on macOS and
   `~/.config` on Linux.
4. Applies the budget with `PUT /v1/config`: every setting the first time, only the flags given
   when `hosts.json` already has the host. It prints what the runner then has.
5. Adds the host to `hosts.json`, keeping every existing host and field. Without a
   `hosts.json`, box used only the default host (`BOX_REMOTE`, `pc`), so that host goes in first.
   Re-running updates the entry's endpoint, token file and mode and keeps its priority.
6. With a fleet manager, writes the host's first notes (#500), as by `box setup`, if it has
   none: that each run costs money against its cap and when box sends runs there, and an
   `availability` spec. Its cap, mode and GPU aren't copied there, since `box status` shows them
   and a copy would go stale. Notes it already has are kept, so a re-run never overwrites the
   owner's. Without a manager it writes none; if writing fails, setup says so and goes on.
7. Reminds you to set a hard limit in Modal too: a workspace spend limit (Budget guardrails,
   above).

Then `box status` lists the runner, and `box run` sends work there when owned hosts can't take
it.

The Connections page in `box app` runs the same command from a form, with the token pasted into two
password fields that go to `box setup` on stdin (docs/ui.md, Connections).

### Changing or removing it

```sh
box hosts set modal --cap 40 --mode sandbox --keep 10m   # PUT /v1/config, then hosts.json's mode
box hosts set modal --priority 1 --paused=true            # hosts.json, and the runner's pause
box hosts remove modal                                    # out of hosts.json, its token file deleted
```

`box hosts set` changes only the flags given. It checks the `hosts.json` change first, then the
runner takes its limits and pause, and only then is `hosts.json` written, so a value either refuses
leaves `hosts.json` as it was. `--priority` works on any host, and with a fleet
manager it goes to the manager's tier list instead ([box.md](box.md), #539), after the other
changes are written. `--off` goes to the manager too (#567), last, so if the manager refuses it the
other changes stand. `box hosts remove` leaves
the runner deployed in your Modal workspace, where it costs nothing idle, and prints
`modal app stop agent-box-runner`, which deletes it. Both show the `hosts.json` diff they wrote,
and a change that would make `hosts.json` fail to parse is refused before it is written.

### Repo history on the Volume

The runner keeps each repo's commits on its Volume, `agent-box-jobs`, so a run uploads only what is
new since an earlier one (#876). The first run of a repo still uploads all of it, as every run does on
a runner deployed before this was added (2026-12); `box setup modal` deploys it again. Uncommitted
changes aren't added, and a function or sandbox job can't read the Volume.

`modal volume rm -r agent-box-jobs _history` deletes the commits of every repo; the next run of each
uploads all of it again. A job adding commits at that moment may leave a broken history, and that
repo's runs then upload everything until it is deleted again, so it is best done with no jobs running.

### One count for every computer

The manager keeps each cloud host's month (#874, 2026-12-26): what ended jobs cost, what running ones
have cost so far, and how many run. The dashboard, `box status` and the cap all use it.

- **Before a job starts, the manager checks the cap and jobs at once and counts the job, in one step.**
  So two computers can't both take the last place. A job counts at its size's price a second, up to its
  time limit and the time its sandbox can stay after that, until the runner says what it cost.
- **A job whose computer goes away still counts**, up to that limit. If the computer comes back, what it
  counted takes the estimate's place.
- **When the manager doesn't answer, no run starts on a cloud host**, since the money can't be checked.
  Your own hosts take runs as before, and jobs already running go on.
- **What was spent before the manager kept count moves over by itself.** The runner, or each computer
  where `box` is the runner, reports its whole month every time, and the manager keeps the last figure
  from each, so nothing is added twice. A correction only the runner has moves over with it.
- **A Modal runner still checks its own cap, jobs at once and pause.** It is a second guard, and it needs no
  new deploy for this. For Daytona, `box` leaves the first two to the manager and keeps the pause.
- **When unsure, it counts more.** An older `box` doesn't say what its jobs cost, so they count at the
  dearest size's price ($1.50 an hour, $2.50 with a GPU) until its computer has a newer one or the
  runner reports. If `box` misses telling the manager that a job's cost is in the total, the job counts
  twice until a report finds nothing running there.
- **An older `box` doesn't report its Daytona spend.** What that computer spent earlier in the month is
  missing until it has updated and next looks at the host.
- **Where you set no limit on the dashboard**, the runner's own holds; for Daytona, that of the computer
  that reported last.

A Modal job's cost reaches the runner's total a moment after the job ends, so the figure can be
low for a few seconds. Each start has the runner's total read again first.

An older manager keeps no count: the runner's, or each computer's, then holds as before. A manager on
Cloudflare counts once its Worker is deployed again.

### Changing the limits on the dashboard

A cloud host's page has a **Spend and limits** section (#564): the monthly cap, jobs at once, the
longest run and how long a sandbox is kept. It works in any browser when there is a fleet manager, which keeps
the limits; the runner's token never leaves the laptop, so `box` gives them to the runner before it
next sends a run there, and the page says so until then. In `box app` the runner gets them right after they are saved. A runner
that refuses them gets no runs until they change, and the page shows why. Jobs already running
keep the limits they started with.

**Queue wait** there is the fleet manager's own, which no runner gets: how long a run waits for another
host before it may go to this one (#886, [queue.md](queue.md#the-fleets-queue)). An overflow PC's page has it too.

The month's spend is box's estimate, so it can be corrected there too (#838): type the total from the
provider's own page, before any free credit, or run `box hosts set modal --spent 18.20`. The cap and
its warning count from it, and later jobs add to it. It lasts for that month. It
is most exact with no job running: a provider's page may lag, and the dashboard compares the total
with the total it shows, which `--spent` asks for afresh. With a manager it corrects the one total for
all your computers. A correction saved with an older manager, while each
computer had its own count, may need making again.

From then on the manager's limits win: `box hosts set` and `box setup` change them there too, and
refuse on a laptop without `controller-host-token`, or while the manager doesn't answer. With no
manager, only `box app` can save. Removing a host leaves its limits on the manager, so one set up
again under the same name gets them back.
The manager, the hosts' `boxd` and `box` all have to be from 2026-12-26 or later: an older `box`
ignores limits set on the page. A Modal runner deployed before then doesn't report how long it keeps
a sandbox, nor takes a corrected spend, so those fields show after `box setup modal` deploys it again.

## `box setup daytona`

You need an API key from [Daytona's dashboard](https://app.daytona.com/dashboard/keys) that can read
and write sandboxes, images and volumes, and delete the first two. Without volumes everything works, but
[every run uploads the whole repo](#repo-history-on-a-daytona-volume). box uses Daytona's v2 API; keys from the older
app.daytona.io don't work with it (seen 2026-12-24). Save the key to a file, alone on one line:

```sh
box setup daytona --dry-run --token-in daytona-key.txt   # see the plan first
box setup daytona --token-in daytona-key.txt             # or --token-in - to read stdin
```

Setup checks the key, saves the limits, has Daytona build box's image (about a minute, the first time
only), writes the key to `<config>/agent-box/<name>-token.json` (0600) and adds the host to
`hosts.json` at priority -2. The flags are Modal's `--name`, `--cap`, `--max-concurrent`,
`--max-timeout` and `--keep`, with the same defaults, and a rerun likewise changes only what it is
given flags for. `box hosts set`, `box hosts remove`, `box cloud pause|resume|stop` and the Connections
page work as they do for Modal.

Daytona has nowhere to host a runner of ours, so `box` itself is the runner
([runner-protocol.md](runner-protocol.md#a-runner-inside-box)). What follows from that:

- **The job list and `box cloud pause` belong to one computer.** With a fleet manager the spend, the cap and
  jobs at once are [shared by all of them](#one-count-for-every-computer); without one, each computer has its
  own, so together two can spend both caps. The budget in Daytona covers them all.
- **`box cloud stop` reaches further**: it cancels this computer's jobs and deletes every other sandbox
  box started on the account, including other computers' and ones kept for `box pull`.
- **A job outlives the `box` that started it.** Its result is read by the next `box` command that asks
  about it, on the same computer. If none does, the sandbox is billed until the job's time limit and
  about 35 minutes more (5 and `--keep`, if `--keep` is over 30 minutes), then deleted with the result
  unread, and the job shows as `lost`.
- **`box pull` works** while the sandbox is kept (`--keep`, 5 minutes by default), and that time is
  billed.

Each job gets a new sandbox with its size's CPUs, memory and disk: mini, small, medium or large. There
is no GPU and no `/cache`. A run took 12 to 18 seconds from command to result once Daytona had used
the image, and 40 to 60 while it hadn't (2026-12-24). The job's worktree, uncommitted changes included,
goes to Daytona's computers.

The spend is box's estimate at Daytona's list prices. box asks for its cheapest region, `earth`, which is
any of them, whatever the account's default is: a narrower one costs 1.15 to 2 times as much. **The hard limit is Daytona's own**: a monthly
budget on the key's project, in its dashboard. An empty wallet also stops new sandboxes while automatic
top-up is off.

`box hosts remove daytona` deletes the token file. Box's image, the volume and the API key stay in the
Daytona account until you delete them there. A box release that changes the toolchain builds a new image and
leaves the old one, which is safe to delete.

### Repo history on a Daytona volume

Each repo's commits stay on a volume in the Daytona account, `agent-box-history`, so a run uploads only
what is new since an earlier one, as [on Modal](#repo-history-on-the-volume). A job's sandbox gets only its
own repo's folder, and loses it before the command starts. Uncommitted changes aren't added.

Each computer goes by what its own last job of the repo saw there, so its first run of a repo uploads
everything even when another computer's jobs have added it. Deleting the volume is safe: the next run of
each repo is turned away once, to another host or the queue, and the one after uploads everything again.
If a repo's runs keep alternating between those two, its history there is damaged, and deleting the volume
mends it. Daytona refuses that while a sandbox has it mounted.

## `box setup cloudflare`

You need `wrangler` signed in to Cloudflare (`wrangler login`). Without `wrangler` installed, box
uses `npx --yes wrangler@4.135.0`, the version `controller/package.json` pins.

```sh
box setup cloudflare --dry-run
box setup cloudflare
box setup cloudflare --redeploy   # later: new controller code, same tokens
```

What it does:

1. Explains the costs above and checks `wrangler whoami`.
2. Writes the worker's source and the dashboard's page (both embedded in `box`) to a temporary
   directory, laid out as in this repository, and runs `wrangler deploy --keep-vars` there
   (vars such as `ACCESS_TEAM` set in Cloudflare's dashboard stay).
3. Before that deploy, makes the R2 bucket `agent-box-kept` if it isn't there. An account without R2
   gets the Worker without the bucket, and box says so.
4. Makes two tokens of 32 random bytes each, `HOST_TOKEN` (hosts write state) and
   `CLIENT_TOKEN` (clients read it), and stores each with `wrangler secret put`, passing the
   token on stdin, never as an argument.
5. Writes `controller-client-token` and `controller-host-token` (0600) and `controller.json`
   (`url` and `token_file`, other keys kept) in `<config>/agent-box/`. Tokens are never printed.
6. Prints the `boxd.json` snippet for each host.

The dashboard at the controller's URL answers only once Cloudflare Access is in front of it and
`ACCESS_TEAM`, `ACCESS_AUD` and `OWNERS` are set ([controller/README.md](../controller/README.md#deploy));
until then `/api/*` answers `503 not_configured`, and `/v1/*` works as before.

On each host (for the PC, inside its `agents` distro):

1. Copy `controller-host-token` to `/etc/agent-box/controller-host-token`, readable only by
   boxd's user (`chmod 600`).
2. Add the printed `"controller"` block to `/etc/agent-box/boxd.json`. Its `id` should be the
   host's name in `hosts.json` (`pc` without one); otherwise set `"controller_id"` on that host
   entry. Restart boxd.

From then on, when a host doesn't answer, `box status` shows its last state from the controller,
and makes no controller requests while every host answers. Running `box setup cloudflare` again
makes new tokens, so the host token has to be copied again. To update the Worker to the code in
this `box` (new routes such as host notes, #478), run `box setup cloudflare --redeploy`: it makes the
bucket if it's missing and runs that deploy, which keeps the Worker's secrets and vars, so hosts, `controller.json` and the
dashboard keep working. It refuses when `controller.json` names no `workers.dev` URL, and stops
with an error when the deploy lands on a different URL, since that Worker has no tokens.

## Files cloud runs keep

A cloud job's machine is gone soon after the job, so what it names with `--keep` goes to an R2 bucket
in the Cloudflare account that runs the fleet controller, whichever cloud host ran it (#855, Tyler
2026-12-26). Files kept on your own hosts stay on them.

- **How.** Before the job starts, box asks the controller for an address that takes one upload, for
  that job only. The job gets that address and no token. When its command ends, whatever its exit code,
  it packs the paths and uploads them, up to 64 MiB compressed. The log says what was kept and until
  when, or why nothing was. `box pull` then gets them from the controller.
- **How long.** 48 hours, or what the run or `hosts.json` asked for, up to 7 days
  ([box.md](box.md#environment-timeouts-cancel-and-pull)). The Worker deletes expired files hourly.
- **What it needs.** The Cloudflare controller with its bucket. With a manager on one of your hosts, an
  account without R2, or a controller deployed before 2026-12-27 (`box setup cloudflare --redeploy`
  updates it), a run with `--keep` goes only to your own hosts.
- **What it costs.** R2 is free up to 10 GB stored, then $0.015 a GB a month, and downloads are free
  (2026-12-26). At 48 hours, 10 GB is about 75 full archives of 64 MiB a day. The packing and upload
  run on the cloud machine, so they add seconds to the job's bill, and up to 4 minutes when the upload
  is slow.
- **What isn't kept.** A job that is cancelled, or that the runner ends at its own longest run, has no
  time to upload. One that ends at its `--timeout` does, unless that is within 4 minutes of the
  runner's longest. A full `box setup cloudflare` makes new tokens, so jobs running at that moment
  can't upload; `--redeploy` keeps the tokens.
- **Where they sit.** On Cloudflare's servers, readable with the client token. They can hold code or
  whatever the job wrote.

## Choosing a manager

The fleet manager stores seven pieces of shared state: each host's last status, the global
cloud-launch pause, the tier list, host on/off switches, cloud hosts' limits, host notes, and the
fleet's queue. While it is unreachable:

- **Cloud launches stop.** `box` fails closed when it cannot confirm cloud launches are unpaused (#308).
- **Runs with `--keep` don't go to cloud hosts**, and files cloud jobs kept can't be pulled.
- **The fleet's queue stands still.** Runs in it keep their places. New runs go straight to a host,
  or wait in a PC's own queue ([queue.md](queue.md)).
- **Offline host status** is unavailable in `box status`.
- **Host notes** cannot be edited or refreshed (cached copies show with their age).
- **Cloud hosts' limits** can't be changed.
- **Tier list and host on/off** fall back to the last cached copy.
- **Off-tailnet dashboard** (Cloudflare only) is unavailable.

Jobs already running continue unaffected. Because availability matters most, prefer managers in this order:

1. **Cloudflare** (`box setup cloudflare`). It never sleeps, costs $0 on the free tier, and
   serves the dashboard from anywhere. Fleet state then sits on Cloudflare's servers, behind
   Cloudflare Access.
2. **An always-on machine at home**: a home server, a NAS, a Mac mini, a Linux box set up with
   `provision/setup-host.sh`. For a fleet that lives on one tailnet it is as good as Cloudflare,
   and nothing leaves the tailnet. Modal and a guest's machine outside the tailnet can't reach it.
3. **The PC.** It works while the PC is on. It is down when the PC is off, asleep or restarting,
   in any mode.
4. **Not a laptop, and not an overflow host.** A laptop sleeps when its lid closes. An overflow
   host's runtime is off until a run wakes it, so as a manager it would be down most of the day.

The Connections page in `box app` offers the same choice while there is no manager: Cloudflare, or
one of the hosts in `hosts.json`, each with what the command would say of it ([ui.md](ui.md), #530).

`box setup manager` says what the host it is pointed at is before it writes anything, and warns
when that is a machine that sleeps:

- an overflow host: one `hosts.json` lists as such (by its `dashboard_url` or its waker's
  address), which holds while the host is off, or one whose boxd says so;
- a Windows PC whose tray has reported in;
- the machine the command itself runs on, by its hostname.

It asks the host's boxd once (`GET /api/state`), and `--dry-run` asks nothing. A host that
doesn't answer, or a boxd too old to say whether a tray can run there (v0.2.0), gets a plain
reminder and no verdict. Setup goes on after a warning: the choice is the owner's.

## A host as the fleet manager

A host's boxd can serve the controller in place of the Worker (#357). Hosts and box use it
exactly as they use the Worker: only the URL differs. [Choose a host that's always on](#choosing-a-manager).

On the laptop:

```sh
box setup manager --dry-run --url https://<pc>.<tailnet>.ts.net   # see the plan first
box setup manager --url https://<pc>.<tailnet>.ts.net
```

It makes `controller-host-token` and `controller-client-token` (0600) in `<config>/agent-box/`, or
keeps the pair `controller.json`'s `token_file` already names, points `controller.json` at the URL
(other keys kept), and prints the blocks below. box can't
write the PC's files, so these steps are by hand, inside the PC's `agents` distro, as root:

1. Copy the token files to `/etc/agent-box/`, under those names, readable only by root
   (`chmod 600`).
2. Add both blocks to `/etc/agent-box/boxd.json`, then `systemctl restart agent-box-boxd`. The
   `controller` block makes this boxd publish to itself over loopback:

   ```json
   "manager": {
     "host_token_file": "/etc/agent-box/controller-host-token",
     "client_token_file": "/etc/agent-box/controller-client-token"
   },
   "controller": {
     "url": "http://127.0.0.1:7766",
     "token_file": "/etc/agent-box/controller-host-token",
     "id": "pc"
   }
   ```

   `curl -s https://<pc>.<tailnet>.ts.net/v1/health` from the laptop then answers
   `{"ok":true,"protocol":1}`.

3. Each other host gets the same `controller` block, but with the manager's tailnet URL
   (`https://<pc>.<tailnet>.ts.net`) and its own `id`, plus a copy of `controller-host-token`.

Until the manager host is set up, box can't read the cloud pause, so cloud launches stop.
Running `box setup manager` again keeps the token files that exist, including ones from
`box setup cloudflare`, so moving from the Worker only changes each host's `url`. Delete them first
to make new ones.

### Moving the manager

A new manager starts empty. Four things the old one held exist nowhere else, so box copies them
(#529, #544, #567): the pause on cloud launches, the tier list, which hosts are off, and the host
notes.

- **To Cloudflare** (`box setup cloudflare` when `controller.json` names another manager): the
  Worker answers as soon as it is deployed, so setup copies them as its last step and says what
  it carried. It makes new tokens, so it can't try again later: if the old manager is down then,
  setup says nothing was carried.
- **To a host** (`box setup manager` with a new `--url`): the new manager doesn't answer until
  its host is set up by hand, so setup writes the old one into `controller.json` as
  `previous_url` and names the next step. Once `/v1/health` answers, `box setup carry` copies
  them and removes the record; `box setup carry --dry-run` reads both managers and writes
  nothing. Leave the old manager running until then. Setup keeps the token files, so the same
  pair opens both; if you deleted them to make new ones, the old manager refuses the new pair
  and only `--forget` goes on.

While `previous_url` stands, cloud launches stop: the pause is about money, and until the carry
the new manager can't say whether one was set. A PC that was turned off takes runs again until the
carry, since the new manager doesn't know yet that it was. If the old manager is gone for good,
`box setup carry --forget` drops the record without copying; pause cloud launches again if they
were paused, set the tier list and any cloud host's limits again, and turn off again any host that was off.

The carry never overwrites. A pause is only ever set, never cleared; a host is only ever turned
off; a cloud host's limits are set only where the new manager has none; a tier list with any host in it on the new manager stays as it is, and so do the notes of a
host that has some there. A new
manager from before the tier list (#537) can't take one: the carry says so and keeps the record,
so update that manager and carry again. An old manager that can't read its own list still has its
pause and notes carried, and the record stays. The protocol stamps each write with the time it
arrives, so carried notes keep who wrote each part and show the day of the carry; a log entry
has its own date put in front of its text when that fits in an entry's 500 characters. A host's
notes have a size cap, and those dates need room: a log already at the cap leaves its oldest
entries behind, and the carry says how many. If a write for a host fails, the carry says so
and stops short of removing the record. When some of that host's notes had already arrived, a
second carry leaves the host alone, since it now has notes on the new manager.

A second move before the carry still carries from the first manager. What was written to the
one in between is not read.

Not carried, and not needed: each host's last state (a host pushes again once its `boxd.json`
names the new manager), each cloud host's spend (the runner, or each computer, reports its month
again the next time it is asked; a job running during the move is added when it ends), the request count, and controls waiting in a Worker's queue
(press them again if a host hadn't taken them).

Each host still learns the new URL by hand, one `controller` block per host, because box can't
write a host's `/etc/agent-box`. The carry ends with the hosts in `hosts.json` that the new
manager hasn't heard from lately: the ones still to change, and any already changed that are off
or asleep. Until a host is changed, the pause button on its dashboard writes to the old manager,
where box no longer looks.

The cloud pause is kept in `/var/lib/agent-box/cloud-pause.json`, host notes (#478) in
`/var/lib/agent-box/notes.json`, the tier list (#537) in `/var/lib/agent-box/priorities.json`,
which hosts are off (#567) in `/var/lib/agent-box/hosts-off.json`, cloud hosts' limits (#564) in
`/var/lib/agent-box/limits.json` and their spend (#874) in `/var/lib/agent-box/spend.json`.

A host-run manager doesn't queue the dashboard's controls, and has no need to: the Worker queues
them because it can't reach a host, and on the tailnet each host's own dashboard and controls
answer directly. It also doesn't serve one page for every host (`/api/*` across hosts). Only
the Worker does that.
