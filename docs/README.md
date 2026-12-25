# Documentation

Pick the page for the task in front of you. For an overview and quick start, see the root
[README](../README.md); for every CLI and MCP command, see [box.md](box.md).

## Reader paths

| You need to | Read first | Then |
|---|---|---|
| Set up a host | [README: Get started](../README.md#get-started) | [provision/README.md](../provision/README.md), then [DESIGN.md](DESIGN.md) for host architecture |
| Connect a coding agent | [agents/join.md](agents/join.md) | [box.md](box.md) for commands and MCP tools |
| Run work and follow jobs | [box.md](box.md) | [queue.md](queue.md) when a run waits; [DESIGN.md](DESIGN.md) for push, digests, and box lifetime |
| Add Modal, Daytona or E2B overflow, or a fleet manager | [cloud.md](cloud.md) | [dashboard-cloud.md](dashboard-cloud.md) for the Cloudflare dashboard |
| Keep a small server running on a host | [services.md](services.md) | [ports.md](ports.md) for publishing its port on the tailnet |
| Run T3 Code threads on a host, off the laptop | [sessions.md](sessions.md) | [services.md](services.md) for the box that stays up |
| Expose a port from a box | [ports.md](ports.md) | [ui.md](ui.md#who-may-look-and-act) for the owner check it shares |
| Lend a Windows machine as overflow | [overflow.md](overflow.md) | [box.md](box.md) for role, priority, and waker settings in `hosts.json` |
| Use or work on the dashboard and tray | [ui.md](ui.md) | [DESIGN.md](DESIGN.md) for tray enforcement and memory reclaim |
| Troubleshoot a run that did not start | [Start with `box status`](#when-something-does-not-work) below | [queue.md](queue.md) for waiting runs; [ui.md](ui.md) for unreachable hosts; [testing.md](testing.md) for live checks |
| Change, test, or release agent-box | [testing.md](testing.md) | [releasing.md](releasing.md) before shipping; [pr-media.md](pr-media.md) for PR screenshots |
| Understand project direction | [VISION.md](VISION.md) | [DESIGN.md](DESIGN.md) for current implementation |

## When something does not work

Run `box status` first. Its first line reports whether offloading is worth trying, what room is free,
and whether a host is paused or unreachable.

- **Refused (`state: refused`, or CLI says nothing started).** The host is paused, full, missing a
  GPU, or unreachable; the message states which. Wait, pick a smaller size, or run locally. Do not
  treat exit 75 alone as a refusal: paused jobs also exit 75.
- **Queued.** The run is waiting on the host and starts once room or the mode allows. Follow it with
  `box job <id>` or drop it with `box cancel <id>`. See [queue.md](queue.md).
- **Paused.** The job started, then its box was frozen in My PC. It resumes if the owner switches
  back in time; `box job <id>` reattaches.
- **Host unreachable in `box app` or the browser.** The host may be asleep, off, or its WSL distro
  stopped. See [ui.md](ui.md#when-the-pc-cant-be-reached).
- **Unexpected test result.** Boxes run commands as root by default (`--user` runs as `ubuntu`).
  Reused repo boxes keep their checkout and caches between runs; across boxes, only `/cache` is
  shared. See [box.md](box.md).

Changes to `box`, provisioning, or the tray require the live smoke test in
[testing.md](testing.md#live-smoke-test-on-the-real-pc) before merging.

## Every page

| Page | Reader | Status |
|---|---|---|
| [box.md](box.md) | Agents and humans running work on a box | Current `box` CLI and MCP reference |
| [agents/join.md](agents/join.md) | Coding agents setting up a client machine | Current step-by-step agent instructions |
| [cloud.md](cloud.md) | Owners adding Modal, Daytona, E2B or a fleet manager | Current costs, guardrails, and `box setup` walkthroughs |
| [dashboard-cloud.md](dashboard-cloud.md) | Owners and contributors using the Cloudflare dashboard | Current Cloudflare Access, polling, and remote controls |
| [queue.md](queue.md) | Contributors and agents waiting on a run | Current queue behavior, scheduling, and API |
| [services.md](services.md) | Owners running long-lived service boxes | Current `box service` behavior and limits |
| [sessions.md](sessions.md) | Owners running T3 Code threads on a host | Current `box sessions` behavior, measurements, and limits |
| [ports.md](ports.md) | Owners and agents exposing box ports | Current `box expose` and `box_expose` behavior |
| [overflow.md](overflow.md) | Owners lending a daily-use Windows machine | Current overflow role, `boxwake`, and idle shutdown |
| [ui.md](ui.md) | Contributors working on the dashboard or tray | Current UI contract, endpoints, and build history |
| [controller-protocol.md](controller-protocol.md) | Contributors working on `controller-v1` | Current fleet manager HTTP+JSON wire contract |
| [runner-protocol.md](runner-protocol.md) | Contributors working on `runner-v1` | Current cloud runner HTTP+JSON wire contract |
| [DESIGN.md](DESIGN.md) | Contributors changing architecture | Current design and measured history |
| [VISION.md](VISION.md) | Anyone deciding what agent-box should become | Current direction, dated 2026-11-26 |
| [testing.md](testing.md) | Contributors verifying changes | Current box, laptop, CI, and live-PC checks |
| [releasing.md](releasing.md) | Maintainers cutting or updating releases | Current release and auto-update process |
| [pr-media.md](pr-media.md) | Pull-request authors | Current screenshot and preview workflow |
| [for-everyone.md](for-everyone.md) | Readers tracing the old install plan | Historical snapshot from before #149; not a setup guide |
| [ideas.md](ideas.md) | Contributors looking for scoped work | Research backlog; nothing here is promised |
| [prior-art.md](prior-art.md) | Contributors designing fleet features | Research notes, not current behavior |
| [release-v0.1.0.md](release-v0.1.0.md) | Anyone auditing v0.1.0 | Historical go/no-go record |

Keep each fact in the page that owns it and link to it instead of duplicating it.
