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
- **`boxd` gives it a tailnet port** from 7800-7899 and writes it to `user.box.public-port`. It
  lives on the box, so it stays the same across `boxd` and host restarts and goes with the box. A
  box can write that key itself, so `boxd` accepts it only inside the range, and when two boxes
  hold one port the first by name keeps it. 100 ports is more than `limits.instances` allows boxes.
- **`boxd` listens on that port on loopback** and `tailscale serve --bg --https=<port>` puts it on
  the tailnet, as it does the dashboard on 443. Every request passes the dashboard's owner check
  (`Tailscale-User-Login` in `"owners"`, [ui.md](ui.md#who-may-look-and-act)) and is then forwarded
  to that port at the box's address on `incusbr0` (`internal/boxd/ports.go`, the standard
  library's `httputil.ReverseProxy`, so WebSocket and event streams pass).
- **It follows the box.** `boxd` reads the boxes every few seconds: a published port opens within
  one read, answers 502 while its box is stopped or paused (My PC), and closes when the key is
  removed or the box is deleted. `/api/state` carries `port` and `publicPort` on the box.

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
- **One port of one box.** The address `boxd` forwards to is the one Incus reports for the box. A
  box is root in its own network namespace and can add any address to its interface, the bridge
  gateway's included (tried on the PC, 2026-12-06), so `boxd` refuses an address the host holds:
  forwarding there would reach the host's own ports.

## What to know when using it

- **Listen on the box's network address, not loopback.** `boxd` reaches the port from the host,
  over the bridge: `vite --host`, `docker run -p 8080:8080`. A forward to the box's loopback would
  need an Incus proxy device, and a restricted project forbids those for every caller, the host's
  administrator included ("Proxy devices are forbidden", 2026-12-06).
- **Other boxes can reach that port too, without the owner check.** Boxes share `incusbr0` and
  one box can connect to another's ports (tried 2026-12-06). They are all the owner's agents'
  boxes; a service that must not be open to them needs its own check.
- **`Host` is `localhost:<port>`**, which dev servers that check the host accept; GitHub
  Codespaces forwards the same way. The name the caller used is in `X-Forwarded-Host`, and
  `X-Forwarded-Proto` is `https`.
- **No login step.** The owner check uses the tailnet identity of the connection, so `curl` and
  an HTTP MCP client on the owner's devices work as a browser does.
- **Other sites.** A page on another site can send the owner's browser to a published address
  (a form post or an image). A service that changes things on such requests should check
  `Origin`, as it would anywhere.

## Tried on the PC, 2026-12-06

With a `boxd` built from the branch: a box's test server answered the laptop at its published
address with 200, and showed `Host: localhost:<port>` and no `Tailscale-*` header. The loopback
listener with no login answered 403. From inside a box, the node's tailnet address and the bridge
gateway on the published port didn't connect. A stopped box answered 502, and removing the key
closed the port and cleared `user.box.public-port`. The MCP server from #402 (`sharp-search` in
Docker, `-p 8080:8080`) answered `initialize`, `tools/list` and a search through its published
address. The PC lost power mid-test, as it does (Kernel-Power 41); after the reboot both
published ports were back within 20 s of `boxd` starting, once `tailscaled` was up.

## Not built

The dashboard doesn't list published ports yet, and the history doesn't record them (#190 asks
for both). #190 also asked for an unguessable part in the URL; with the owner check on every
request, scanning the range finds nothing a stranger can open, so there is none.
