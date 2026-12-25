# Published ports: one port of a box, on the tailnet

A box can publish one port, such as a dev server or a small HTTP service, at an HTTPS address on
the owner's tailnet (#190, #402). Nothing else in a box is reachable from outside it.

```
box expose web 5173        # https://<host>.<tailnet>.ts.net:7801/ -> port 5173 of box web
box expose web off
```

## How it works

- **The box asks with a key.** `box expose` sets `user.box.port=<port>` on the box. An agent's
  restricted cert may set it too: only a port that was asked for is ever published.
- **Agents ask with `box_expose`** (MCP, #190): the same path as `box expose`, given the agent's
  worktree (`dir`). It publishes only that repo's box, or a throwaway of it (`<box>-xxxx`, marked
  throwaway, with this repo's key when it has one), and its result carries the address. The
  dashboard lists a published port in the box's row as a link (on Cloudflare, without one).
- **The owner can do it from the dashboard** (#460): a box's row, opened on Boxes, shows its
  published port with **Close**, or **Publish a port**, which asks for the port. boxd sets or
  clears the same key (`POST /api/boxes/{name}/port`, [ui.md](ui.md#controls)) and records the
  control in the history with the device. The Cloudflare page shows the buttons disabled: the
  controller doesn't carry this control.
- **`boxd` gives it a tailnet port** from 7800-7899 and keeps the choice in its own file,
  `/var/lib/agent-box/ports.json`, by box name and creation time. So an address stays the same
  across `boxd` and host restarts, and a box made again under an old name gets a new port. The
  choice is not a key on the box: a box could then write itself another box's port and answer at
  its address. A new box gets the next free port after the last one given out, so a freed port
  isn't reused until the range comes round. 100 ports is more than `limits.instances` allows boxes.
  A port is published only once the file has it, and a write that failed is tried again. Incus
  lists a box without its config for a moment while it stops (seen 2026-12-06); `boxd` reads
  that as nothing new, or the box would lose its address on every restart.
- **`boxd` listens on that port on loopback** and `tailscale serve --bg --https=<port>` puts it on
  the tailnet, as it does the dashboard on 443. Every request passes the dashboard's owner check
  (`Tailscale-User-Login` in `"owners"`, [ui.md](ui.md#who-may-look-and-act)) and is then forwarded
  to that port at the box's address on `incusbr0` (`internal/boxd/ports.go`, the standard
  library's `httputil.ReverseProxy`, so WebSocket and event streams pass).
- **It follows the box**, in a loop of its own beside the watcher's (a `tailscale serve` call can
  take seconds). A published port opens within a few seconds, answers 502 while its box is
  stopped or paused (My PC), and closes when the key is removed or the box is deleted; requests
  still open then, WebSockets included, are cut. `/api/state` carries `port` (what the box asks)
  and `publicPort` (where it answers, once it does) on the box, and `box expose` waits for that.
  Taking a port off and publishing it again gives a new address.
- **`tailscale serve` entries outlive `boxd`.** On startup, `boxd` clears old entries in its
  range. It opens a port once the old entry is gone, so a published port drops for a moment
  during a restart. `boxd` only writes web entries and only clears those.
- **`boxd` never listens behind a raw TCP forward**, since whoever connects through one can write
  their own `Tailscale-User-Login`, and the owner check trusts that header on loopback. Before it
  opens a listener it reads `tailscale serve status`. An entry it can't clear on that public port,
  or a TCP forward from any port to that one, keeps the port closed, with a line in the log, until
  it is removed. `boxd` doesn't notice a forward added after the listener is open.
- **`boxd` reports what took effect.** `publicPort` is set once the listener and the serve entry
  are up for the port the box asks for now, and stays until the serve entry is off, though
  forwarding stops at once.

## What it must not do

- **Never public.** `tailscale serve` only, never Funnel. A login that can't open the dashboard
  can't open a published port: a device with no login (a tagged device) and a user shared in from
  another tailnet both get 403.
- **Its own origin.** A page from a box is untrusted code. It answers on its own port, which is
  its own origin, so its scripts can't read the dashboard; the dashboard's controls also need a
  header no other origin can send, and the dashboard sets no cookies. The dashboard's
  Content-Security-Policy is not put on the box's page.
- **The box learns nothing about the caller.** Every `Tailscale-*` header is dropped before
  forwarding, and `X-Forwarded-For` is `boxd`'s loopback address.
- **One port of one box.** `boxd` forwards to the address the box reports on its interface, and a
  box is root in its own network namespace: it can add any address there, the bridge gateway's
  included (tried on the PC, 2026-12-06). So `boxd` forwards only to an address inside the
  bridge's subnet that isn't the host's. Anywhere else would reach what the host can and a box
  can't (the host's loopback ports, the tailnet).
- **Boxes stay off the tailnet** (#760, 2026-12-24). A box's traffic leaves as the host's own, so
  another device on the tailnet would take it for the host's owner. The host refuses what boxes
  send to Tailscale's addresses, `100.64.0.0/10` and `fd7a:115c:a1e0::/48`, its own included, with
  an Incus network ACL on `incusbr0` (`provision/block-tailnet.sh`). The internet, DNS and the
  host's local network still work. So a box can't use a server on the tailnet, such as a model
  server, and there is no setting for an exception. Host setup and every `boxd` update set the
  block; a host with neither since then doesn't have it. Networks behind a Tailscale subnet
  router have ordinary addresses: where the host takes such routes, boxes can use them.
- **Not held yet: which box answers.** Inside the bridge's subnet nothing stops a box from taking
  another box's address, in its own report or on the wire (ARP), so code in one box could answer
  at another box's published address, to the owner's session there. The owner check says who is
  asking, not which box answers. It takes code already running in one of the owner's boxes.
  Closing it means Incus's MAC and IP filtering on the boxes' network device, a change to the
  profile every box uses (#404).

## What to know when using it

- **Listen on the box's network address, not loopback.** `boxd` reaches the port from the host,
  over the bridge: `vite --host`, `docker run -p 8080:8080`. A forward to the box's loopback would
  need an Incus proxy device, and a restricted project forbids those for every caller, the host's
  administrator included ("Proxy devices are forbidden", 2026-12-06).
- **Other boxes can reach that port too, without the owner check.** Boxes share `incusbr0` and
  one box can connect to another's ports (tried 2026-12-06). They are all the owner's agents'
  boxes; a service that must not be open to them needs its own check.
- **Published ports aren't isolated from each other in the browser.** They share one host name,
  and cookies go by host name, not port: a cookie one published page sets is sent to the others
  (the dashboard ignores cookies). A service worker stays with its port, which is why a freed
  port isn't given out again soon. A name of its own for each port would fix both; that needs a
  tailnet node or a Tailscale Service for each, and isn't built.
- **`Host` is `localhost:<port>`**, which dev servers that check the host accept; GitHub
  Codespaces forwards the same way. The name the caller used is in `X-Forwarded-Host`, and
  `X-Forwarded-Proto` is `https`.
- **No login step.** The owner check uses the tailnet identity of the connection, so `curl` and
  an HTTP MCP client on the owner's devices work as a browser does.
- **Other sites.** A page on another site can send the owner's browser to a published address
  (a form post or an image). A service that changes things on such requests should check
  `Origin`, as it would anywhere.

## Tried on the PC, 2026-12-06

With a `boxd` built from the branch (3467917):

- A box's test server answered the laptop at its published address with 200, and showed
  `Host: localhost:<port>` and no `Tailscale-*` header, though the laptop sent a forged
  `Tailscale-User-Login`. The loopback listener with no login answered 403. From inside a box, the
  node's tailnet address and the bridge gateway on the published port didn't connect.
- A stopped box answered 502. `box expose <box> off` returned once the port was closed, and a
  request right after it didn't connect; `box expose` again gave the next port, not the old one.
- A second box that wrote `user.box.public-port` with the first box's port, and sorted before it,
  got a port of its own; the first kept its address. That box then replaced its interface address
  with one off the bridge: its port answered 502 and `boxd` logged why.
- After `systemctl restart agent-box-boxd` the same box answered at the same port, and a
  `tailscale serve` entry left in the range by hand was turned off.
- The MCP server from #402 (`sharp-search` in Docker, `-p 8080:8080`) answered `initialize`,
  `tools/list` and a search through its published address.
- The PC lost power twice during the tests, as it does (Kernel-Power 41). Each time the published
  port was back at the same number within 20 s of `boxd` starting, once `tailscaled` was up.

## Not built

The history records the page's publish and close (#460), but not a port set by `box expose`
or `box_expose`, which never pass through boxd. #190 also asked for an unguessable part in the
URL; with the owner check on every request, scanning the range finds nothing a stranger can open,
so there is none.
