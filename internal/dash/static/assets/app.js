// The dashboard's page. Plain DOM, no framework and no build step, as Murmur's page: boxd embeds
// these files as they are. Everything an agent wrote (reasons, commands, branches, logs) is
// untrusted text and reaches the page only as text nodes, under a Content-Security-Policy of
// default-src 'self'. Widths and colors are set through the CSSOM, never a style attribute.

import { h, icon, tickTimes, timeEl } from "./dom.js";
import { S, start, retryNow, setChanged, setToast, trayAlive, noTray, jobsOf, RETRY_MS } from "./store.js";
import { overview } from "./overview.js";
import { boxes, jobs, jobDetail, modeLabel, modeDot, checkDialog, MODE_HINTS } from "./views.js";
import { history } from "./history.js";
import { settings, themeSwitch } from "./settings.js";
import { connections } from "./connections.js";
import { drift } from "./versions.js";
import { host, hostKind, hostLink } from "./host.js";
import { cloudStatus, cloudLink, cloudLine, spendText } from "./cloud.js";
import { overflowHosts, overflowOf, overflowState, overflowLink } from "./overflow.js";
import { ours, askCloud } from "./laptop.js";
import { syncTip, hint } from "./tip.js";

const root = document.getElementById("root");
const NARROW = window.matchMedia("(max-width: 767px)");

const VIEWS = {
  overview: { title: "Overview", icon: "grid", view: overview },
  boxes: { title: "Boxes", icon: "box", view: boxes },
  jobs: { title: "Jobs", icon: "list", view: jobs },
  history: { title: "History", icon: "chart", view: history },
};
// Reached from the sidebar's foot (#287), from a host in Fleet (#288) and from Fleet's
// Connections (#410), not from the nav list.
const PAGES = { ...VIEWS, settings: { title: "Settings", view: settings }, connections: { title: "Connections", view: connections } };

// Routes: #overview, #boxes, #jobs, #jobs?<filters> (Jobs keeps them there), #jobs/<key>, #history,
// #settings, #connections, #fleet/<host id>.
function route() {
  const [name, ...rest] = location.hash.slice(1).split("?")[0].split("/");
  // A hand-typed hash can hold a bad escape, which decodeURIComponent throws on: it opens Overview.
  const key = () => {
    try {
      return decodeURIComponent(rest.join("/"));
    } catch {
      return null;
    }
  };
  if ((name === "jobs" || name === "fleet") && rest.length && key() != null) return { name, key: key() };
  return { name: PAGES[name] ? name : "overview" };
}

let shell = null; // { el, content, title, source, side }
let drawer = false;

function sidebar(r) {
  const live = jobsOf((j) => j.state === "running" || j.state === "paused").length;
  const counts = { boxes: S.boxes.size || null, jobs: live || null };
  return h(
    "aside",
    { class: "sidebar", "data-app-sidebar": true, "aria-label": "Navigation" },
    h("div", { class: "sidebar-header" }, h("img", { class: "brand-mark", src: "/assets/favicon.svg", alt: "" }), h("span", { class: "brand" }, "agent-box")),
    h(
      "nav",
      { class: "sidebar-body" },
      h(
        "ul",
        { class: "sidebar-menu" },
        Object.entries(VIEWS).map(([id, v]) =>
          h("li", null, h("a", { class: "menu-button", href: "#" + id, "data-key": "nav-" + id, "aria-current": r.name === id ? "page" : null, onclick: () => setDrawer(false) }, icon(v.icon), h("span", { class: "label" }, v.title), counts[id] ? h("span", { class: "menu-count" }, String(counts[id])) : null)),
        ),
      ),
      h("p", { class: "group-label" }, "Fleet"),
      h(
        "ul",
        { class: "sidebar-menu" },
        [...S.machines.values()].map((m) => h("li", null, fleetRow(m, r))),
        overflowHosts().map((o) => h("li", null, overflowRow(o, r))),
        // This laptop's first, in its order, so a row stays where it is when its host's report comes.
        [...new Set([...ours().keys(), ...S.cloudHosts.keys()])].map((name) => h("li", null, S.cloudHosts.has(name) ? cloudRow(S.cloudHosts.get(name), r) : askedRow(ours().get(name), r))),
        // Adding, changing and removing what box runs on (#410).
        h("li", null, h("a", { class: "menu-button", href: "#connections", "data-key": "nav-connections", "aria-current": r.name === "connections" ? "page" : null, onclick: () => setDrawer(false) }, icon("plus"), h("span", { class: "label" }, "Connections"))),
      ),
    ),
    foot(r),
  );
}

// A host in the sidebar's Fleet (#288): what it is, its name, and one line of state; a link to
// its page. A row says what kind of host it is, so cloud hosts can sit beside the PCs later.
function fleetRow(m, r) {
  // A host with no tray (#379) keeps its mode, so it reads as fine, with "fixed" for the switch.
  const asleep = overflowOf(m);
  if (asleep) return overflowRow(asleep, r, m);
  const fixed = noTray(m);
  const alive = fixed || trayAlive(m);
  const req = fixed ? null : m.modeRequested;
  const mode = modeLabel(m.mode) + (fixed ? " · fixed" : req ? " → " + modeLabel(req.mode) : "") + (m.enforcer === "headless" ? " · headless" : "");
  // On Cloudflare, a host not heard from for 3 minutes says since when, beside the mode it reported.
  const state = !m.reachable ? "Not answering" : !alive ? "Nothing enforcing" : m.stale && m.seenAt ? [modeLabel(m.mode) + " · ", timeEl("ago", m.seenAt, "heard ")] : mode;
  // The dot is hollow when the host doesn't answer, and red when it answers but
  // nothing applies its mode.
  const dot = !m.reachable ? "dot-off" : !alive ? "dot-bad" : modeDot(m.mode);
  // The hint says what the line says, in the same order.
  const quiet = "The controller hasn't heard from this host for a few minutes: it may be asleep or off.";
  const about = !m.reachable
    ? "The host isn't answering: it may be asleep or off."
    : !alive
      ? m.stale && m.seenAt
        ? "At its last report nothing applied the mode on this host, so mode changes wait. " + quiet
        : "Nothing applies the mode on this host, so mode changes wait."
      : m.stale && m.seenAt
        ? quiet + " Its mode, boxes and jobs are as it last reported them."
      : fixed
        ? (MODE_HINTS[m.mode] || "") + " No tray runs on this host, so its mode stays as it is."
      : req
        ? "Switching to " + modeLabel(req.mode) + ", asked from " + req.by + "."
        : (MODE_HINTS[m.mode] || "") + (m.enforcer === "headless" ? " Nobody is logged on, so the headless enforcer applies it." : "");
  return h(
    "a",
    hint(hostKind(m).label + ": " + about, { class: "menu-button side-host", href: hostLink(m), "data-key": "host-" + m.id, "aria-current": r.name === "fleet" && r.key === m.id ? "page" : null, onclick: () => setDrawer(false) }, "inner"),
    icon(hostKind(m).icon),
    h("span", { class: "label side-host-text" }, h("span", { class: "side-host-name truncate" }, m.name), h("span", { class: "side-host-line" }, h("span", { class: "dot " + dot }), state)),
  );
}

// An overflow host (#910): asleep or awake, and what fits there. With m, a machine that reported
// before it went to sleep, the row opens that machine's page.
function overflowRow(o, r, m) {
  const st = overflowState(o);
  const key = m ? m.id : "overflow/" + o.id;
  return h(
    "a",
    hint("Overflow host: " + st.why, { class: "menu-button side-host", href: m ? hostLink(m) : overflowLink(o), "data-key": "host-" + key, "aria-current": r.name === "fleet" && r.key === key ? "page" : null, onclick: () => setDrawer(false) }, "inner"),
    icon("monitor"),
    h("span", { class: "label side-host-text" }, h("span", { class: "side-host-name truncate" }, m?.name || o.name), h("span", { class: "side-host-line truncate" }, h("span", { class: "dot " + st.dot }), h("span", null, st.line))),
  );
}

// A cloud host in this laptop's hosts.json that boxd has no report of, in box app: being asked, or as
// it answered this laptop.
function askedRow(c, r) {
  const line = !c.state ? [icon("retry", "spin"), "Checking…"] : [h("span", { class: "dot " + ({ ok: "dot-on", warn: "dot-warn" }[c.state] || "dot-off") }), c.state === "down" ? "Not answering" : h("span", null, spendText(c.line, "inner"))];
  return h(
    "a",
    hint(hostKind(c).label + ": " + (c.line || "This laptop's box is asking it how it is."), { class: "menu-button side-host", href: cloudLink(c), "data-key": "host-cloud-" + c.name, "aria-current": r.name === "fleet" && r.key === "cloud/" + c.name ? "page" : null, onclick: () => setDrawer(false) }, "inner"),
    icon(hostKind(c).icon),
    h("span", { class: "label side-host-text" }, h("span", { class: "side-host-name truncate" }, c.name), h("span", { class: "side-host-line truncate" }, line)),
  );
}

// A cloud host in the sidebar's Fleet (#280): the same row, with its spend for the line. Its key is
// cloud/<name>, which no PC's ID can be.
function cloudRow(c, r) {
  const st = cloudStatus(c);
  return h(
    "a",
    hint(hostKind(c).label + ": " + st.why, { class: "menu-button side-host", href: cloudLink(c), "data-key": "host-cloud-" + c.name, "aria-current": r.name === "fleet" && r.key === "cloud/" + c.name ? "page" : null, onclick: () => setDrawer(false) }, "inner"),
    icon(hostKind(c).icon),
    h("span", { class: "label side-host-text" }, h("span", { class: "side-host-name truncate" }, c.name), h("span", { class: "side-host-line truncate" }, h("span", { class: "dot " + st.dot }), h("span", null, spendText(cloudLine(c), "inner")))),
  );
}

// The sidebar's foot, as Murmur's (#287): a notice when a host's builds have been out of step past
// the time both update by themselves (drift's warning), then the connection and the Settings
// button. A release that is merely out isn't a notice: both install it within the hour. The builds
// themselves are on each host's page.
function foot(r) {
  const notes = [...S.machines.values()]
    .map((m) => {
      const d = drift(m.boxd, m.tray, trayAlive(m), m.updates);
      return d?.warn && h("a", hint(d.why, { class: "side-notice", href: hostLink(m), "data-key": "notice-" + m.id, onclick: () => setDrawer(false) }, "inner"), icon("alert"), h("span", { class: "side-notice-text" }, h("span", null, "Builds out of step"), S.machines.size > 1 ? h("span", { class: "side-notice-host truncate" }, m.name) : null));
    })
    .filter(Boolean);
  const live = S.conn === "live";
  const about = S.cloud
    ? live
      ? "On Cloudflare: the page asks for each host's last report every 10 seconds while it is open."
      : "The page couldn't reach Cloudflare and is trying again; what it shows may be out of date."
    : live
      ? "Connected: the page updates by itself as things change on the PC."
      : "The page lost its connection to the PC and is trying again; what it shows may be out of date.";
  return h(
    "div",
    { class: "sidebar-foot" },
    notes,
    h(
      "div",
      { class: "foot-row" },
      h("span", hint(about, { class: "conn" }, "conn"), h("span", { class: "dot " + (live ? "dot-on" : "dot-bad") }), live ? (S.cloud ? "Every 10s" : "Live") : "Reconnecting…"),
      h("a", { class: "icon-btn foot-settings", href: "#settings", title: "Settings", "aria-label": "Settings", "aria-current": r.name === "settings" ? "page" : null, "data-key": "nav-settings", onclick: () => setDrawer(false) }, icon("gear")),
    ),
  );
}

function setDrawer(open) {
  drawer = open && NARROW.matches;
  render();
}

// On Cloudflare, before the controller has given a state: why not, in its own words (S.refused).
function refusedText(e) {
  if (e?.code === "not_configured") return ["Sign-in isn't set up", "The controller answers this page once Cloudflare Access is set up for it (docs/dashboard-cloud.md)."];
  if (e?.code === "signed-out") return ["Signed out", e.message];
  if (e?.status === 401 || e?.status === 403) return ["Not let in", "The controller didn't accept this sign-in: " + e.message];
  return ["Cloudflare unreachable", e?.message || "The controller didn't answer."];
}

function unreachable() {
  const wait = Math.max(0, Math.round((S.nextTry - Date.now()) / 1000));
  const [title, line] = S.cloud ? refusedText(S.refused) : ["PC unreachable", "The host's dashboard isn't answering. The machine may be asleep or off, or its WSL distro was stopped."];
  return h(
    "div",
    { class: "full-screen" },
    h(
      "div",
      { class: "empty", role: "alert" },
      h("span", { class: "empty-ico" }, icon("offline")),
      h("p", { class: "empty-title" }, title),
      h("p", { class: "empty-line" }, line),
      h("p", { class: "empty-line", "data-retry": true }, "Trying again " + (wait ? "in " + wait + "s" : "now") + " · every " + RETRY_MS / 1000 + "s"),
      h("button", { class: "btn btn-sm btn-outline", onclick: retryNow }, icon("retry"), "Try now"),
      h("div", { class: "sidebar-foot" }, themeSwitch()),
    ),
  );
}

function loading() {
  return h("div", { class: "full-screen" }, h("div", { class: "empty", role: "status" }, h("span", { class: "empty-ico" }, icon("retry", "spin")), h("p", { class: "empty-title" }, "Connecting to the PC…")));
}

// Widths, fills and scroll positions the views asked for with data- attributes, set through the
// CSSOM, which the CSP allows where a style attribute isn't.
function finish(el) {
  for (const n of el.querySelectorAll("[data-w]")) n.style.width = Math.max(0, Math.min(100, Number(n.dataset.w))) + "%";
  for (const n of el.querySelectorAll("[data-bg]")) n.style.background = n.dataset.bg;
  for (const n of el.querySelectorAll("[data-stick]")) n.scrollTop = n.scrollHeight;
}

let current = null; // { name, key, view }
let queued = false;

function render() {
  if (queued) return;
  queued = true;
  requestAnimationFrame(draw);
}

// A redraw replaces the elements under the pointer, so one between a press and its release would
// drop the click: while a pointer is down, the redraw waits for it to come up.
// A release can go missing (the pointer leaves the window, a dialog takes it), so the hold also
// clears when the window loses focus or a pointer event says no button is down.
let pressed = false;
let owed = false;
function release() {
  if (!pressed) return;
  pressed = false;
  // After the click this release makes has run.
  if (owed) setTimeout(render, 0);
  owed = false;
}
document.addEventListener("pointerdown", () => (pressed = true), true);
for (const ev of ["pointerup", "pointercancel"]) document.addEventListener(ev, release, true);
for (const ev of ["pointermove", "pointerover", "pointerenter"]) document.addEventListener(ev, (e) => e.buttons === 0 && release(), true);
window.addEventListener("blur", release);

// What a redraw would lose, by data-key: the focus, with an input's selection, and where each
// scrolled element was (a log tail scrolled up stays there; one at the bottom follows new lines).
function keep() {
  const focus = document.activeElement?.closest?.("[data-key]")?.dataset.key;
  const { selectionStart: from, selectionEnd: to } = document.activeElement || {};
  const scroll = new Map();
  for (const el of root.querySelectorAll("pre[data-key]")) scroll.set(el.dataset.key, el.scrollTop + el.clientHeight >= el.scrollHeight - 8 ? -1 : el.scrollTop);
  return { focus, from, to, scroll };
}

function restore({ focus, from, to, scroll }) {
  for (const el of root.querySelectorAll("pre[data-key]")) {
    const at = scroll.get(el.dataset.key);
    if (at != null && at >= 0) el.scrollTop = at;
  }
  if (focus && document.activeElement?.closest?.("[data-key]")?.dataset.key !== focus) {
    const el = root.querySelector(`[data-key="${CSS.escape(focus)}"]`);
    el?.focus({ preventScroll: true });
    if (from != null) el?.setSelectionRange?.(from, to);
  }
}

function draw() {
  queued = false;
  if (pressed) {
    owed = true;
    return;
  }
  const kept = keep();
  if (S.conn === "down" || (S.conn === "loading" && !S.machines.size)) {
    current?.view.leave?.();
    current = null;
    shell = null;
    root.replaceChildren(S.conn === "down" ? unreachable() : loading());
    syncTip();
    toastEl();
    return;
  }
  askCloud();
  const r = route();
  // A host's page has its name as its heading (with the rename), so the top bar says where it is:
  // Fleet. Every other page's name is said once, in the top bar (#293).
  const page = r.name === "fleet" ? { title: "Fleet", doc: S.machines.get(r.key)?.name || (r.key.startsWith("cloud/") ? r.key.slice(6) : "Host"), view: host } : r.key ? { title: "Job", view: jobDetail } : PAGES[r.name];
  const v = page.view;
  if (!shell) {
    const content = h("main", { class: "content", id: "content", tabindex: "-1" });
    const title = h("h1", null);
    const top = h("header", { class: "topbar" }, h("button", { class: "icon-btn menu-toggle", "aria-label": "Open navigation", onclick: () => setDrawer(true) }, icon("menu")), title);
    // On Cloudflare, a line under the header says what this copy is (docs/dashboard-cloud.md).
    const source = h("p", { class: "source-line", hidden: true }, icon("clock"), h("span", null, "Showing each host's last report; controls reach awake hosts within seconds. Full logs and history live on each host's own dashboard."));
    const el = h("div", { class: "app" }, h("span"), h("div", { class: "main" }, top, source, content));
    shell = { el, content, title, source, side: "" };
    root.replaceChildren(el);
    current = null;
  }
  shell.el.classList.toggle("drawer-open", drawer);
  shell.source.hidden = !S.cloud;
  // Most updates leave the sidebar as it was. Swapping it anyway would reset its scroll, so
  // it is swapped only when its markup changed.
  const side = sidebar(r);
  const html = side.outerHTML;
  if (html !== shell.side) {
    shell.side = html;
    finish(side);
    shell.el.firstChild.replaceWith(side);
  }
  const scrim = shell.el.querySelector(".drawer-scrim");
  if (drawer && !scrim) shell.el.append(h("div", { class: "drawer-scrim", onclick: () => setDrawer(false) }));
  if (!drawer) scrim?.remove();
  const name = r.name === "fleet" ? "fleet" : r.key ? "job" : r.name;
  shell.title.textContent = page.title;
  document.title = (page.doc || page.title) + " · agent-box";
  if (!current || current.name !== name || current.key !== r.key) {
    current?.view.leave?.();
    current = { name, key: r.key, view: v };
    shell.content.scrollTop = 0;
    v.mount(shell.content, r.key);
  } else v.update(shell.content, r.key);
  finish(shell.content);
  restore(kept);
  syncTip();
  checkDialog();
  toastEl();
}

function toastEl() {
  let t = document.querySelector(".toast");
  if (!S.toast) return t?.remove();
  if (!t) document.body.append((t = h("div", { class: "toast", role: "status" })));
  t.className = "toast" + (S.toast.bad ? " bad" : "");
  t.textContent = S.toast.text;
}

setChanged(render);
setToast(toastEl);
window.addEventListener("hashchange", () => {
  drawer = false;
  render();
});
NARROW.addEventListener("change", () => setDrawer(false));
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && drawer) setDrawer(false);
});
// Times on the page ("6m 12s", "expires in 2h") move on without an event: each second the ticker
// rewrites only those spans, and the countdown on the unreachable screen. Every 30s it redraws,
// for what turns on time alone, such as the tray's heartbeat going stale. A hidden tab skips all
// of it and redraws when it is shown again.
let ticks = 0;
setInterval(() => {
  if (document.hidden) return;
  if (S.conn === "down") {
    const n = root.querySelector("[data-retry]");
    if (n) {
      const wait = Math.max(0, Math.round((S.nextTry - Date.now()) / 1000));
      n.textContent = "Trying again " + (wait ? "in " + wait + "s" : "now") + " · every " + RETRY_MS / 1000 + "s";
    }
  } else if (++ticks % 30 === 0) render();
  else tickTimes(root);
}, 1000);
document.addEventListener("visibilitychange", () => document.hidden || render());

start();
