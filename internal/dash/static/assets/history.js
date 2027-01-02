// History: charts over a day (hourly buckets) or a week (daily ones), drawn in plain SVG. Each
// chart is one job: columns for counts over time, a line for memory, bars for totals, and a strip
// for the mode timeline. Series colors are the reference palette's slots in a fixed order;
// results wear the status colors. Every mark has a tooltip (tip.js), shown on hover, focus and tap,
// and every chart with two or more series a legend, so nothing rests on color alone.

import { h, s, dur, bytes, stamp } from "./dom.js";
import { S, api, changed } from "./store.js";
import { empty, modeLabel, jobsHref, MODE_HINTS, RESULT_HINTS } from "./views.js";
import { rove, hint } from "./tip.js";
import { runTimesTable, runTimesPlot, sizeUseTable, phaseTable, boxTimeBars, RUN_BY, RUN_VIEWS, RUN_SCALES, SIZES, SIZE_COLORS } from "./usage.js";

export { history };

const H = { range: "day", by: "byResult", view: "plot", scale: "log", data: {}, loading: {}, error: {}, at: {} };

const RESULT_COLORS = { pass: "var(--success)", fail: "var(--destructive)", cancelled: "var(--muted-foreground)", lost: "var(--warning)" };
const KINDS = ["go-test", "go-build", "js-test", "py-test", "gradle", "build", "gpu", "other"];
const slot = (i) => "var(--s" + (i < 0 ? 8 : (i % 8) + 1) + ")"; // -1, a kind the table lacks, is drawn as other; there is no --s6
const MODE_COLORS = { full: "var(--mode-full)", shared: "var(--mode-shared)", mypc: "var(--mode-mypc)" }; // as on every page
const WHY = { mypc: "My PC", full: "caps full", "gpu-busy": "GPU busy" };

async function load(range, force) {
  if (!force && H.data[range] && Date.now() - H.at[range] < 60000) return;
  if (H.loading[range]) return;
  H.loading[range] = true;
  H.error[range] = "";
  changed();
  try {
    H.data[range] = await api("/api/history?range=" + range);
    H.at[range] = Date.now();
  } catch (e) {
    H.error[range] = e.message;
  }
  H.loading[range] = false;
  changed();
}

// Charts are drawn at the width they are shown at, so their 10px labels stay 10px: W is set before
// each chart is made, from the page's width.
let W = 640;
const sized = (w, make) => ((W = Math.max(260, Math.floor(w))), make());

// A mark's tooltip text, for tip.js and, as one line, for screen readers. rove makes the first
// mark of each chart its tab stop.
const tip = (text, props) => ({ ...props, tabindex: -1, "data-tip": text, "aria-label": text.replace(/\n/g, "; ") });

function label(b, range) {
  const d = new Date(b.start);
  if (range === "day") return d.toLocaleTimeString(undefined, { hour: "numeric" });
  // A week's and a month's days are UTC days.
  return d.toLocaleDateString(undefined, range === "week" ? { weekday: "short", day: "numeric", timeZone: "UTC" } : { month: "short", day: "numeric", timeZone: "UTC" });
}

const STEP = { day: 3600e3, week: 86400e3, month: 86400e3 };
const PREV = { day: "the day before", week: "the week before", month: "the 30 days before" };

// The charts count the PC's own jobs, not the cloud hosts' (#846), so their links to Jobs name it.
const pc = () => [...S.machines.keys()][0] || "";

// A link to Jobs for the jobs that started in bucket b (#292).
function spanOf(b, range) {
  return { machine: pc(), since: new Date(b.start).toISOString(), until: new Date(Date.parse(b.start) + STEP[range]).toISOString() };
}
// A mark that opens Jobs: a click or Enter goes to href. A tap shows the mark's numbers first
// (tip.js), as every other mark's does; a second tap on it opens its jobs. A tap anywhere else
// disarms it, so a later tap on it shows its numbers again.
document.addEventListener("pointerdown", (e) => {
  for (const o of document.querySelectorAll("[data-armed]")) if (o !== e.target) o.removeAttribute("data-armed");
});
const go = (href) => ({
  class: "hit go",
  role: "link",
  onclick: (e) => {
    const m = e.currentTarget;
    if (e.pointerType === "touch" && !m.hasAttribute("data-armed")) {
      document.querySelectorAll("[data-armed]").forEach((o) => o.removeAttribute("data-armed"));
      m.setAttribute("data-armed", "");
      return;
    }
    location.hash = href;
  },
  onkeydown: (e) => e.key === "Enter" && (location.hash = href),
});

function sum(o) {
  return Object.values(o || {}).reduce((a, b) => a + b, 0);
}

function nice(max) {
  if (max <= 0) return 1;
  const p = 10 ** Math.floor(Math.log10(max));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= max) return m * p;
  return 10 * p;
}

// Stacked columns, one per bucket; keys in a fixed order so a color always means one thing.
// With link, each column opens Jobs: link(b) gives its filters.
function columns(buckets, range, get, keys, color, fmt = String, height = 150, link = null) {
  const top = 8, bottom = 18, left = 30;
  const plotH = height - top - bottom;
  const max = nice(Math.max(0, ...buckets.map((b) => keys.reduce((a, k) => a + (get(b)[k] || 0), 0))));
  const step = (W - left) / buckets.length;
  const bw = Math.max(2, Math.min(28, step * 0.62));
  const kids = [];
  for (const f of [0, 0.5, 1]) {
    const y = top + plotH * (1 - f);
    kids.push(s("line", { class: "axis", x1: left, x2: W, y1: y, y2: y }), s("text", { x: left - 6, y: y + 3, "text-anchor": "end" }, fmt(max * f)));
  }
  const every = Math.ceil(buckets.length / (range === "day" ? 6 : 7));
  buckets.forEach((b, i) => {
    const x = left + step * i + (step - bw) / 2;
    let y = top + plotH;
    const vals = get(b);
    const lines = [label(b, range)];
    keys.forEach((k, ki) => {
      const v = vals[k] || 0;
      if (!v) return;
      lines.push(k + ": " + fmt(v));
      const hgt = (v / max) * plotH;
      // A 2px gap between stacked segments, in the surface's color, keeps them apart.
      kids.push(s("rect", { x, y: y - hgt + 1, width: bw, height: Math.max(1, hgt - 2), rx: 2, fill: color(k, ki) }));
      y -= hgt;
    });
    if (i % every === 0) kids.push(s("text", { x: x + bw / 2, y: height - 4, "text-anchor": "middle" }, label(b, range)));
    const any = lines.length > 1;
    const props = link && any ? go(jobsHref(link(b))) : { class: "hit" };
    kids.push(s("rect", tip(any ? lines.join("\n") + (link ? "\nOpen these jobs" : "") : lines[0] + ": none", { ...props, x: left + step * i, y: top, width: step, height: plotH })));
  });
  return rove(s("svg", { viewBox: `0 0 ${W} ${height}`, role: "group" }, kids));
}

// A legend entry with a hint (about) explains its word, for someone who hasn't read the docs.
function legend(keys, color, name = (k) => k, about = () => null) {
  return h("div", { class: "legend" }, keys.map((k, i) => h("span", about(k) ? hint(about(k), {}, true) : null, h("i", { "data-bg": color(k, i) }), name(k))));
}

const SIZE_HINTS = {
  mini: "Hours mini boxes existed: the smallest size, one CPU, for quick jobs.",
  small: "Hours small boxes existed: for light runs.",
  medium: "Hours medium boxes existed: the default size.",
  large: "Hours large boxes existed: for big test suites and builds.",
  gpu: "Hours boxes of the gpu size existed. A GPU box of another size counts under that size.",
};
const REFUSED_HINT = "Runs box turned away: it exited 75 and nothing started, because of My PC, no room under the limits, or the GPU in use.";
const QUEUED_HINT = "Runs that waited in the queue for room, counted when they joined it. They start by themselves once their size fits.";

// Memory in use: a 2px line over a faint area. Use mostly sits far under the cap, so the scale
// is set by use (the larger of its peak x 1.25 and half the cap), with a gridline and label at
// each GiB step; the cap is a dashed line when it fits under the top, else a note in the corner.
function memory(buckets, range) {
  const height = 150, top = 8, bottom = 18, left = 36;
  const plotH = height - top - bottom;
  const GiB = 2 ** 30;
  const cap = Math.max(...buckets.map((b) => b.memCap), 1);
  const peak = Math.max(0, ...buckets.map((b) => b.memUsed));
  const max = Math.max(peak * 1.25, cap / 2);
  // Gridlines at a round number of GiB, at most five of them.
  const stepGiB = [0.5, 1, 2, 4, 8, 16, 32].find((g) => max / (g * GiB) <= 5) || 64;
  const step = (W - left) / buckets.length;
  const x = (i) => left + step * i + step / 2;
  const y = (v) => top + plotH * (1 - v / max);
  // A bucket without samples is a gap in the line, not a fall to 0.
  const has = (b) => b.memSamples !== 0;
  const runs = [];
  buckets.forEach((b, i) => {
    if (!has(b)) return;
    if (i === 0 || !has(buckets[i - 1])) runs.push([]);
    runs[runs.length - 1].push(i);
  });
  const gib = (v) => (v / GiB).toFixed(v % GiB ? 1 : 0) + "G";
  const kids = [];
  for (let v = 0; v <= max + 1; v += stepGiB * GiB) {
    kids.push(s("line", { class: "axis", x1: left, x2: W, y1: y(v), y2: y(v) }), s("text", { x: left - 6, y: y(v) + 3, "text-anchor": "end" }, v ? gib(v) : "0"));
  }
  if (cap <= max) {
    kids.push(s("line", tip("Cap: " + bytes(cap), { class: "mark", x1: left, x2: W, y1: y(cap), y2: y(cap), stroke: "var(--destructive-foreground)", "stroke-dasharray": "4 4", "stroke-width": 1 })));
  } else {
    kids.push(s("text", { x: W, y: top + 2, "text-anchor": "end" }, "cap " + bytes(cap) + " ↑"));
  }
  for (const run of runs) {
    const pts = run.map((i) => x(i).toFixed(1) + "," + y(buckets[i].memUsed).toFixed(1));
    const a = x(run[0]).toFixed(1), z = x(run[run.length - 1]).toFixed(1);
    kids.push(
      s("polygon", { points: [a + "," + (top + plotH), ...pts, z + "," + (top + plotH)].join(" "), fill: "var(--s1)", "fill-opacity": 0.14 }),
      run.length > 1 ? s("polyline", { points: pts.join(" "), fill: "none", stroke: "var(--s1)", "stroke-width": 2, "stroke-linejoin": "round" }) : s("circle", { cx: a, cy: y(buckets[run[0]].memUsed).toFixed(1), r: 2, fill: "var(--s1)" }),
    );
  }
  const every = Math.ceil(buckets.length / (range === "day" ? 6 : 7));
  buckets.forEach((b, i) => {
    if (i % every === 0) kids.push(s("text", { x: x(i), y: height - 4, "text-anchor": "middle" }, label(b, range)));
    kids.push(s("rect", tip(label(b, range) + ": " + (has(b) ? bytes(b.memUsed) + " of " + bytes(b.memCap) : "no samples"), { class: "hit", x: left + step * i, y: top, width: step, height: plotH })));
  });
  return rove(s("svg", { viewBox: `0 0 ${W} ${height}`, role: "group", "aria-label": "Memory in use against the cap" }, kids));
}

// The mode timeline: a strip of the mode, and under it the runs turned away and the runs queued in
// each bucket, so it is plain what My PC costs agents.
function timeline(d, range) {
  const buckets = d.buckets;
  const t0 = Date.parse(buckets[0].start);
  const span = (range === "day" ? 3600e3 : 86400e3) * buckets.length;
  const left = 52;
  const x = (t) => left + ((Math.min(Math.max(t, t0), t0 + span) - t0) / span) * (W - left);
  const kids = [s("text", { x: left - 6, y: 19, "text-anchor": "end" }, "mode")];
  // Each row's marks in a group of their own, so the arrow keys move along a row and up and down
  // between rows (tip.js).
  const segs = [], refusedHits = [], queuedHits = [];
  for (const seg of d.segments || []) {
    const a = x(Date.parse(seg.start)), b = x(Date.parse(seg.end));
    if (b - a < 0.5) continue;
    segs.push(s("rect", tip(modeLabel(seg.mode) + "\n" + stamp(seg.start) + " – " + stamp(seg.end) + " (" + dur((Date.parse(seg.end) - Date.parse(seg.start)) / 1000) + ")", { class: "mark", x: a + 1, y: 8, width: Math.max(1, b - a - 2), height: 16, rx: 3, fill: MODE_COLORS[seg.mode] })));
  }
  kids.push(s("g", { class: "row" }, segs));
  const max = Math.max(1, ...buckets.map((b) => sum(b.refusals.byWhy)));
  const step = (W - left) / buckets.length;
  kids.push(s("text", { x: left - 6, y: 52, "text-anchor": "end" }, "refused"), s("line", { class: "axis", x1: left, x2: W, y1: 62, y2: 62 }));
  buckets.forEach((b, i) => {
    const n = sum(b.refusals.byWhy);
    const bx = left + step * i + step * 0.2;
    if (n) kids.push(s("rect", { x: bx, y: 62 - (n / max) * 26, width: Math.max(2, step * 0.6), height: (n / max) * 26, rx: 2, fill: "var(--s8)" }));
    const why = Object.entries(b.refusals.byWhy || {}).map(([k, v]) => v + " " + (WHY[k] || k));
    refusedHits.push(s("rect", tip(label(b, range) + ": " + (n ? n + " refused (" + why.join(", ") + ")" : "none refused"), { class: "hit", x: left + step * i, y: 32, width: step, height: 30 })));
  });
  kids.push(s("g", { class: "row" }, refusedHits));
  // Runs queued, counted when they were queued; a bucket's tooltip also gives the waits of the
  // queued runs that started in it.
  const qmax = Math.max(1, ...buckets.map((b) => b.queued?.jobs || 0));
  kids.push(s("text", { x: left - 6, y: 90, "text-anchor": "end" }, "queued"), s("line", { class: "axis", x1: left, x2: W, y1: 100, y2: 100 }));
  buckets.forEach((b, i) => {
    const q = b.queued || {};
    const n = q.jobs || 0;
    const bx = left + step * i + step * 0.2;
    if (n) kids.push(s("rect", { x: bx, y: 100 - (n / qmax) * 26, width: Math.max(2, step * 0.6), height: (n / qmax) * 26, rx: 2, fill: "var(--s7)" }));
    const lines = [label(b, range) + ": " + (n ? n + " queued" : "none queued")];
    if (q.started) lines.push(q.started + " started; waited " + cdur(q.medianWaitSeconds) + " p50, " + cdur(q.p90WaitSeconds) + " p90");
    queuedHits.push(s("rect", tip(lines.join("\n"), { class: "hit", x: left + step * i, y: 70, width: step, height: 30 })));
  });
  kids.push(s("g", { class: "row" }, queuedHits));
  const every = Math.ceil(buckets.length / (range === "day" ? 6 : 7));
  buckets.forEach((b, i) => i % every === 0 && kids.push(s("text", { x: left + step * i + step / 2, y: 116, "text-anchor": "middle" }, label(b, range))));
  return rove(s("svg", { viewBox: `0 0 ${W} 120`, role: "group", "aria-label": "Mode timeline, refused runs and queued runs" }, kids));
}

// Totals as horizontal bars, biggest first, labelled with their value. With filter, each bar
// with a name links to Jobs filtered to it and to the range (filter(k) gives the filters, and
// what the link says).
function hbars(entries, color, fmt = String, limit = 6, emptyLabel = "", filter = null) {
  entries = entries.filter(([, v]) => v > 0).sort((a, b) => b[1] - a[1]);
  if (!entries.length) return h("p", { class: "row-empty" }, "Nothing in this range.");
  const max = entries[0][1];
  return rove(
    h(
      "div",
      { class: "hbars" },
      entries.slice(0, limit).map(([k, v], i) => {
        const name = k || emptyLabel || "(none)";
        const link = filter && k && filter(k);
        const props = link ? { class: "hbar", href: jobsHref(link.f) } : { class: "hbar", role: "img" };
        return h(link ? "a" : "div", tip(name + ": " + fmt(v) + (link ? "\n" + link.say : ""), props), h("span", { class: "truncate" }, name), h("div", { class: "bar" }, h("i", { "data-w": (v / max) * 100, "data-bg": color(k, i) })), h("span", { class: "val" }, fmt(v)));
      }),
    ),
  );
}

function totals(buckets, get) {
  const out = {};
  for (const b of buckets) for (const [k, v] of Object.entries(get(b) || {})) out[k] = (out[k] || 0) + v;
  return out;
}

// A wait in one unit, for scanning: 45s, 14m, 1.5h.
function cdur(x) {
  x = Math.round(x || 0);
  if (x < 60) return x + "s";
  const m = Math.round(x / 60);
  return m < 60 ? m + "m" : (m / 60).toFixed(1).replace(/\.0$/, "") + "h";
}

// The queued tile's strip: a solid bar to the median wait, a faint one on to p90, each end labelled.
function waitStrip(p50, p90) {
  const w = 200, max = Math.max(p90, 1) * 1.08;
  const x50 = (p50 / max) * w, x90 = (p90 / max) * w;
  return s("svg", { class: "wait-strip", viewBox: `0 0 ${w} 40`, role: "img", "aria-label": "Queue wait: p50 " + cdur(p50) + ", p90 " + cdur(p90) },
    s("text", { class: "ws-v", x: 0, y: 14 }, cdur(p50), s("tspan", { class: "ws-k" }, " p50")),
    s("text", { class: "ws-v ws-90", x: w, y: 14, "text-anchor": "end" }, cdur(p90), s("tspan", { class: "ws-k" }, " p90")),
    s("rect", { x: 0, y: 24, width: w, height: 8, rx: 4, fill: "var(--muted)" }),
    s("rect", { x: 0, y: 24, width: Math.max(8, x90), height: 8, rx: 4, fill: "var(--s7)", "fill-opacity": 0.35 }),
    s("rect", { x: 0, y: 24, width: Math.max(8, x50), height: 8, rx: 4, fill: "var(--s7)" }),
  );
}

// Queue wait per bucket: a solid column to the median, a faint cap on to p90, so a tall faint
// part is a long tail. Empty buckets had no queued run start.
function waitColumns(buckets, range, height = 150) {
  const top = 8, bottom = 18, left = 34;
  const plotH = height - top - bottom;
  const q = (b) => b.queued || {};
  const top90 = Math.max(60, ...buckets.map((b) => q(b).p90WaitSeconds || 0));
  const tick = [30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 14400].find((t) => top90 / t <= 4) || 28800;
  const max = Math.ceil(top90 / tick) * tick;
  const step = (W - left) / buckets.length;
  const bw = Math.max(2, Math.min(28, step * 0.62));
  const kids = [];
  for (let v = 0; v <= max; v += tick) {
    const y = top + plotH * (1 - v / max);
    kids.push(s("line", { class: "axis", x1: left, x2: W, y1: y, y2: y }), s("text", { x: left - 6, y: y + 3, "text-anchor": "end" }, v ? cdur(v) : "0"));
  }
  const every = Math.ceil(buckets.length / (range === "day" ? 6 : 7));
  buckets.forEach((b, i) => {
    const x = left + step * i + (step - bw) / 2;
    const { started = 0, medianWaitSeconds: p50 = 0, p90WaitSeconds: p90 = 0 } = q(b);
    if (started) {
      const y50 = top + plotH * (1 - p50 / max), y90 = top + plotH * (1 - p90 / max);
      kids.push(s("rect", { x, y: y90, width: bw, height: Math.max(2, top + plotH - y90), rx: 3, fill: "var(--s7)", "fill-opacity": 0.35 }));
      kids.push(s("rect", { x, y: y50, width: bw, height: Math.max(2, top + plotH - y50), rx: 3, fill: "var(--s7)" }));
      kids.push(s("line", { x1: x, x2: x + bw, y1: y90, y2: y90, stroke: "var(--s7)", "stroke-width": 2, "stroke-linecap": "round" }));
    }
    if (i % every === 0) kids.push(s("text", { x: x + bw / 2, y: height - 4, "text-anchor": "middle" }, label(b, range)));
    const t = started ? label(b, range) + ": " + started + " started\np50 " + cdur(p50) + " · p90 " + cdur(p90) : label(b, range) + ": no queued run started";
    kids.push(s("rect", tip(t, { class: "hit", x: left + step * i, y: top, width: step, height: plotH })));
  });
  return rove(s("svg", { viewBox: `0 0 ${W} ${height}`, role: "group", "aria-label": "Queue wait per " + (range === "day" ? "hour" : "day") }, kids));
}

function chart(title, sub, body, wide) {
  return h("div", { class: "group chart" + (wide ? " chart-wide" : "") }, h("h3", null, title), sub && h("p", { class: "sub" }, sub), body);
}

const history = {
  mount(el) {
    this.sig = "";
    this.ro?.disconnect();
    this.w = el.clientWidth;
    this.ro = new ResizeObserver(() => {
      if (el.clientWidth && el.clientWidth !== this.w) {
        this.w = el.clientWidth;
        // Dragging a window's edge resizes every frame: redraw once it settles.
        clearTimeout(this.resized);
        this.resized = setTimeout(changed, 100);
      }
    });
    this.ro.observe(el);
    this.update(el);
    if (!S.cloud) load(H.range);
  },
  leave() {
    clearTimeout(this.resized);
    this.ro?.disconnect();
    this.ro = null;
  },
  update(el) {
    // On Cloudflare the controller keeps each host's last report, not its history
    // (docs/dashboard-cloud.md).
    if (S.cloud) {
      if (this.sig !== "cloud") el.replaceChildren(h("div", { class: "page" }, empty("chart", "History is on the PC's dashboard", "This page on Cloudflare has what each host last reported, not its history. The PC's own dashboard, on the tailnet, has the charts.")));
      this.sig = "cloud";
      return;
    }
    // Only its own changes redraw it: the stream's events would otherwise redraw the charts every
    // few seconds and close a tooltip being read.
    const sig = [H.range, H.by, H.view, H.scale, [...S.machines.values()][0]?.historyDays, H.at[H.range], H.loading[H.range], H.error[H.range], el.clientWidth].join("|");
    if (sig === this.sig && el.firstChild) return;
    this.sig = sig;
    const seg = h(
      "div",
      { class: "segmented", role: "radiogroup", "aria-label": "Range" },
      [
        ["day", "Day", "The last 24 hours, an hour per bar."],
        ["week", "Week", "The last 7 days, a day per bar, midnight to midnight UTC."],
        ["month", "30 days", "The last 30 days, a day per bar, midnight to midnight UTC."],
      ].map(([id, l, about]) =>
        h(
          "button",
          hint(about, {
            role: "radio",
            "aria-checked": H.range === id ? "true" : "false",
            onclick: () => {
              H.range = id;
              load(id);
              changed();
            },
          }),
          l,
        ),
      ),
    );
    const d = H.data[H.range];
    const head = h("div", { class: "page-head machine-head" }, h("p", null, "What agents used the PC for, and what My PC cost them."), seg);
    let body;
    if (!d && H.loading[H.range]) body = empty("retry", "Loading history…", null);
    else if (!d && H.error[H.range]) body = empty("alert", "Couldn't load the history", H.error[H.range], h("button", { class: "btn btn-sm btn-outline", onclick: () => load(H.range, true) }, "Try again"));
    else if (!d) body = null;
    else body = this.charts(d, el.clientWidth);
    el.replaceChildren(h("div", { class: "page" }, head, body));
  },
  charts(d, avail) {
    const narrow = window.matchMedia("(max-width: 767px)").matches;
    const gutter = narrow ? 12 : 20;
    const wide = Math.min(avail, 1024) - 2 * gutter - 34;
    const half = narrow ? wide : (wide + 34 - 16) / 2 - 34;
    const B = d.buckets || [];
    if (!B.length) return empty("chart", "No history yet", "boxd records jobs, boxes and modes from when it starts.");
    const range = d.range || H.range;
    const byResult = totals(B, (b) => b.jobs.byResult);
    const jobsN = sum(byResult);
    const hours = sum(totals(B, (b) => b.boxHours.bySize));
    const refused = sum(totals(B, (b) => b.refusals.byWhy));
    // Queued runs, and the waits of those that started, over the range.
    const queuedN = B.reduce((a, b) => a + (b.queued?.jobs || 0), 0);
    const Q = d.queued || {};
    const startedN = Q.started || 0, wait = Q.medianWaitSeconds, wait90 = Q.p90WaitSeconds;
    // Of the jobs not cancelled, the share that passed, in whole percent; null with none.
    const rate = (r) => {
      const n = sum(r) - (r.cancelled || 0);
      return n > 0 ? Math.round(((r.pass || 0) / n) * 100) : null;
    };
    const P = d.previous || { byResult: {}, boxHours: 0, refused: 0, queued: 0 };
    const was = PREV[range];
    // The change against the span before: "+4 vs yesterday".
    // One decimal, or whole numbers beside a number shown whole (box-hours from 10 on).
    // Keeping 30 days deletes the 30 days before, so there is nothing to compare with.
    const kept = [...S.machines.values()][0]?.historyDays;
    const gone = range === "month" && kept > 0 && kept < 60;
    const delta = (now, then, unit = "", whole = true) => {
      if (gone) return "";
      if (then === 0 && now > 0 && !unit) return "none " + was;
      const dlt = whole ? Math.round(now - then) : Math.round((now - then) * 10) / 10;
      return dlt === 0 ? "same as " + was : (dlt > 0 ? "+" : "−") + Math.abs(dlt) + unit + " vs " + was;
    };
    const rateNow = rate(byResult), rateThen = rate(P.byResult || {});
    // Jobs opened from this page are the range's: from its first bucket on.
    const since = new Date(B[0].start).toISOString();
    const medians = Object.entries(d.runTimes?.byRepo || {}).map(([r, t]) => [r, t.p50]);
    const by = h(
      "div",
      { class: "segmented", role: "group", "aria-label": "Split run times by" },
      RUN_BY.map(([id, l, about]) => h("button", hint(about, { "aria-pressed": H.by === id ? "true" : "false", "data-key": "run-by-" + id, onclick: () => ((H.by = id), changed()) }), l)),
    );
    const view = h(
      "div",
      { class: "segmented", role: "group", "aria-label": "Run time display" },
      RUN_VIEWS.map(([id, l, about]) => h("button", hint(about, { "aria-pressed": H.view === id ? "true" : "false", "data-key": "run-view-" + id, onclick: () => ((H.view = id), changed()) }), l)),
    );
    const scale =
      H.view === "plot"
        ? h(
            "div",
            { class: "segmented", role: "group", "aria-label": "Run time scale" },
            RUN_SCALES.map(([id, l, about]) => h("button", hint(about, { "aria-pressed": H.scale === id ? "true" : "false", "data-key": "run-scale-" + id, onclick: () => ((H.scale = id), changed()) }), l)),
          )
        : null;
    const runBar = h("div", { class: "chart-bar" }, by, h("div", { class: "chart-bar-end" }, scale, view));
    const runBody = H.view === "table" ? runTimesTable(d.runTimes, H.by) : runTimesPlot(d.runTimes, H.by, H.scale, wide);
    const sizeSpecs = [...S.machines.values()][0]?.config?.sizes;
    const sizesSeen = SIZES.filter((k) => B.some((b) => b.boxHours.bySize[k]));
    const modeKeys = ["full", "shared", "mypc"];
    const per = range === "day" ? "an hour" : "a day";
    return [
      h(
        "div",
        { class: "stats" },
        // Short labels and a big number; under each, the change against the span before (#292).
        [
          [jobsN, "jobs", delta(jobsN, sum(P.byResult || {})), "Jobs started in the range that have ended. Running jobs count once they end."],
          [rateNow == null ? "—" : rateNow + "%", "pass rate", gone ? "" : rateNow == null || rateThen == null ? (rateThen == null ? "none " + was : "") : delta(rateNow, rateThen, " pts"), "Of the jobs that ended and weren't cancelled, the share that passed."],
          [hours.toFixed(hours < 10 ? 1 : 0), "box-hours", delta(hours, P.boxHours || 0, "", hours >= 10), "Hours boxes existed, added up over all boxes: two boxes for an hour are 2 box-hours."],
          [refused, "turned away", delta(refused, P.refused || 0), REFUSED_HINT],
          [queuedN, "queued", delta(queuedN, P.queued || 0), QUEUED_HINT + (startedN ? " The waits are of those that started: p50 is the median, p90 what 9 in 10 waited at most." : ""), startedN ? waitStrip(wait, wait90) : null],
        ].map(([v, l, dl, about, more]) => h("div", { class: "group stat" }, h("b", null, String(v)), h("span", hint(about, {}, true), l), more || null, dl ? h("small", { class: "delta" }, dl) : null)),
      ),
      h(
        "div",
        { class: "charts" },
        chart("Mode", "The PC's mode, and the runs it turned away or queued in each " + (range === "day" ? "hour" : "day") + ".", [sized(wide, () => timeline(d, range)), legend(modeKeys, (k) => MODE_COLORS[k], modeLabel, (k) => MODE_HINTS[k]), h("div", { class: "legend" }, h("span", hint(REFUSED_HINT, {}, true), h("i", { "data-bg": "var(--s8)" }), "Runs refused (hover for why)"), h("span", hint(QUEUED_HINT, {}, true), h("i", { "data-bg": "var(--s7)" }), "Runs queued (hover for waits)"))], true),
        chart("Queue wait", "How long queued runs waited to start: the solid part is the median (p50), the faint cap p90, what 9 in 10 waited at most.", [sized(wide, () => waitColumns(B, range)), h("div", { class: "legend" }, h("span", null, h("i", { "data-bg": "var(--s7)" }), "p50"), h("span", null, h("i", { "data-bg": "color-mix(in srgb, var(--s7) 35%, transparent)" }), "p90"))], true),
        chart("Jobs by result", "Jobs started in " + per + ". Click a bar, or tap it twice, for its jobs.", [sized(wide, () => columns(B, range, (b) => b.jobs.byResult, ["pass", "fail", "cancelled", "lost"], (k) => RESULT_COLORS[k], String, 150, (b) => spanOf(b, range))), legend(["pass", "fail", "cancelled", "lost"], (k) => RESULT_COLORS[k], undefined, (k) => RESULT_HINTS[k])], true),
        chart("Box-hours by size", "How long boxes existed.", [sized(half, () => columns(B, range, (b) => b.boxHours.bySize, SIZES, (k) => slot(SIZE_COLORS.indexOf(k)), (v) => String(Math.round(v * 10) / 10))), legend(sizesSeen.length ? sizesSeen : SIZES, (k) => slot(SIZE_COLORS.indexOf(k)), undefined, (k) => SIZE_HINTS[k])]),
        chart("Memory in use", "Mean of the minute samples; the cap is " + bytes(Math.max(...B.map((b) => b.memCap))) + ".", sized(half, () => memory(B, range))),
        chart("How long jobs take", "Jobs that passed or failed, from start to end. Time paused in My PC counts; time in the queue doesn't.", [runBar, runBody], true),
        chart("Where the time goes", "What each job waited for, from the queue to its command.", phaseTable(d.phases, d.runTimes?.all?.jobs), true),
        chart("How full each size gets", "What jobs used of their boxes. CPU and memory are apart, as a job can need a size for only one of them.", sizeUseTable(d.sizeUse, d.runTimes?.all?.jobs), true),
        chart("How boxes spend their time", "Each size's box time, from the minute samples.", boxTimeBars(d.boxTime, sizeSpecs, d.boxTimeSince), true),
        // The ranked bars share one color that is neither a mode's nor a result's.
        chart("What agents use boxes for", "Jobs by kind.", hbars(Object.entries(totals(B, (b) => b.jobs.byKind)), () => "var(--s7)", String, 6, "", (k) => ({ f: { kind: k, machine: pc(), since }, say: "Open these jobs" }))),
        chart("Median run time", "Per repo, jobs that passed or failed.", hbars(medians, () => "var(--s7)", dur, 6, "(no repo)", (k) => ({ f: { repo: k, machine: pc(), since }, say: "Open these jobs" }))),
        chart("Busiest repos", "Jobs started.", hbars(Object.entries(totals(B, (b) => b.jobs.byRepo)), () => "var(--s7)", String, 6, "(no repo)", (k) => ({ f: { repo: k, machine: pc(), since }, say: "Open these jobs" }))),
        chart("Busiest agents", "Jobs started, by session.", hbars(Object.entries(totals(B, (b) => b.jobs.byAgent)), () => "var(--s7)", String, 6, "unknown agent", (k) => ({ f: { agent: k, machine: pc(), since }, say: "Open these jobs" }))),
      ),
      h("p", { class: "muted" }, H.loading[range] ? "Refreshing…" : (range === "day" ? "Each bar is an hour. " : "Each bar is a day, midnight to midnight UTC. ") + (H.at[range] ? "Loaded " + new Date(H.at[range]).toLocaleTimeString() + "." : "")),
    ];
  },
};
