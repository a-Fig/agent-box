// The dashboard's page. Plain DOM, no framework and no build step, as Murmur's page: boxd embeds
// these files as they are. Everything an agent wrote (reasons, commands, branches, logs) is
// untrusted text and reaches the page only as text nodes, under a Content-Security-Policy of
// default-src 'self'. Widths and colors are set through the CSSOM, never a style attribute.

import { h, icon, tickTimes, timeEl } from "./dom.js";
import { S, start, retryNow, setChanged, setToast, trayAlive, noTray, jobsOf, RETRY_MS } from "./store.js";
import { overview, boxes, jobs, jobDetail, modeLabel, modeDot, checkDialog, MODE_HINTS } from "./views.js";
import { history } from "./history.js";
import { settings, themeSwitch } from "./settings.js";
import { connections } from "./connections.js";
import { drift } from "./versions.js";
import { host, hostKind, hostLink } from "./host.js";
import { cloudStatus, cloudLink, cloudLine } from "./cloud.js";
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

// Routes: #overview, #boxes, #jobs, #jobs?<filters> (read once by Jobs), #jobs/<key>, #history,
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

let shell = null; // { el, side, content, title, mounted }
let drawer = false;
let sidebarSig = "";

function sidebarSignature(r) {
  let live = 0;
  for (const j of S.jobs.values()) if (j.state === "running" || j.state === "paused") live++;
  const parts = [r.name, r.name === "fleet" ? r.key : "", S.boxes.size, live, S.conn, S.cloud ? 1 : 0];
  for (const m of S.machines.values()) {
    const alive = trayAlive(m);
    const d = drift(m.boxd, m.tray, alive);
    parts.push(
      m.id,
      m.name,
      m.kind || "",
      m.reachable ? 1 : 0,
      noTray(m) ? 1 : 0,
      alive ? 1 : 0,
      m.mode || "",
      m.modeRequested?.mode || "",
      m.modeRequested?.by || "",
      m.enforcer || "",
      m.stale ? 1 : 0,
      m.seenAt || "",
      d?.warn ? d.why : "",
    );
  }
  for (const c of S.cloudHosts.values()) {
    const st = cloudStatus(c);
    parts.push(c.name, st.dot, st.why, cloudLine(c));
  }
  return parts.join("\x1f");
}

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
        [...S.cloudHosts.values()].map((c) => h("li", null, cloudRow(c, r))),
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
  const fixed = noTray(m);
  const alive = fixed || trayAlive(m);
  const req = fixed ? null : m.modeRequested;
  const mode = modeLabel(m.mode) + (fixed ? " · fixed" : req ? " → " + modeLabel(req.mode) : "") + (m.enforcer === "headless" ? " · headless" : "");
  // On Cloudflare, a host not heard from for 3 minutes says since when, beside the mode it reported.
  const state = !m.reachable ? "Not answering" : !alive ? "Nothing enforcing" : m.stale && m.seenAt ? [modeLabel(m.mode) + " · ", timeEl("ago", m.seenAt, "heard ")] : mode;
  // The same dots as Overview's card: hollow when the host doesn't answer, red when it answers but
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

// A cloud host in the sidebar's Fleet (#280): the same row, with its spend for the line. Its key is
// cloud/<name>, which no PC's ID can be.
function cloudRow(c, r) {
  const st = cloudStatus(c);
  return h(
    "a",
    hint(hostKind(c).label + ": " + st.why, { class: "menu-button side-host", href: cloudLink(c), "data-key": "host-cloud-" + c.name, "aria-current": r.name === "fleet" && r.key === "cloud/" + c.name ? "page" : null, onclick: () => setDrawer(false) }, "inner"),
    icon(hostKind(c).icon),
    h("span", { class: "label side-host-text" }, h("span", { class: "side-host-name truncate" }, c.name), h("span", { class: "side-host-line truncate" }, h("span", { class: "dot " + st.dot }), cloudLine(c))),
  );
}

// The sidebar's foot, as Murmur's (#287): a notice when a host's builds have been out of step past
// the time both update by themselves (drift's warning), then the connection and the Settings
// button. A release that is merely out isn't a notice: both install it within the hour. The builds
// themselves are on each host's page.
function foot(r) {
  const notes = [...S.machines.values()]
    .map((m) => {
      const d = drift(m.boxd, m.tray, trayAlive(m));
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
  const [title, line] = S.cloud ? refusedText(S.refused) : ["PC unreachable", "The dashboard runs on the PC, and it isn't answering. It is probably asleep or off, or its memory was released from the tray, which stops the agents' Linux."];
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
function finish(el, keptScroll = null) {
  for (const n of el.querySelectorAll("[data-w]")) n.style.width = Math.max(0, Math.min(100, Number(n.dataset.w))) + "%";
  for (const n of el.querySelectorAll("[data-bg]")) n.style.background = n.dataset.bg;
  for (const n of el.querySelectorAll("[data-stick]")) {
    const at = keptScroll && n.dataset.key ? keptScroll.get(n.dataset.key) : null;
    if (at == null || at < 0) n.scrollTop = n.scrollHeight;
  }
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
    sidebarSig = "";
    root.replaceChildren(S.conn === "down" ? unreachable() : loading());
    syncTip();
    toastEl();
    return;
  }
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
    const source = h("p", { class: "source-line", hidden: true }, icon("clock"), h("span", null, "This page shows what each host last reported, and its controls reach the host within a few seconds while it is awake. Logs and history are on each PC's own dashboard."));
    const el = h("div", { class: "app" }, h("span"), h("div", { class: "main" }, top, source, content));
    shell = { el, content, title, source };
    root.replaceChildren(el);
    current = null;
    sidebarSig = "";
  }
  shell.el.classList.toggle("drawer-open", drawer);
  shell.source.hidden = !S.cloud;
  const sig = sidebarSignature(r);
  if (sig !== sidebarSig) {
    sidebarSig = sig;
    shell.el.firstChild.replaceWith(sidebar(r));
    finish(shell.el.firstChild);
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
  finish(shell.content, kept.scroll);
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
// for what turns on time alone, such as the tray's heartbeat going stale. Skip while hidden so
// background tabs use no CPU; catch up immediately on return.
let lastRedrawAt = Date.now();
setInterval(() => {
  if (document.hidden) return;
  if (S.conn === "down") {
    const n = root.querySelector("[data-retry]");
    if (n) {
      const wait = Math.max(0, Math.round((S.nextTry - Date.now()) / 1000));
      n.textContent = "Trying again " + (wait ? "in " + wait + "s" : "now") + " · every " + RETRY_MS / 1000 + "s";
    }
  } else if (Date.now() - lastRedrawAt >= 30000) {
    lastRedrawAt = Date.now();
    render();
  } else tickTimes(root);
}, 1000);
document.addEventListener("visibilitychange", () => {
  if (document.hidden) return;
  if (Date.now() - lastRedrawAt >= 30000) {
    lastRedrawAt = Date.now();
    render();
  } else tickTimes(root);
});

start();
