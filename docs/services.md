# Service boxes: a small server that stays up

A service box runs one long-lived command, such as an MCP server several devices share, and
publishes its port to the owner's tailnet (#402). Other boxes are throwaway compute; this one is
meant to be up whenever boxes may run.

It can also be started from the dashboard in box app: Boxes → New box → Service (#463).

```
box service add search --port 8080 -- docker run --rm -p 8080:8080 ghcr.io/belluxx/sharp-search-mcp --http
# service box search runs: docker run --rm -p 8080:8080 ghcr.io/belluxx/sharp-search-mcp --http
# https://<host>.<tailnet>.ts.net:7800/ -> port 8080 of search (your tailnet login only; ...)
box rm search              # the only way to stop it for good
```

## What makes a box a service box

- **No expiry.** The service marker protects the box from the reaper, idle cooling and
  eviction to make room for a launch, even when a job writes an expiry.
  `box service add` launches an ordinary box with a 10-minute expiry, starts the command, checks
  after 3 s that it stayed up, and only then, in one write, marks the box a service, removes the
  expiry and asks for the port. A setup that fails anywhere leaves a box the reaper deletes.
- **`user.box.service=true`.** `boxd` does two things for a box with it, every poll
  (`internal/boxd/service.go`). It clears any expiry written by a job (`box run --box`) or
  Extend on the dashboard. In Shared or Full, it starts one stopped service box per pass, and
  a start that fails is tried again a minute later. `box ls` shows `never (service)`, and
  `/api/state` has `service` on the box.
- **The command runs under systemd in the box**, as `box-service.service` with `Restart=always`,
  from `/etc/box-service.sh` in a login shell (the PATH a job has). systemd restarts it when it
  exits and starts it when the box starts. It isn't a job: it holds no job slot and isn't in the
  queue or the job history. `journalctl -u box-service` in the box has its output.
- **`--port` publishes it** as `box expose` does ([ports.md](ports.md)): the service listens on
  the box's network address, the owner's tailnet login is checked on every request, and the
  address stays the same for the life of the box. If publication is still pending when the CLI
  finishes waiting, it reports that the service was created and `boxd` keeps trying.

## What happens to it

| When | The service |
|---|---|
| Its command exits | systemd starts it again after 5 s. |
| The host or the distro restarts (a reboot, Release memory) | Incus starts the boxes that were running, and systemd the command. |
| It is added in My PC | Refused, exit 75 (#463): the tray would freeze the box mid-setup. |
| My PC | Paused with every other box: its address answers 502. The tray stops a box left frozen (15 minutes, or 4 hours once in swap), as before. |
| Back to Shared or Full | The tray resumes a paused box; `boxd` starts a stopped one. |
| Someone stops it by hand | `boxd` starts it again. `box rm` is how to stop it. |

## What it costs, and what isn't built

- **Counts against project caps like any box.** It uses one slot of `limits.instances` and its
  size's memory (default `small`: 2 GiB) from the mode's budget, even when the service uses much
  less (`sharp-search` used 125 MiB on 2026-12-06). Pass `--size mini` (1 CPU, 1 GiB) for lighter
  services; there is no separate budget for service boxes yet.
- **It goes down in My PC.** Keeping a service up there would keep the WSL VM up too, which is
  the 1-2 GB the distro takes plus its cache, not just the service's memory, and it would hold
  off the WSL shutdown (#367). Not built until a service going down while the owner games is a
  real problem.
- **The command must stay in the foreground.** `docker run -d` returns at once, and systemd
  would start it again every 5 s. With `docker run --rm` the container goes when the unit stops.
- **Docker in a box starts on demand** (socket activation), so a container with Docker's own
  `--restart=always` does not come back after the box restarts until something calls `docker`
  (seen on the PC, 2026-12-06). The systemd unit calls it, which is one more reason the command
  is `docker run` in the foreground.
- **Nothing updates the image.** `--pull=always` in the command pulls on each start.
- **Dashboard visibility.** There is no dedicated Services section yet; service boxes appear in the
  Boxes list with expiry shown as `no expiry` ("Nothing deletes this box on a timer").

## Tried on the PC, 2026-12-06

With `boxd` and `box` built from the branch: `box service add svc402 --port 8080 -- python3 -m
http.server 8080` printed its address, which answered the laptop with 200, and `box ls` showed
`never (service)`. Killing the command (`systemctl kill -s KILL box-service`) had it back within
8 s (`NRestarts=1`). `incus stop --force` on the box answered 502, `boxd` started the box within
4 s, and the service answered at the same address. Not tried: My PC and back (it would switch
the owner's PC), and a Docker command under the unit. `sharp-search` was run by hand with
`docker run` in a box and answered MCP through a published port ([ports.md](ports.md)).
