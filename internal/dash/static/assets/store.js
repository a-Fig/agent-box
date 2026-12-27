// What the page knows of the PC, how it stays current, and the controls. From boxd the page polls
// nothing: one /api/events stream sends the whole state first, then each machine, box or job that
// changes, whole. When the stream drops, the page asks /api/state; when that fails too, the PC is
// unreachable, and it asks again every 10s (docs/ui.md).
//
// On Cloudflare the fleet controller serves the page, and its state says source "controller"
// (docs/dashboard-cloud.md). It has no stream: the page asks /api/state every 10s while the tab is
// visible, and once when it becomes visible again. A failed ask keeps what the page shows. Its
// controls are queued for their host and the page asks after each until the host answers (post).

import { clock } from "./dom.js";

export { S, hostID, cloudID, api, post, inApp, call, applyUpdates, applyCloud, start, retryNow, changed, setChanged, setToast, toast, jobsOf, machineOf, boxOf, setMachine, trayAlive, noTray, heardAt, RETRY_MS };

const RETRY_MS = 10000;
const POLL_MS = 10000; // the controller's /api/state, while the tab is visible
const TRAY_STALE_MS = 90000; // dash.TrayStaleAfter

const S = {
  conn: "loading", // loading, live, down; on the controller also lagging, when an ask failed
  cloud: false, // served by the fleet controller on Cloudflare (State.source "controller")
  refused: null, // on Cloudflare, why the controller gave no state yet (an ApiError)
  nextTry: 0,
  machines: new Map(),
  boxes: new Map(),
  gen: 0, // counts snapshots (a reconnect replaces the jobs, so what was fetched before may be stale)
  jobs: new Map(), // by key: running, paused and the last finished, from the state and events
  updates: null, // { latest, checkedAt } from boxd's last stable release check, or null
  overflow: new Map(), // overflow hosts by ID, as box last reported them (dash.OverflowHost)
  cloudHosts: new Map(), // cloud hosts by name, as box last reported them (dash.CloudHost), with the controller's count
  cloudPaused: false, // the page's pause on cloud launches
  fleetQueue: [], // runs waiting in the controller's queue, in line order (dash.Ticket)
  controller: null, // the fleet controller's requests today (dash.ControllerUsage), or null
  priorities: null, // the fleet's tier list (dash.Priorities), or null without a controller
  asks: [], // computers asking to use this host (dash.Ask); none on Cloudflare
  hostsOff: {}, // the hosts turned off, by their ID on the controller (dash.HostOff)
  orderSaving: false, // while this page saves an order: what it shows is newer than what it is sent
  hostLimits: {}, // the limits set on cloud hosts' pages, by the same IDs (dash.HostLimits)
  limitsSaved: "", // when the controller took this page's last limits
  offSaved: "", // when the controller took this page's last On or Off
  toast: null,
};

let onChange = () => {};
function setChanged(fn) {
  onChange = fn;
}
// A toast is one element on top of the page: showing or clearing it needs no redraw.
let onToast = () => onChange();
function setToast(fn) {
  onToast = fn;
}
function changed() {
  onChange();
}

class ApiError extends Error {
  // cloud: the answer came from the fleet controller, which the page can tell before it has a state.
  constructor(status, code, message, cloud = false) {
    super(message);
    this.status = status;
    this.code = code;
    this.cloud = cloud;
  }
}

// One request: its status and JSON body. Only a request that got no answer throws. No redirect is
// followed: boxd never sends one, and Cloudflare Access's to its login page would fail as a reply
// from another site, which reads as no answer at all.
async function request(path, opts = {}) {
  let res;
  const early = path === "/api/state" && !opts.method && !opts.signal && window.__stateFetch;
  if (early) delete window.__stateFetch;
  try {
    res = await (early || fetch(path, { redirect: "manual", ...opts, signal: opts.signal || AbortSignal.timeout(15000), headers: { Accept: "application/json", ...(opts.headers || {}) } }));
  } catch {
    throw new ApiError(0, "unreachable", S.cloud ? "Cloudflare didn't answer." : "The PC didn't answer.");
  }
  // Cloudflare Access sends a browser whose sign-in ended to its login page. boxd never redirects.
  if (res.type === "opaqueredirect") throw new ApiError(0, "signed-out", "The Cloudflare sign-in has ended: reload the page to sign in again.", true);
  let body = null;
  if (res.status !== 204)
    try {
      body = await res.json();
    } catch {}
  return { status: res.status, body };
}

// What the page makes of an answer: its body, or an ApiError that says what went wrong.
function answer(status, body) {
  if (status === 204) return null;
  if (status < 200 || status > 299) {
    const fallback = status >= 502 ? (S.cloud ? "Cloudflare didn't answer." : "The PC didn't answer.") : "Request failed (" + status + ").";
    // The controller's envelope is { error: code, message }; boxd's is { error: message, code }.
    if (typeof body?.message === "string") throw new ApiError(status, body.error || "http-" + status, body.message || fallback, true);
    throw new ApiError(status, body?.code || "http-" + status, body?.error || fallback);
  }
  return body;
}

async function api(path, opts = {}) {
  const { status, body } = await request(path, opts);
  return answer(status, body);
}

// box app's window has window.boxConnections(op, arg), which runs box on the laptop (cmd/box/
// connections.go); a browser tab has no laptop to ask.
// controller.SanitizeHostID, the key of a host with no controller ID of its own.
const hostID = (name) => name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 40).replace(/-$/, "") || "pc";
// A cloud host's ID on the fleet controller, made from its name when an older box didn't report it.
const cloudID = (c) => c.id || hostID(c.name);

const inApp = () => typeof window.boxConnections === "function";

async function call(op, arg) {
  return window.boxConnections(op, JSON.stringify(arg || {}));
}

// Controls are POSTs with a JSON body and the X-Agent-Box header, which another site can't send
// without a preflight that boxd never grants. host is the machine the control concerns.
//
// On Cloudflare the controller queues the control for that host, named in X-Agent-Box-Host, and
// answers 202 with the command's ID (docs/dashboard-cloud.md, phase B). The page then asks for the
// command every second for up to a minute, and handles the host's reply as boxd's own.
async function post(path, body, host) {
  const headers = { "Content-Type": "application/json", "X-Agent-Box": "1" };
  // The controller files hosts by boxd's controller ID, which can differ from the machine ID.
  if (S.cloud && host) headers["X-Agent-Box-Host"] = S.machines.get(host)?.controllerId || host;
  const r = await request(path, { method: "POST", body: JSON.stringify(body || {}), headers });
  if (S.cloud && r.status === 202 && r.body?.status === "queued" && typeof r.body.id === "string") {
    const got = await command(r.body.id);
    if (host && got.status >= 200 && got.status <= 299) held.set(host, clock.now());
    return answer(got.status, got.body);
  }
  return answer(r.status, r.body);
}

// The controller lets a control nobody collected expire a minute after it queued it. The page asks 5s
// longer, so the controller is the one to say so.
const COMMAND_WAIT_MS = 65000;
const COMMAND_POLL_MS = 1000;
const NO_ANSWER = "The host didn't answer, so nothing was done. It may be asleep or off.";
const UNSURE = "The host hasn't said how that went. Look again in a minute.";

// The host's reply to a queued control: { status, body }, as boxd answered it.
async function command(id) {
  const until = Date.now() + COMMAND_WAIT_MS;
  // Once the host has taken the control, or an ask went unanswered, the page can't say nothing was done.
  let unsure = false;
  while (Date.now() < until) {
    await new Promise((ok) => setTimeout(ok, COMMAND_POLL_MS));
    let c;
    try {
      c = await api("/api/commands/" + encodeURIComponent(id));
    } catch (e) {
      if (e.code === "signed-out" || (e.status !== 0 && e.status < 500)) throw e;
      unsure = true;
      continue;
    }
    if (c?.status === "done") return { status: c.result?.status || 0, body: c.result?.body ?? null };
    if (c?.status === "expired") throw new ApiError(0, "expired", NO_ANSWER);
    if (c?.status !== "queued") unsure = true;
  }
  throw new ApiError(0, "expired", unsure ? UNSURE : NO_ANSWER);
}

function applyUpdates(info) {
  const at = info?.checkedAt;
  const last = S.updates?.checkedAt;
  // Snapshots and check results carry UTC timestamps from boxd. Drop the trailing Z so whole
  // seconds sort before fractional seconds, and keep precision past milliseconds.
  if (at && (!last || at.slice(0, -1) > last.slice(0, -1))) S.updates = info;
}

// On Cloudflare a control's reply is newer than the controller's copy of its host, which the host
// sends at most every 15s (#352). Until a copy comes that the controller got after the reply, the
// page keeps what it shows of that host: else a deleted box would come back for a few seconds, and
// a mode switch would show the old mode. held: machine ID → when a reply that did something came,
// on the controller's clock, which seenAt is on too. A copy counts once it is HOLD_MS past that:
// boxd sees a deleted box gone only at its next scan (PollEvery, 3s), so a push just after the
// reply can still list it. What the controller says of the host itself (seenAt, stale) is always
// taken, so a host that stops reporting after a control still turns stale.
const held = new Map();
const HOLD_MS = 5000;

function keepHeld(st) {
  let { machines = [], boxes = [], jobs = [] } = st;
  for (const [id, at] of held) {
    const m = machines.find((x) => x.id === id);
    if (!m || !(Date.parse(m.seenAt) <= at + HOLD_MS)) {
      held.delete(id);
      continue;
    }
    const mine = S.machines.get(id);
    if (mine) machines = machines.map((x) => (x.id === id ? { ...mine, seenAt: x.seenAt, stale: x.stale, controllerId: x.controllerId } : x));
    boxes = [...boxes.filter((b) => b.machine !== id), ...[...S.boxes.values()].filter((b) => b.machine === id)];
    jobs = [...jobs.filter((j) => j.machine !== id), ...[...S.jobs.values()].filter((j) => j.machine === id)];
  }
  return { machines, boxes, jobs };
}

function applyState(st) {
  clock.skew = Date.parse(st.now) - Date.now();
  const { machines, boxes, jobs } = st.source === "controller" ? keepHeld(st) : { machines: st.machines || [], boxes: st.boxes || [], jobs: st.jobs || [] };
  S.machines = new Map(machines.map((m) => [m.id, m]));
  S.boxes = new Map(boxes.map((b) => [b.machine + "/" + b.name, b]));
  S.jobs = new Map(jobs.map((j) => [j.key, j]));
  applyUpdates(st.updates);
  S.cloud = st.source === "controller";
  applyCloud(st);
  const before = (saved) => S.cloud && Date.parse(st.now) <= Date.parse(saved);
  applyFleet(st, before(S.offSaved), before(S.limitsSaved));
  S.asks = st.asks || [];
  S.gen++;
  S.conn = "live";
}

// What box reported of each cloud host, and what the controller counts there for every laptop
// (dash.CloudSpend, #874), by the host's ID. The controller's spend, cap and jobs replace box's.
let reported = [];
let counted = {};

function countCloud() {
  S.cloudHosts = new Map(reported.map((c) => {
    const n = counted[cloudID(c)];
    if (!n) return [c.name, c];
    const budget = { ...c.budget, month: n.month, spentUSD: n.spentUSD, runningUSD: n.runningUSD, capUSD: n.capUSD };
    return [c.name, { ...c, counted: true, budget, running: n.running, maxConcurrent: n.maxConcurrent, spentAdjust: { month: n.month, usd: n.adjustUSD } }];
  }));
}

// The cloud fields of a state, an EventCloud or POST /api/cloud/pause's reply (dash.CloudState).
function applyCloud(c) {
  reported = c.cloud || [];
  S.overflow = new Map((c.overflow || []).map((o) => [o.id, o]));
  countCloud();
  S.cloudPaused = !!c.cloudPaused;
  S.controller = c.controller || null;
}

// The controller's tier list, hosts off, cloud limits and queue, of a state or an EventFleet (dash.FleetState). boxd's
// come in order, so each is taken. A poll answered on Cloudflare before a save and read after it has
// them as they were: keep what was saved.
function applyFleet(f, oldOff = false, oldLimits = false) {
  const oldOrder = S.cloud && S.priorities?.at && f.priorities && !(Date.parse(f.priorities.at) > Date.parse(S.priorities.at));
  if (!S.orderSaving && !oldOrder) S.priorities = f.priorities || null;
  if (!oldOff) S.hostsOff = f.hostsOff || {};
  if (!oldLimits) S.hostLimits = f.hostLimits || {};
  S.fleetQueue = f.fleetQueue || [];
  counted = f.cloudSpend || {};
  countCloud();
}

let es = null;
let retryTimer = 0;

async function start() {
  clearTimeout(retryTimer);
  try {
    applyState(await api("/api/state"));
    S.refused = null;
    changed();
    if (S.cloud) poll();
    else openStream();
  } catch (e) {
    // A first ask the controller refused (Access not set up, a sign-in it doesn't accept) still
    // says it is the controller: its error envelope, or Access's redirect.
    if (e.cloud) S.cloud = true;
    if (!S.cloud) return down();
    if (!S.machines.size) {
      S.refused = e;
      return down();
    }
    S.conn = "lagging";
    changed();
    poll();
  }
}

// The controller's next ask, while the tab is visible.
function poll() {
  clearTimeout(retryTimer);
  if (!document.hidden) retryTimer = setTimeout(start, POLL_MS);
}

document.addEventListener("visibilitychange", () => {
  if (!S.cloud) return;
  if (document.hidden) clearTimeout(retryTimer);
  else start();
});

function down() {
  es?.close();
  es = null;
  S.conn = "down";
  S.nextTry = Date.now() + RETRY_MS;
  changed();
  clearTimeout(retryTimer);
  retryTimer = setTimeout(start, RETRY_MS);
}

function retryNow() {
  S.conn = "loading";
  changed();
  start();
}

function openStream() {
  es?.close();
  es = new EventSource("/api/events");
  const on = (name, fn) =>
    es.addEventListener(name, (e) => {
      let data;
      try {
        data = JSON.parse(e.data);
      } catch {
        return;
      }
      fn(data);
      changed();
    });
  on("state", applyState);
  on("machine", (m) => S.machines.set(m.id, m));
  on("box", (b) => S.boxes.set(b.machine + "/" + b.name, b));
  on("box-gone", (b) => S.boxes.delete(b.machine + "/" + b.name));
  on("job", (j) => S.jobs.set(j.key, j));
  on("job-gone", (j) => S.jobs.delete(j.key));
  on("updates", applyUpdates);
  on("cloud", applyCloud);
  on("fleet", (f) => applyFleet(f));
  on("asks", (a) => (S.asks = a || []));
  // On a drop the page starts over from the state, after a breath, so a stream that keeps
  // failing doesn't spin.
  es.onerror = () => {
    es?.close();
    es = null;
    clearTimeout(retryTimer);
    retryTimer = setTimeout(start, 1500);
  };
}

let toastTimer = 0;
function toast(text, bad = false) {
  S.toast = { text, bad };
  onToast();
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => {
    S.toast = null;
    onToast();
  }, 5000);
}

function jobsOf(pred = () => true) {
  return [...S.jobs.values()].filter(pred).sort((a, b) => Date.parse(b.startedAt) - Date.parse(a.startedAt));
}

function machineOf(id) {
  return S.machines.get(id);
}

// A machine as a control's reply has it. boxd doesn't know what the controller adds (seenAt, stale,
// controllerId), so on Cloudflare those stay as the controller last said them: without its
// controllerId the next control would name the wrong host.
function setMachine(m) {
  if (!m?.id) return;
  const old = S.machines.get(m.id);
  S.machines.set(m.id, S.cloud && old ? { ...m, seenAt: old.seenAt, stale: old.stale, controllerId: old.controllerId } : m);
}

function boxOf(machine, name) {
  return S.boxes.get(machine + "/" + name);
}

// When what the page shows of m was true: now from boxd, and from the controller when the host last
// reported (seenAt). A host's own times, such as the tray's heartbeat, are judged at that moment,
// so a host the controller last heard from minutes ago shows as it was then, not as broken.
function heardAt(m) {
  return m.seenAt ? Date.parse(m.seenAt) : clock.now();
}

function trayAlive(m) {
  return !!m.trayLastSeen && heardAt(m) - Date.parse(m.trayLastSeen) < TRAY_STALE_MS;
}

// A host where no tray can run (dash.Machine.noTray: boxd isn't in WSL), as a Linux server set up
// with provision/setup-host.sh, which stays in the mode it was given (#379). The page says the mode
// is fixed there, rather than that nothing enforces it, and offers no mode switch. A PC whose tray
// stopped or never started still warns.
function noTray(m) {
  return !!m.noTray;
}
