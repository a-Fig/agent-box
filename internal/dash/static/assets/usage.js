// What jobs and boxes use (#337): History's tables of run times and of how full each size gets, its
// bars of how boxes spend their time, and a finished job's own use. boxd works them out over the
// whole range (internal/dash/summary.go); nothing here adds up buckets.

import { h, s, dur, bytes, plural, stamp } from "./dom.js";
import { rove, hint } from "./tip.js";

export { runTimesTable, runTimesPlot, sizeUseTable, boxTimeBars, jobUse, RUN_BY, RUN_VIEWS, RUN_SCALES };

const SIZES = ["small", "medium", "large", "gpu"];
const sizeRank = (k) => {
  const i = SIZES.indexOf(k);
  return i < 0 ? SIZES.length : i;
};
const bySize = (a, b) => sizeRank(a) - sizeRank(b);
const none = (text) => h("p", { class: "row-empty" }, text);

// A table of numbers: cols are [label, hint], and each row is its name, then its cells. A narrow
// page scrolls the table, not the page.
function figures(name, cols, rows) {
  return h(
    "div",
    { class: "figures", tabindex: 0, role: "region", "aria-label": name, "data-key": "figures-" + name },
    h(
      "table",
      null,
      h("thead", null, h("tr", null, cols.map(([label, about]) => h("th", { scope: "col" }, about ? h("span", hint(about, {}, name + "-" + label), label) : label)))),
      h("tbody", null, rows.map(([title, ...cells]) => h("tr", null, h("th", { scope: "row" }, title), cells.map((c) => h("td", null, c))))),
    ),
  );
}

// Under this many jobs the p99 is the longest one and the p1 the shortest, so they are shown as
// that (dash.P99Jobs).
const P99_JOBS = 100;
const RUN_BY = [
  ["byResult", "Result", "Passed and failed jobs apart: a job that fails early makes the times look shorter."],
  ["bySize", "Size", "Jobs by the size of their box."],
  ["byRepo", "Repo", "The repos with the most jobs, at most eight."],
  ["byKind", "Kind", "What sort of run it was, read from the command."],
];
const RUN_VIEWS = [
  ["plot", "Box plot", "Compare spread, median, average and tail on one time axis."],
  ["table", "Table", "Show every group's exact figures in columns."],
];
const RUN_SCALES = [
  ["log", "Log", "Logarithmic scale: short and long runs stay readable side by side."],
  ["linear", "Linear", "Linear scale: horizontal distance is proportional to elapsed time."],
];
const RESULT = Object.assign(Object.create(null), { pass: "Passed", fail: "Failed" });

function runTimeKeys(rt, by) {
  const names = Object.keys(rt[by] || {});
  if (by === "bySize") names.sort(bySize);
  else if (by === "byResult") names.sort().reverse(); // passed first
  else names.sort((a, b) => rt[by][b].jobs - rt[by][a].jobs);
  return names;
}

function runTimeLabel(by, key) {
  return (by === "byResult" ? RESULT[key] : null) || key || "(none)";
}

function runTimesTable(rt, by) {
  if (!rt?.all?.jobs) return none("No job passed or failed in this range.");
  const names = runTimeKeys(rt, by);
  const line = (name, r) => [name, String(r.jobs), dur(r.mean), dur(r.p10), dur(r.p50), dur(r.p90), r.jobs >= P99_JOBS ? dur(r.p99) : h("span", { class: "muted" }, "max " + dur(r.max))];
  return figures(
    "Run times",
    [
      ["", null],
      ["Jobs", null],
      ["Average", "The mean. A few long jobs pull it up."],
      ["p10", "One job in ten was this quick or quicker."],
      ["p50", "The median: half the jobs took this long or less."],
      ["p90", "Nine jobs in ten took this long or less."],
      ["p99", "99 jobs in 100 took this long or less. With under " + P99_JOBS + " jobs, the longest one is shown instead."],
    ],
    [line("All jobs", rt.all), ...names.slice(0, 8).map((k) => line(runTimeLabel(by, k), rt[by][k]))],
  );
}

// Human-friendly duration ticks for the log and linear axes.
const LOG_TICKS = [1, 2, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400, 43200, 86400];
const LIN_STEPS = [1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 14400, 28800, 43200, 86400];

function tickDur(sec) {
  if (sec <= 0) return "0";
  if (sec < 60) return sec + "s";
  if (sec < 3600 && sec % 60 === 0) return sec / 60 + "m";
  if (sec < 86400 && sec % 3600 === 0) return sec / 3600 + "h";
  if (sec % 86400 === 0) return sec / 86400 + "d";
  return dur(sec);
}

function rowColor(by, key) {
  if (by === "byResult") return key === "pass" ? "var(--bp-pass)" : key === "fail" ? "var(--bp-fail)" : "var(--bp-s7)";
  if (by === "bySize") {
    const i = SIZES.indexOf(key);
    return i >= 0 ? "var(--bp-s" + (i + 1) + ")" : "var(--bp-s7)";
  }
  return "var(--bp-s7)";
}

// Measure text width in CSS pixels via an offscreen canvas using the page's active sans font,
// falling back to a conservative glyph-width estimate when canvas measurement isn't available.
let measureCtx = null;
let activeFont = null;
function textW(str, size = 10, weight = 400) {
  str = String(str);
  if (typeof document !== "undefined") {
    try {
      if (!measureCtx) measureCtx = document.createElement("canvas").getContext("2d");
      if (measureCtx) {
        const fam = activeFont || getComputedStyle(document.body).fontFamily || "sans-serif";
        measureCtx.font = `${weight} ${size}px ${fam}`;
        return measureCtx.measureText(str).width * 1.04;
      }
    } catch {}
  }
  let em = 0;
  for (const ch of str) {
    if (ch === " ") em += 0.32;
    else if ("ilI.:,;'|!".includes(ch)) em += 0.38;
    else if ("MWmw@%".includes(ch)) em += 1.05;
    else if (ch >= "A" && ch <= "Z") em += 0.78;
    else if (ch.charCodeAt(0) > 127) em += 1.0;
    else em += 0.64;
  }
  return em * size;
}

function fitText(text, maxPx, size = 12, weight = 500) {
  text = String(text);
  if (textW(text, size, weight) <= maxPx) return text;
  const chars = [...text];
  const ell = textW("…", size, weight);
  let lo = 0, hi = chars.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (textW(chars.slice(0, mid).join(""), size, weight) + ell <= maxPx) lo = mid;
    else hi = mid - 1;
  }
  return (lo > 0 ? chars.slice(0, lo).join("") : "") + "…";
}

// Seconds-preserving duration for tooltips so distinct >= 1h durations stay distinguishable.
function exactDur(sec) {
  sec = Math.max(0, Math.round(sec));
  if (sec < 3600) return dur(sec);
  const sPart = sec % 60;
  const mTotal = Math.floor(sec / 60);
  const mPart = mTotal % 60;
  const hTotal = Math.floor(mTotal / 60);
  if (hTotal < 48) return hTotal + "h " + String(mPart).padStart(2, "0") + "m" + (sPart ? " " + String(sPart).padStart(2, "0") + "s" : "");
  const dPart = Math.floor(hTotal / 24);
  const hPart = hTotal % 24;
  let out = dPart + "d " + hPart + "h";
  if (mPart || sPart) out += " " + String(mPart).padStart(2, "0") + "m";
  if (sPart) out += " " + String(sPart).padStart(2, "0") + "s";
  return out;
}

function rowTip(name, r, hasIQR) {
  const head = name + " · " + plural(r.jobs, "job");
  if (r.jobs <= 1) return head + "\n" + exactDur(r.p50);
  const lines = [head, "p50 (median): " + exactDur(r.p50) + " · avg: " + exactDur(r.mean)];
  if (hasIQR) lines.push("p25–p75: " + exactDur(r.p25) + " – " + exactDur(r.p75));
  if (r.min != null) {
    if (r.jobs >= P99_JOBS) lines.push("p1: " + exactDur(r.p1) + (r.min < r.p1 ? " · min: " + exactDur(r.min) : ""));
    else lines.push("min: " + exactDur(r.min) + " (under " + P99_JOBS + " jobs for p1)");
  }
  lines.push("p10–p90: " + exactDur(r.p10) + " – " + exactDur(r.p90));
  if (r.jobs >= P99_JOBS) lines.push("p99: " + exactDur(r.p99) + (r.max > r.p99 ? " · max: " + exactDur(r.max) : ""));
  else lines.push("max: " + exactDur(r.max) + " (under " + P99_JOBS + " jobs for p99)");
  return lines.join("\n");
}

// Inline legend glyphs (18x12 SVG) so every part of the box plot explains itself.
function bpKey(kids) {
  return s("svg", { class: "bp-key", viewBox: "0 0 18 12", "aria-hidden": "true" }, kids);
}

function bpLegend(hasIQR, hasP1, hasMin, hasP99, hasMax) {
  const items = [
    [
      "whisker",
      "p10–p90",
      "Whiskers span p10 to p90: 8 in 10 jobs fell in this range.",
      bpKey([
        s("line", { x1: 2, x2: 16, y1: 6, y2: 6, stroke: "currentColor", "stroke-width": 1.5 }),
        s("line", { x1: 2, x2: 2, y1: 2.5, y2: 9.5, stroke: "currentColor", "stroke-width": 1.5, "stroke-linecap": "round" }),
        s("line", { x1: 16, x2: 16, y1: 2.5, y2: 9.5, stroke: "currentColor", "stroke-width": 1.5, "stroke-linecap": "round" }),
      ]),
    ],
  ];
  if (hasIQR) {
    items.push([
      "iqr",
      "p25–p75",
      "The box is the middle half of jobs (25th to 75th percentile).",
      bpKey([s("rect", { x: 2, y: 2, width: 14, height: 8, rx: 2, fill: "currentColor", "fill-opacity": 0.22, stroke: "currentColor", "stroke-width": 1.5 })]),
    ]);
  }
  items.push(
    [
      "p50",
      "p50 (median)",
      "Half the jobs took this long or less.",
      bpKey([s("line", { x1: 9, x2: 9, y1: 1.5, y2: 10.5, stroke: "var(--foreground)", "stroke-width": 2.5, "stroke-linecap": "round" })]),
    ],
    [
      "avg",
      "Average",
      "The mean, shown beneath the box. A few long jobs pull it right of the median.",
      bpKey([s("polygon", { class: "bp-mean", points: "9,2.5 13,9.5 5,9.5" })]),
    ],
  );
  if (hasP1) {
    items.push([
      "p1",
      "p1",
      "99 jobs in 100 took this long or more.",
      bpKey([
        s("circle", { cx: 5, cy: 6, r: 3, fill: "currentColor" }),
        s("line", { x1: 8, x2: 17, y1: 6, y2: 6, stroke: "currentColor", "stroke-width": 1.25, "stroke-dasharray": "2 2" }),
      ]),
    ]);
  }
  if (hasMin) {
    items.push([
      "min",
      "min (<" + P99_JOBS + ")",
      "With under " + P99_JOBS + " jobs, the shortest one is shown instead of p1.",
      bpKey([
        s("circle", { class: "bp-min", cx: 5, cy: 6, r: 3, stroke: "currentColor" }),
        s("line", { x1: 8, x2: 17, y1: 6, y2: 6, stroke: "currentColor", "stroke-width": 1.25, "stroke-dasharray": "2 2" }),
      ]),
    ]);
  }
  if (hasP99) {
    items.push([
      "p99",
      "p99",
      "99 jobs in 100 took this long or less.",
      bpKey([
        s("line", { x1: 1, x2: 10, y1: 6, y2: 6, stroke: "currentColor", "stroke-width": 1.25, "stroke-dasharray": "2 2" }),
        s("circle", { cx: 13, cy: 6, r: 3, fill: "currentColor" }),
      ]),
    ]);
  }
  if (hasMax) {
    items.push([
      "max",
      "max (<" + P99_JOBS + ")",
      "With under " + P99_JOBS + " jobs, the longest one is shown instead of p99.",
      bpKey([
        s("line", { x1: 1, x2: 10, y1: 6, y2: 6, stroke: "currentColor", "stroke-width": 1.25, "stroke-dasharray": "2 2" }),
        s("circle", { class: "bp-max", cx: 13, cy: 6, r: 3, stroke: "currentColor" }),
      ]),
    ]);
  }
  return h("div", { class: "legend bp-legend" }, items.map(([k, label, about, glyph]) => h("span", hint(about, {}, "run-bp-" + k), glyph, label)));
}

// Horizontal box plot of job run times on a log (default) or linear duration scale. Only the
// median and the two ends carry a figure; each part shows its own on hover.
function runTimesPlot(rt, by, scale = "log", width = 640) {
  if (!rt?.all?.jobs) return none("No job passed or failed in this range.");
  if (typeof document !== "undefined") {
    try {
      activeFont = getComputedStyle(document.body).fontFamily || "sans-serif";
    } catch {
      activeFont = null;
    }
  }
  try {
  const names = runTimeKeys(rt, by);

  const rows = [
    { key: "all", name: "All jobs", r: rt.all, all: true, color: "var(--foreground)" },
    ...names.slice(0, 8).map((k) => ({ key: by + "-" + k, name: runTimeLabel(by, k), r: rt[by][k], all: false, color: rowColor(by, k) })),
  ];
  const hasRowIQR = (r) => r.p25 != null && r.p75 != null;
  const anyIQR = rows.some(({ r }) => hasRowIQR(r));
  const tailOf = (r) => (r.jobs >= P99_JOBS ? r.p99 : r.max);
  const tailLabel = (r) => dur(tailOf(r));
  // The low end mirrors the tail: p1, or the shortest job under P99_JOBS. A boxd from before it
  // sends neither, and the plot starts at p10.
  const headOf = (r) => (r.min == null ? null : r.jobs >= P99_JOBS ? r.p1 : r.min);

  const W = Math.max(260, Math.floor(width));
  const narrow = W < 580;
  const jobsX = 122;
  const avgX = 186;
  const maxJobsW = Math.max(textW("Jobs", 10), ...rows.map(({ r }) => textW(String(r.jobs), 11)));
  const maxTailW = Math.max(
    0,
    ...rows.map(({ r }) => {
      const tail = tailOf(r);
      if (tail <= r.p50) return 0;
      return textW(tailLabel(r), 10) + 12;
    }),
  );

  // Compute axis domain first so we can reserve enough room on the right for both tail and end-tick labels.
  const vals = [];
  for (const { r } of rows) {
    vals.push(r.p10, r.p50, r.p90, r.mean, tailOf(r));
    if (headOf(r) != null) vals.push(headOf(r));
    if (hasRowIQR(r)) vals.push(r.p25, r.p75);
  }
  const maxVal = Math.max(1, ...vals);
  const posVals = vals.filter((v) => v > 0);
  const minPos = posVals.length ? Math.min(...posVals) : 1;
  const hasZero = vals.some((v) => v <= 0);

  const plotLeft = narrow ? 40 : avgX + 48;
  const rightPad = Math.max(narrow ? 16 : 20, Math.ceil(maxTailW));
  const plotRight = Math.max(plotLeft + 80, W - rightPad);
  const plotW = plotRight - plotLeft;

  let domMin, domMax, xOf, ticks;
  if (scale === "linear") {
    const maxTicks = plotW < 340 ? 4 : 6;
    const step = LIN_STEPS.find((st) => maxVal / st <= maxTicks) || Math.ceil(maxVal / maxTicks);
    domMin = 0;
    domMax = Math.max(step, Math.ceil(maxVal / step) * step);
    xOf = (sec) => plotLeft + (Math.max(0, Math.min(domMax, sec)) / domMax) * plotW;
    ticks = [];
    for (let t = 0; t <= domMax; t += step) ticks.push(t);
  } else {
    const allTicks = [...LOG_TICKS];
    for (let t = allTicks[allTicks.length - 1] * 2; allTicks[allTicks.length - 1] < maxVal; t *= 2) allTicks.push(t);
    const lowTarget = Math.max(1, minPos * 0.85);
    domMin = allTicks[0];
    for (const t of allTicks) if (t <= lowTarget) domMin = t;
    domMax = allTicks.find((t) => t >= maxVal) || allTicks[allTicks.length - 1];
    if (domMax <= domMin) {
      const i = allTicks.indexOf(domMin);
      domMax = i >= 0 && i + 1 < allTicks.length ? allTicks[i + 1] : domMin * 10;
    }
    // When any plotted value is 0s, keep a dedicated 0 tick strictly left of the positive log domain
    // so 0s never lands on a positive tick like 5s or 10s.
    const zeroGap = hasZero ? Math.min(44, Math.max(28, Math.floor(plotW * 0.14))) : 0;
    const posLeft = plotLeft + zeroGap;
    const posW = Math.max(40, plotRight - posLeft);
    const logMin = Math.log10(domMin);
    const logSpan = Math.log10(domMax) - logMin;
    xOf = (sec) => {
      if (hasZero && sec <= 0) return plotLeft;
      return posLeft + ((Math.log10(Math.max(domMin, Math.min(domMax, sec))) - logMin) / logSpan) * posW;
    };
    ticks = [...(hasZero ? [0] : []), ...allTicks.filter((t) => t >= domMin && t <= domMax)];
  }

  // Thin ticks so labels never crowd; always keep the outer ends (and the 0 tick when present).
  const minGap = 42;
  const shownTicks = [];
  if (ticks.length <= 2) {
    shownTicks.push(...ticks);
  } else {
    const last = ticks[ticks.length - 1];
    const xLast = xOf(last);
    shownTicks.push(ticks[0]);
    let prevX = xOf(ticks[0]);
    const startIdx = hasZero && scale !== "linear" ? 2 : 1;
    if (startIdx === 2 && ticks.length > 2) {
      const tx1 = xOf(ticks[1]);
      if (tx1 - prevX >= 24 && xLast - tx1 >= minGap) {
        shownTicks.push(ticks[1]);
        prevX = tx1;
      }
    }
    for (let i = startIdx; i < ticks.length - 1; i++) {
      const tx = xOf(ticks[i]);
      if (tx - prevX >= minGap && xLast - tx >= minGap) {
        shownTicks.push(ticks[i]);
        prevX = tx;
      }
    }
    shownTicks.push(last);
  }

  const top = narrow ? 4 : 20;
  const rowH = narrow ? 70 : 56;
  const sepGap = rows.length > 1 ? 10 : 0;
  const bottom = 24;
  const axisY = top + rows.length * rowH + sepGap;
  const height = axisY + bottom;
  const gridTop = narrow ? top : top + 2;

  const kids = [];
  // Subtle surface tint behind the aggregate "All jobs" reference row.
  kids.push(s("rect", { class: "bp-all-bg", x: 0, y: top, width: W, height: rowH, rx: 6 }));

  if (!narrow) {
    kids.push(
      s("text", { class: "bp-head", x: jobsX, y: 12, "text-anchor": "end" }, "Jobs"),
      s("text", { class: "bp-head", x: avgX, y: 12, "text-anchor": "end" }, "Avg"),
    );
  }
  for (const t of shownTicks) {
    const tx = xOf(t);
    const lbl = tickDur(t);
    const halfW = textW(lbl, 10) / 2;
    const anchor = tx + halfW > W - 1 ? "end" : tx - halfW < 1 ? "start" : "middle";
    kids.push(
      s("line", { class: "axis", x1: tx, x2: tx, y1: gridTop, y2: axisY }),
      s("text", { class: "bp-tick", x: tx, y: axisY + 15, "text-anchor": anchor }, lbl),
    );
  }
  kids.push(s("line", { class: "axis", x1: plotLeft, x2: plotRight, y1: axisY, y2: axisY }));

  if (rows.length > 1) {
    const sepY = top + rowH + sepGap / 2;
    kids.push(s("line", { class: "bp-sep", x1: 0, x2: W, y1: sepY, y2: sepY }));
  }

  const p10MinX = narrow ? 2 : avgX + 8;

  rows.forEach(({ key, name, r, all, color }, idx) => {
    const rowTop = top + idx * rowH + (idx > 0 ? sepGap : 0);
    const cy = narrow ? rowTop + 43 : rowTop + 28;
    const isP99 = r.jobs >= P99_JOBS;
    const tail = tailOf(r);
    const head = headOf(r);
    const low = head ?? r.p10;
    const rowIQR = hasRowIQR(r);

    // Subtle horizontal track guide connecting each row's label to its box plot.
    kids.push(s("line", { class: "bp-rail", x1: plotLeft, x2: plotRight, y1: cy, y2: cy }));

    // Row label, job count, and average, budgeted by measured font width so wide glyphs never collide.
    const nameWeight = all ? 600 : 500;
    const padX = 8;
    if (narrow) {
      const meta = W >= 300 ? plural(r.jobs, "job") + " · avg " + dur(r.mean) : plural(r.jobs, "job");
      const nameMax = Math.max(40, W - padX * 2 - textW(meta, 11, 400) - 12);
      kids.push(
        s("text", { class: all ? "bp-name bp-name-all" : "bp-name", x: padX, y: rowTop + 14 }, fitText(name, nameMax, 12, nameWeight)),
        s("text", { class: "bp-jobs", x: W - padX, y: rowTop + 14, "text-anchor": "end" }, meta),
      );
    } else {
      const nameMax = Math.max(40, jobsX - padX - maxJobsW - 10);
      kids.push(
        s("text", { class: all ? "bp-name bp-name-all" : "bp-name", x: padX, y: cy + 3.5 }, fitText(name, nameMax, 12, nameWeight)),
        s("text", { class: "bp-jobs", x: jobsX, y: cy + 3.5, "text-anchor": "end" }, String(r.jobs)),
        s("text", { class: "bp-avg", x: avgX, y: cy + 3.5, "text-anchor": "end" }, dur(r.mean)),
      );
    }

    const x10 = xOf(r.p10);
    const x50 = xOf(r.p50);
    const x90 = xOf(r.p90);
    const xMean = xOf(r.mean);
    const xTail = xOf(tail);
    const xHead = xOf(low);
    const xBoxL = rowIQR ? xOf(r.p25) : x10;
    const xBoxR = rowIQR ? xOf(r.p75) : x90;
    const strokeOp = all ? 0.72 : 1;
    // Average pointer tucked cleanly beneath the box baseline, with a clear gap below the
    // rounded p50 median bar cap (cy + 8.5 + 1.25 = cy + 9.75).
    const meanPts = `${xMean},${cy + 12} ${xMean + 4},${cy + 17} ${xMean - 4},${cy + 17}`;

    if (low === tail) {
      // All percentiles coincide: draw one crisp marker at p50, and still draw the mean pointer when
      // a few outliers pull the average away from the tied percentiles.
      kids.push(
        s("line", { class: "bp-med", x1: x50, x2: x50, y1: cy - 8, y2: cy + 8, stroke: "var(--foreground)", "stroke-width": 2.5, "stroke-linecap": "round" }),
        s("circle", { cx: x50, cy, r: 3.5, fill: color }),
      );
      if (r.jobs > 1 && r.mean !== r.p50) {
        kids.push(s("polygon", { class: "bp-mean", points: meanPts }));
      }
    } else {
      // Dashed extension from p1/min to p10, mirroring the tail.
      if (head != null && x10 - xHead > 2) {
        kids.push(s("line", { x1: xHead, x2: x10, y1: cy, y2: cy, stroke: color, "stroke-width": 1.25, "stroke-dasharray": "2 3", "stroke-opacity": all ? 0.65 : 0.85 }));
      }
      // Dashed tail extension from p90 to p99/max.
      if (xTail - x90 > 2) {
        kids.push(s("line", { x1: x90, x2: xTail, y1: cy, y2: cy, stroke: color, "stroke-width": 1.25, "stroke-dasharray": "2 3", "stroke-opacity": all ? 0.65 : 0.85 }));
      }
      // Whiskers and end-caps: when quartiles exist, whiskers sit outside the IQR box and zero-length
      // whisker caps are skipped. Without quartiles (older boxd), draw whiskers only so p10-p90 never
      // masquerades as an IQR box.
      if (rowIQR) {
        if (xBoxL - x10 > 1) {
          kids.push(
            s("line", { x1: x10, x2: xBoxL, y1: cy, y2: cy, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp }),
            s("line", { x1: x10, x2: x10, y1: cy - 4.5, y2: cy + 4.5, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp, "stroke-linecap": "round" }),
          );
        }
        if (x90 - xBoxR > 1) {
          kids.push(
            s("line", { x1: xBoxR, x2: x90, y1: cy, y2: cy, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp }),
            s("line", { x1: x90, x2: x90, y1: cy - 4.5, y2: cy + 4.5, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp, "stroke-linecap": "round" }),
          );
        }
        if (xBoxR - xBoxL >= 1.5) {
          kids.push(
            s("rect", {
              class: "bp-box",
              x: xBoxL,
              y: cy - 6.5,
              width: xBoxR - xBoxL,
              height: 13,
              rx: 3,
              fill: color,
              "fill-opacity": all ? 0.14 : 0.24,
              stroke: color,
              "stroke-width": 1.5,
              "stroke-opacity": strokeOp,
            }),
          );
        }
      } else if (x90 - x10 > 1) {
        kids.push(
          s("line", { x1: x10, x2: x90, y1: cy, y2: cy, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp }),
          s("line", { x1: x10, x2: x10, y1: cy - 4.5, y2: cy + 4.5, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp, "stroke-linecap": "round" }),
          s("line", { x1: x90, x2: x90, y1: cy - 4.5, y2: cy + 4.5, stroke: color, "stroke-width": 1.5, "stroke-opacity": strokeOp, "stroke-linecap": "round" }),
        );
      }
      // Median bar (p50), completely unobstructed inside the box.
      kids.push(s("line", { class: "bp-med", x1: x50, x2: x50, y1: cy - 8.5, y2: cy + 8.5, stroke: "var(--foreground)", "stroke-width": 2.5, "stroke-linecap": "round" }));
      // Average (mean) upward pointer beneath the box.
      if (r.jobs > 1) {
        kids.push(s("polygon", { class: "bp-mean", points: meanPts }));
      }
      // Tail dot: always shown for multi-job rows with spread (even when p99 ties p90).
      if (r.jobs > 1) {
        if (head != null) kids.push(isP99 ? s("circle", { class: "bp-p1", cx: xHead, cy, r: 2.75, fill: color }) : s("circle", { class: "bp-min", cx: xHead, cy, r: 2.75, stroke: color }));
        kids.push(isP99 ? s("circle", { class: "bp-p99", cx: xTail, cy, r: 2.75, fill: color }) : s("circle", { class: "bp-max", cx: xTail, cy, r: 2.75, stroke: color }));
      }
    }

    // On the plot, only the median and the two ends carry a figure, unlabelled: the dots say which
    // end is which and the key explains them. Every other figure is on hover over its part.
    const l50 = dur(r.p50);
    const w50 = textW(l50, 11, 600);
    const cx50 = Math.min(W - w50 / 2 - 1, Math.max(plotLeft + w50 / 2, x50));
    kids.push(s("text", { class: "bp-med-lbl", x: cx50, y: cy - 13, "text-anchor": "middle" }, l50));
    // The low end is p1/min, or p10 from a boxd that sends neither.
    if (low < r.p50) {
      const lHead = dur(low);
      if (xHead - 7 - textW(lHead, 10) >= p10MinX) {
        kids.push(s("text", { class: "bp-lbl bp-head-lbl", x: xHead - 7, y: cy + 3.5, "text-anchor": "end" }, lHead));
      }
    }
    if (tail > r.p50) {
      const lTail = tailLabel(r);
      const xLbl = Math.min(xTail + 7, W - textW(lTail, 10) - 1);
      if (xLbl >= xTail + 5) {
        kids.push(s("text", { class: "bp-lbl bp-tail-lbl", x: xLbl, y: cy + 3.5, "text-anchor": "start" }, lTail));
      }
    }

    // Hit targets, keyed so redraws keep focus, in a row of their own so the arrow keys move along
    // a row's parts and up and down between rows. The whole row (its name too) shows every figure;
    // each part of the plot shows its own.
    const tipText = rowTip(name, r, rowIQR);
    const hits = [
      s("rect", { class: "hit", x: 0, y: rowTop, width: W, height: rowH, rx: 6, tabindex: -1, "data-key": "run-row-" + key, "data-tip": tipText, "aria-label": tipText.replace(/\n/g, "; ") }),
    ];
    const who = name + " · " + plural(r.jobs, "job") + "\n";
    const parts = [];
    if (r.jobs > 1 && low !== tail) {
      if (head != null && x10 - xHead > 0.5) {
        parts.push(["low", xHead - 6, x10, isP99 ? "p1: " + exactDur(r.p1) + (r.min < r.p1 ? " · min: " + exactDur(r.min) : "") : "min: " + exactDur(r.min)]);
      }
      if (rowIQR) {
        parts.push(["p10", x10, xBoxL, "p10: " + exactDur(r.p10)]);
        parts.push(["box", xBoxL, xBoxR, "p25: " + exactDur(r.p25) + " · p75: " + exactDur(r.p75) + "\np50 (median): " + exactDur(r.p50)]);
        parts.push(["p90", xBoxR, x90, "p90: " + exactDur(r.p90)]);
      } else {
        parts.push(["p10-p90", x10, x90, "p10: " + exactDur(r.p10) + " · p90: " + exactDur(r.p90) + "\np50 (median): " + exactDur(r.p50)]);
      }
      if (xTail - x90 > 0.5) {
        parts.push(["high", x90, xTail + 6, isP99 ? "p99: " + exactDur(r.p99) + (r.max > r.p99 ? " · max: " + exactDur(r.max) : "") : "max: " + exactDur(r.max)]);
      }
    }
    // A part of no length isn't drawn, so it has no target; one too thin to point at is widened
    // about its middle, and a later one wins where they meet. The average's sits under the box.
    // In x order, so the arrow keys move left to right. Keys use ":", which repo names don't hold.
    const meanDrawn = r.jobs > 1 && (low !== tail || r.mean !== r.p50);
    const marks = parts.filter(([, a, b]) => b - a > 0.5).map(([k, a, b, text]) => {
      const mid = (a + b) / 2, half = Math.max((b - a) / 2, 4);
      return [k, mid, { x: mid - half, y: cy - 9, width: half * 2, height: 18, rx: 3 }, text];
    });
    if (meanDrawn) marks.push(["avg", xMean, { x: xMean - 6, y: cy + 10, width: 12, height: 9, rx: 2 }, "Average: " + exactDur(r.mean)]);
    for (const [k, , box, text] of marks.sort((a, b) => a[1] - b[1])) {
      const t = who + text;
      hits.push(s("rect", { class: "hit bp-part", ...box, tabindex: -1, "data-key": "run-row-" + key + ":" + k, "data-tip": t, "aria-label": t.replace(/\n/g, "; ") }));
    }
    kids.push(s("g", { class: "row" }, hits));
  });

  const hasP1 = rows.some(({ r }) => r.jobs >= P99_JOBS && r.min != null);
  const hasMin = rows.some(({ r }) => r.jobs < P99_JOBS && r.jobs > 1 && r.min != null);
  const hasP99 = rows.some(({ r }) => r.jobs >= P99_JOBS);
  const hasMax = rows.some(({ r }) => r.jobs < P99_JOBS && r.jobs > 1);
  return [
    rove(s("svg", { class: "bp-plot", viewBox: `0 0 ${W} ${height}`, role: "group", "aria-label": "Job run times (" + (scale === "linear" ? "linear" : "log") + " scale)" }, kids)),
    bpLegend(anyIQR, hasP1, hasMin, hasP99, hasMax),
  ];
  } finally {
    activeFont = null;
  }
}

const of = (n, all) => (all ? n + " of " + all : "—");

// ended is how many jobs passed or failed in the range: those with no usage aren't in the rows.
function sizeUseTable(rows, ended = 0) {
  if (!rows?.length) return none("No usage recorded in this range yet. It is kept for each job that ends, unless it was too short to read.");
  const left = rows.reduce((a, u) => a + u.shared + u.unread, 0);
  const unrecorded = ended - left - rows.reduce((a, u) => a + u.jobs, 0);
  const two = (u, a, b) => (u.jobs ? a + "% / " + b + "%" : "—");
  return [
    figures(
      "Use by size",
      [
        ["", null],
        ["Jobs", "Passed and failed jobs that had the box to themselves and whose run boxd read most of."],
        ["CPU p50 / p90", "Each job's average CPU, as a share of its box's: the median job's, and the one nine in ten were at or under."],
        ["CPU full", "Jobs that spent 30 seconds or more in all at 90% CPU or higher."],
        ["RAM p50 / p90", "Each job's highest RAM, as a share of its box's, without the file cache."],
        ["RAM full", "Jobs with any reading at 90% RAM or higher."],
        ["Out of memory", "Jobs that had something killed for running out of memory."],
        ["CPU fits smaller", "Jobs whose highest CPU would stay under 90% on the next size down."],
        ["Memory fits smaller", "Jobs whose RAM and swap together would stay under 90% of the next size down's memory, of the jobs whose swap was read."],
      ],
      rows.map((u) => [
        u.size,
        String(u.jobs),
        two(u, u.cpuP50, u.cpuP90),
        of(u.cpuFull, u.jobs),
        two(u, u.memP50, u.memP90),
        of(u.memFull, u.jobs),
        of(u.oom, u.jobs),
        u.smaller ? of(u.cpuFits, u.jobs) : "—",
        u.smaller ? of(u.memFits, u.memKnown) : "—",
      ]),
    ),
    left ? h("p", { class: "sub" }, plural(left, "job") + " left out, for sharing a box with another job or because boxd read too little of the run.") : null,
    unrecorded > 0 ? h("p", { class: "sub" }, plural(unrecorded, "more job") + " had no usage: too short to read, or from before it was recorded.") : null,
  ];
}

// No job is grey, light while on and dark while stopped: it isn't an error, as red would say.
const TIME = [
  ["working", "Working", "var(--s1)", "A job ran, using 5% of the box's CPU or more."],
  ["low", "Barely using CPU", "var(--s4)", "A job ran under 5% CPU. It may have been waiting on the network or disk."],
  ["idle", "On, no job", "color-mix(in oklab, var(--foreground) 70%, transparent)", "The box was on with nothing to run."],
  ["frozen", "Frozen", "var(--s7)", "Paused, as My PC does."],
  ["stopped", "Stopped", "color-mix(in oklab, var(--foreground) 22%, transparent)", "Off, but it still counts against the room for new boxes."],
];

// sizes is the host's size table (Machine.config.sizes), for the room idle boxes hold. since is
// when the range's box data starts, if that is well after the range does.
function boxTimeBars(times, sizes, since) {
  const names = Object.keys(times || {}).sort(bySize);
  const total = (t) => TIME.reduce((a, [k]) => a + t[k], 0);
  if (!names.some((n) => total(times[n]) > 0)) return none("No box time recorded in this range yet.");
  const all = { idle: 0, queued: 0, cpu: 0, mem: 0 };
  for (const n of names) {
    const idle = times[n].idle + times[n].stopped;
    const spec = (sizes || []).find((x) => x.name === n);
    all.idle += idle;
    all.queued += times[n].whileQueued;
    // Boxes count against the cap at their size's CPUs (fullCpus from a boxd from before #597).
    all.cpu += (idle / 3600) * (spec?.cpus ?? spec?.fullCpus ?? 0);
    all.mem += (idle / 3600) * (spec?.memory || 0);
  }
  const hours = (n) => (n < 10 ? n.toFixed(1) : String(Math.round(n)));
  return [
    h(
      "div",
      { class: "box-times" },
      names.map((n) => {
        const t = times[n];
        const sum = total(t);
        const parts = TIME.filter(([k]) => t[k] > 0);
        const share = (k) => Math.round((t[k] / sum) * 100) + "%";
        return h(
          "div",
          { class: "box-time" },
          h("span", null, n),
          h(
            "div",
            { class: "use-bar", role: "img", "aria-label": n + " boxes, " + dur(sum) + ": " + parts.map(([k, l]) => l + " " + share(k)).join(", ") },
            parts.map(([k, l, color, about]) => h("i", hint(l + ": " + dur(t[k]) + " (" + share(k) + ")\n" + about, { "data-w": (t[k] / sum) * 100, "data-bg": color }))),
          ),
          h("span", { class: "val" }, dur(sum)),
        );
      }),
    ),
    h("div", { class: "legend" }, TIME.map(([k, l, color, about]) => h("span", hint(about, {}, "box-time-" + k), h("i", { "data-bg": color }), l))),
    h(
      "p",
      { class: "sub" },
      all.idle > 0
        ? "With no job, on or stopped, boxes held " + hours(all.cpu) + " CPU-hours and " + hours(all.mem / 2 ** 30) + " GiB-hours of room. " + (all.queued > 0 ? dur(all.queued) + " of that box time passed while jobs were queued." : "No jobs were queued then.")
        : "No box was without a job.",
    ),
    since ? h("p", { class: "sub" }, "The first box data in this range is from " + stamp(since) + ".") : null,
  ];
}

// A finished job's use, as rows for its Details: [label, value, hint]. The parts with no data are
// left out; a job with no usage has none.
function jobUse(u) {
  if (!u) return [];
  const note = u.shared ? " Another job ran on the box at the same time, so this is both jobs' use." : "";
  const rows = [];
  if (u.cpuSeconds > 0) {
    rows.push(["CPU used", Math.round(u.cpuPct) + "% avg · " + Math.round(u.cpuMaxPct) + "% peak of " + plural(u.cpus, "CPU"), "As a share of the box's CPUs, read for " + dur(u.cpuSeconds) + ", about every 3 seconds. At 90% or more for " + dur(u.cpuHighSeconds) + "." + note]);
  }
  if (u.memSeconds > 0) {
    rows.push(["RAM used", bytes(u.memAvg) + " avg · " + bytes(u.memMax) + " peak of " + bytes(u.memLimit), "Without the file cache, read for " + dur(u.memSeconds) + ". At 90% or more for " + dur(u.memHighSeconds) + "." + note]);
  }
  if (u.memSwapMax != null && u.swapMax > 0) {
    rows.push(["RAM and swap", bytes(u.memSwapMax) + " peak", "The most RAM and swap it held at one time. Swap alone peaked at " + bytes(u.swapMax) + ". My PC can also move a paused box's memory to swap." + note]);
  }
  if (u.oomKills > 0) rows.push(["Out of memory", plural(u.oomKills, "kill"), "Linux killed something in the box because it ran out of memory." + note]);
  if (u.shared) rows.push(["Shared box", "Yes", "Another job ran on the box at the same time, so the use shown is both jobs'."]);
  return rows;
}
