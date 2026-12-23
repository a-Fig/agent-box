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

## Two kinds of box

An agent mostly waits: for the model, or for its user. So what has to stay up is kept small and
apart from what does the work.

| | The sessions box | A machine |
|---|---|---|
| How many | One, `sessions` | One per git checkout, `s-<repo>-<hash>` |
| Holds | T3 Code, Claude Code, MCP servers, hooks, Murmur's daemon, the logins | Nothing of its own |
| Runs | Always, as a [service box](services.md) | From a session's first command until a minute after its last |
| Uses | About 280 MB with no thread at work | Nothing while stopped: no CPU, memory or slot |
| Size | small (`--size`) | small (`--machine-size`) |

Both mount one Incus volume at `/home/ubuntu` and `/tmp`, so a file has the same path in either.
The agent's Read, Edit and Write work in the sessions box, its commands on the machine. The logins
and T3's data are in a third folder of the volume that only the sessions box mounts.

**How a command gets there.** Agents run commands with `$SHELL`. In the sessions box that is `box`
under the name `bash` (`cmd/box/sessions_shell.go`): it finds the checkout it is in, starts or
makes the machine, and becomes `incus exec … bash` in the same folder. Output, exit codes,
signals and terminals pass through, T3 Code's own terminal included. Nothing in T3 Code or Claude
Code knows. Hooks and MCP servers don't go through `$SHELL`, so they stay with the logins.

**When a machine goes.** A timer in the sessions box looks every 30 s:

- A minute with no command: it stops, and its room is free for other boxes. Files stay.
- Something left running, such as a dev server started with `&` or a container: 15 minutes.
- Ten minutes stopped: any launch that is short of room may delete it, as it would an idle repo box.
- Two hours unused: the reaper deletes it. The next command makes a new one. Only what was installed
  outside the home is lost.

**When there is no room** the command runs in the sessions box, which has the same files, and says
so. It is first to go if memory runs out, before T3 Code or an agent. Heavy work belongs on
`box_run`, which a session has like any other agent.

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
runs while the owner games. T3 Code on the laptop shows AgentBox as disconnected and reconnects
after. What happens to boxes left frozen is in [services.md](services.md#what-happens-to-it).

## Who can do what

- **T3 Code there answers only to the owner's tailnet login** ([ports.md](ports.md)), and then only
  to a paired device.
- **Sessions act as the owner on GitHub.** `up` copies the token `gh` has on the laptop
  (`--no-github` doesn't). Machines get it too, as a file, so `git push` and `gh` work there.
- **The sessions box holds a copy of the laptop's Incus key**, to start and stop machines. The key
  is restricted to the boxes' project; a session with it can do what `box` on the laptop can.
- **The split isn't a wall.** An agent's commands don't see the Claude login or the Incus key, and
  don't run where they are. But the home is shared, so a command could change a file the
  sessions box later runs, such as a repo's hook. It guards against accidents, not against an agent
  that means harm; the same agent on the laptop has the laptop.

## Not built

- **Moving a thread between hosts** when the owner switches to My PC. It freezes there.
- **Other agents than Claude Code.** T3 Code offers what is installed in the sessions box; whether
  Codex and others run commands with `$SHELL` hasn't been tried.
- **A backup.** Unlike a box, the volume holds work: push branches as anywhere else.
- **Hosts other than one PC**: Modal, Cloudflare, or a second PC.
