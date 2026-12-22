// Building elements and formatting what they show. h makes elements from tags, attributes and
// text only, as Murmur's does, so nothing an agent wrote (a reason, a command, a log) can become
// markup: kids that are strings become text nodes.

export { h, s, icon, clock, ago, until, dur, bytes, pct, stamp, hhmm, shortRepo, plural, timeEl, tickTimes };

const NS = "http://www.w3.org/2000/svg";

function build(el, props, kids) {
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.setAttribute("class", v);
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? "" : String(v));
  }
  for (const kid of kids.flat(Infinity)) {
    if (kid == null || kid === false || kid === "") continue;
    el.append(kid instanceof Node ? kid : String(kid));
  }
  return el;
}

function h(tag, props, ...kids) {
  return build(document.createElement(tag), props, kids);
}

function s(tag, props, ...kids) {
  return build(document.createElementNS(NS, tag), props, kids);
}

// Icons from Lucide (ISC; see THIRD_PARTY_NOTICES), drawn at T3 Code's 1.75 stroke, as Murmur's.
const shapes = {
  grid: [["rect", { x: 3, y: 3, width: 7, height: 7, rx: 1 }], ["rect", { x: 14, y: 3, width: 7, height: 7, rx: 1 }], ["rect", { x: 14, y: 14, width: 7, height: 7, rx: 1 }], ["rect", { x: 3, y: 14, width: 7, height: 7, rx: 1 }]],
  box: [["path", { d: "M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z" }], ["path", { d: "m3.3 7 8.7 5 8.7-5" }], ["path", { d: "M12 22V12" }]],
  list: [["path", { d: "M3 6h.01M3 12h.01M3 18h.01M8 6h13M8 12h13M8 18h13" }]],
  chart: [["path", { d: "M3 3v16a2 2 0 0 0 2 2h16" }], ["path", { d: "M18 17V9M13 17V5M8 17v-3" }]],
  clock: [["circle", { cx: 12, cy: 12, r: 9 }], ["path", { d: "M12 7v5l3 2" }]],
  search: [["circle", { cx: 11, cy: 11, r: 8 }], ["path", { d: "m21 21-4.3-4.3" }]],
  x: [["path", { d: "M18 6 6 18" }], ["path", { d: "m6 6 12 12" }]],
  retry: [["path", { d: "M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8" }], ["path", { d: "M21 3v5h-5" }]],
  branch: [["path", { d: "M15 6a9 9 0 0 0-9 9V3" }], ["circle", { cx: 18, cy: 6, r: 3 }], ["circle", { cx: 6, cy: 18, r: 3 }]],
  cloud: [["path", { d: "M17.5 19H9a7 7 0 1 1 6.71-9h1.79a4.5 4.5 0 1 1 0 9Z" }]],
  pause: [["rect", { x: 6, y: 4, width: 4, height: 16, rx: 1 }], ["rect", { x: 14, y: 4, width: 4, height: 16, rx: 1 }]],
  play: [["path", { d: "M6 4v16l14-8z" }]],
  monitor: [["rect", { x: 2, y: 3, width: 20, height: 14, rx: 2 }], ["path", { d: "M8 21h8M12 17v4" }]],
  offline: [["path", { d: "M12 20h.01M8.5 16.43a5 5 0 0 1 7 0M5 12.86a10 10 0 0 1 5.17-2.69M19 12.86a10 10 0 0 0-2-1.52M2 8.82a15 15 0 0 1 4.18-2.64M22 8.82a15 15 0 0 0-11.29-3.76" }], ["path", { d: "m2 2 20 20" }]],
  alert: [["path", { d: "m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3" }], ["path", { d: "M12 9v4M12 17h.01" }]],
  menu: [["path", { d: "M4 6h16M4 12h16M4 18h16" }]],
  back: [["path", { d: "m12 19-7-7 7-7" }], ["path", { d: "M19 12H5" }]],
  user: [["circle", { cx: 12, cy: 8, r: 4 }], ["path", { d: "M20 21a8 8 0 0 0-16 0" }]],
  hourglass: [["path", { d: "M5 22h14M5 2h14" }], ["path", { d: "M17 22v-4.172a2 2 0 0 0-.586-1.414L12 12l-4.414 4.414A2 2 0 0 0 7 17.828V22" }], ["path", { d: "M7 2v4.172a2 2 0 0 0 .586 1.414L12 12l4.414-4.414A2 2 0 0 0 17 6.172V2" }]],
  chevron: [["path", { d: "m9 18 6-6-6-6" }]],
  gear: [["path", { d: "M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z" }], ["circle", { cx: 12, cy: 12, r: 3 }]],
  plus: [["path", { d: "M5 12h14M12 5v14" }]],
  up: [["path", { d: "m18 15-6-6-6 6" }]],
  down: [["path", { d: "m6 9 6 6 6-6" }]],
  grip: [["path", { d: "M9 5h.01M9 12h.01M9 19h.01M15 5h.01M15 12h.01M15 19h.01" }]],
  folder: [["path", { d: "M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z" }]],
  file: [["path", { d: "M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z" }], ["path", { d: "M14 2v4a2 2 0 0 0 2 2h4" }]],
  download: [["path", { d: "M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" }], ["path", { d: "m7 10 5 5 5-5" }], ["path", { d: "M12 15V3" }]],
  pencil: [["path", { d: "M21.17 6.81a1 1 0 0 0-3.98-3.98L3.84 16.17a2 2 0 0 0-.5.83l-1.32 4.35a.5.5 0 0 0 .62.62l4.35-1.32a2 2 0 0 0 .83-.5z" }], ["path", { d: "m15 5 4 4" }]],
  front: [["path", { d: "M5 3h14" }], ["path", { d: "m18 13-6-6-6 6" }], ["path", { d: "M12 7v14" }]],
};

// Each redraw makes every icon again, so each is built once and copied after.
const icons = new Map();
function icon(name, cls = "") {
  let svg = icons.get(name);
  if (!svg) {
    svg = s("svg", { viewBox: "0 0 24 24", fill: "none", stroke: "currentColor", "stroke-width": 1.75, "stroke-linecap": "round", "stroke-linejoin": "round", "aria-hidden": "true" }, shapes[name].map(([t, a]) => s(t, a)));
    icons.set(name, svg);
  }
  const el = svg.cloneNode(true);
  el.setAttribute("class", ("icon " + cls).trim());
  return el;
}

// Time. The server's clock is the one that counts: clock.skew is its now minus ours, set from
// each state.
const clock = { skew: 0, now: () => Date.now() + clock.skew };

function agoMs(ms, now = clock.now()) {
  const sec = Math.max(0, (now - ms) / 1000);
  if (sec < 45) return "just now";
  if (sec < 3600) return Math.round(sec / 60) + "m ago";
  if (sec < 86400) return Math.floor(sec / 3600) + "h ago";
  return Math.floor(sec / 86400) + "d ago";
}

function ago(t) {
  return agoMs(Date.parse(t));
}

function untilMs(ms, now = clock.now()) {
  const sec = (ms - now) / 1000;
  if (sec <= 0) return "expired";
  return "in " + dur(sec);
}

function until(t) {
  return untilMs(Date.parse(t));
}

// A box's expiry: "expires in 2h 05m", then "expired 3m ago" once it is due. A box can outlive it
// for a while: the reaper is about to delete it, or on Cloudflare the host hasn't reported since.
function expiresMs(ms, now = clock.now()) {
  return ms > now ? "expires " + untilMs(ms, now) : "expired " + agoMs(ms, now);
}

function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  if (sec < 60) return sec + "s";
  const m = Math.floor(sec / 60);
  if (m < 60) return m + "m " + String(sec % 60).padStart(2, "0") + "s";
  const hr = Math.floor(m / 60);
  if (hr < 48) return hr + "h " + String(m % 60).padStart(2, "0") + "m";
  return Math.floor(hr / 24) + "d " + (hr % 24) + "h";
}

// A time that moves on by itself ("3m ago", "in 2h", a running job's "6m 12s"): the ticker
// rewrites only these spans each second, so nothing else is redrawn for the clock's sake.
function fmtTimeMs(kind, ms, now = clock.now()) {
  if (kind === "ago") return agoMs(ms, now);
  if (kind === "until") return untilMs(ms, now);
  if (kind === "expires") return expiresMs(ms, now);
  return dur((now - ms) / 1000);
}

function timeEl(kind, t, pre = "", post = "") {
  const ms = Date.parse(t);
  return h("span", { "data-time": kind, "data-t": t, "data-ms": String(ms), "data-pre": pre, "data-post": post, title: stamp(ms) }, pre + fmtTimeMs(kind, ms) + post);
}

function tickTimes(root) {
  const now = clock.now();
  for (const el of root.querySelectorAll("[data-time]")) {
    const ms = el._tMs ?? (el._tMs = el.dataset.ms != null ? Number(el.dataset.ms) : Date.parse(el.dataset.t));
    const text = el.dataset.pre + fmtTimeMs(el.dataset.time, ms, now) + el.dataset.post;
    if (el.textContent !== text) el.textContent = text;
  }
  // Something that shows from a time on, such as a queued job's nudged badge.
  for (const el of root.querySelectorAll("[data-show-after]")) {
    const ms = el._afterMs ?? (el._afterMs = Date.parse(el.dataset.showAfter));
    const hide = now < ms;
    if (el.hidden !== hide) el.hidden = hide;
  }
}

const stampFmt = new Intl.DateTimeFormat(undefined, { weekday: "short", month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });

function stamp(t) {
  const d = t instanceof Date ? t : new Date(t);
  return Number.isNaN(d.getTime()) ? "Invalid Date" : stampFmt.format(d);
}

// A time of day, "16:02", for a time today; the stamp for one before.
function hhmm(t) {
  const d = t instanceof Date ? t : new Date(t);
  if (Number.isNaN(d.getTime())) return "Invalid Date";
  if (d.toDateString() !== new Date(clock.now()).toDateString()) return stampFmt.format(d);
  return timeFmt.format(d);
}

function bytes(n) {
  const gib = n / 2 ** 30;
  if (gib >= 1) return (gib >= 100 ? gib.toFixed(0) : gib.toFixed(1)) + " GiB";
  return Math.round(n / 2 ** 20) + " MiB";
}

function pct(a, b) {
  return b > 0 ? Math.min(100, Math.max(0, (a / b) * 100)) : 0;
}

function shortRepo(url) {
  return (url || "").replace(/\/+$/, "").replace(/\.git$/, "").split("/").pop() || "(no repo)";
}

function plural(n, word, many = word + "s") {
  return n + " " + (n === 1 ? word : many);
}
