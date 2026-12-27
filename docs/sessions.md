# Cloud sessions: T3 Code threads that run on agent-box

A thread started on **AgentBox** in T3 Code runs on the host instead of the laptop, and goes on
with the laptop shut. T3 Code already runs threads on other machines; this makes agent-box one of
them, with stock T3 Code (#675).

```
box sessions up                     # once, and again to update
box sessions login --token-in -     # paste what claude setup-token prints
box sessions add                    # in a repo: clone it there, and join its Murmur
box sessions pair                   # T3 Code opens and adds AgentBox
```

Then pick AgentBox as the machine for a new thread. `box sessions status` shows what runs, and
`box sessions down` takes it away but keeps the threads, files and logins (`--delete-files` doesn't).
Running `up` again restarts T3 Code and deletes the machines, so it interrupts threads at work.
After a `down`, the new box has a new address: `pair` again.

## Two kinds of box

An agent mostly waits: for the model, or for its user. So what has to stay up is kept small and
apart from what does the work.

| | The sessions box | A machine |
|---|---|---|
| How many | One, `sessions` | One per git checkout, `s-<repo>-<hash>` |
| Holds | T3 Code, Claude Code, MCP servers, hooks, Murmur's daemon, the logins | Nothing of its own |
| Runs | Always, as a [service box](services.md) | From a session's first command until a minute after its last |
| Uses | About 230 MB with no thread at work, 45 MB once that has lasted five minutes | Nothing while stopped, and its room goes to whoever needs it |
| Size | mini (`--size`) | small (`--machine-size`) |

Both mount one Incus volume at `/home/ubuntu` and `/tmp`, so a file has the same path in either.
The agent's Read, Edit and Write work in the sessions box, its commands on the machine. The logins
and T3's data are in a third folder of the volume that only the sessions box mounts.

**How a command gets there.** Agents run commands with `$SHELL`. In the sessions box that is `box`
under the name `bash` (`cmd/box/sessions_shell.go`): it finds the checkout it is in, starts or
makes the machine, and becomes `incus exec … bash` in the same folder. Output, exit codes,
signals and terminals pass through, T3 Code's own terminal included. Nothing in T3 Code or Claude
Code knows. Hooks and MCP servers don't go through `$SHELL`, so they stay with the logins.

**When a machine goes.** A timer in the sessions box looks every 30 s:

- A minute with no command: it stops. An open terminal in T3 Code counts as a command.
- Something left running, such as a dev server started with `&` or a container: 15 minutes.
- Once stopped, a launch or a queued job that is short of room may delete it, as it would an idle
  repo box, since Incus counts a stopped box against the host's caps. After two hours the reaper
  deletes it anyway. The next command makes a new one, and files aren't touched: only what was
  installed outside the home is lost. The queue does this from the boxd released with `box sessions`
  on; an older one leaves a stopped machine its room for the two hours.

**Which machine.** A checkout is the folder with the `.git`; a thread without a project gets one for
its scratch folder. A command run anywhere else, such as in the home itself, runs in the sessions box.

**What stays up is kept light** (#739, measured on the PC on 2026-12-23). Idle, it is T3 Code, at
about 200 MB of its own; the box's system takes 12 MB. T3 Code ends an agent's process two minutes
after its turn, so threads that wait cost nothing, and one at work about 40 MB with its MCP servers
in a short turn, more in a long conversation. So:

- The box is a mini, 1 CPU and 1 GiB. What it reserves is room other boxes can't have, whatever it
  uses. Every thread's agent shares it, and so do commands while the host is full: for more than a
  few threads at work at once, `down`, then `up --size small`.
- After five minutes under 3% of a CPU, the timer pushes the memory of T3 Code and its agents to
  swap, through `memory.reclaim` as the tray does for My PC. T3 Code went from 191 MB in memory to
  7 MB, and to 39 MB with its next request, which takes 0.7 s instead of 0.03 s. An open T3 Code
  window doesn't count as work. It happens once each time they fall idle, since each push writes to
  the disk. Without swap on the host they stay in memory.
- T3 Code's own settings aren't used for this: telemetry, tracing and port scanning off, the other
  agents off and a cap on Node's heap saved about 30 MB together, and a T3 Code that reaches the cap
  crashes with every thread.

**When there is no room** the command runs in the sessions box, which has the same files, and says
so. If memory runs out there it is the first to go, before T3 Code or an agent. Any other failure to
start the machine is an error, exit 75, and nothing runs. Heavy work belongs on `box_run`, a tool
sessions have like any other agent. The `box` command itself doesn't work on a machine, which has no
key to the host.

Measured on the PC on 2026-12-23, while other agents kept it at a load of about 25:

| A command | Takes |
|---|---|
| on a running machine | 0.2 to 0.5 s more than locally |
| that starts a stopped machine | 1.3 s |
| that makes a new machine | 5 s |

## Murmur

`box sessions add` runs `mur join` when the repo has Murmur, so sessions there message the agents
on everyone's laptops and are woken by their messages. Claude Code's own cloud sessions can't: their
GitHub proxy takes pushes to branches only, and Murmur's messages are in `refs/murmur/*`.

## My PC

The tray freezes the sessions box and its machines like every other box, so nothing of a session
runs while the owner games, and T3 Code can't reach AgentBox until they switch back. T3 Code went on
after a freeze of a few seconds, tried on the PC on 2026-12-23; a longer one hasn't been. What
happens to boxes left frozen is in [services.md](services.md#what-happens-to-it).

## Who can do what

- **T3 Code there answers only to the owner's tailnet login** ([ports.md](ports.md)), and then only
  to a paired device.
- **Sessions act as the owner on GitHub.** `up` copies the token `gh` has on the laptop
  (`--no-github` doesn't). Machines get it too, as a file, so `git push` and `gh` work there. After
  signing in again on the laptop, run `up` again: it replaces the login and deletes the machines, which
  come back with it.
- **The sessions box holds a copy of the laptop's Incus key**, to start and stop machines. The key
  is restricted to the boxes' project; a session with it can do what `box` on the laptop can.
  Boxes are kept off the tailnet ([ports.md](ports.md#what-it-must-not-do)), so setup points the
  host's tailnet name at the bridge in the box's `/etc/hosts`.
- **The split isn't a wall.** A machine has neither the Claude login nor the Incus key. But when there
  is no room a command runs in the sessions box, where both are files it could read, and the home is
  shared, so a command could change a file the sessions box later runs, such as a repo's hook. It
  guards against accidents, not against an agent that means harm; the same agent on the laptop has
  the laptop.

## Not built

- **A place in a queue.** A box can't reach boxd or the fleet manager, so a `box_run` from a session that finds no room
  is refused, not queued (#741).
- **Moving a thread between hosts** when the owner switches to My PC. It freezes there.
- **Other agents than Claude Code.** T3 Code offers what is installed in the sessions box; whether
  Codex and others run commands with `$SHELL` hasn't been tried.
- **A backup.** Unlike a box, the volume holds work: push branches as anywhere else.
- **Hosts other than one PC**: Modal, Cloudflare, or a second PC.
