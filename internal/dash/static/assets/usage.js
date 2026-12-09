// What jobs and boxes use (#337): History's tables of run times and of how full each size gets, its
// bars of how boxes spend their time, and a finished job's own use. boxd works them out over the
// whole range (internal/dash/summary.go); nothing here adds up buckets.

import { h, s, dur, bytes, plural, stamp } from "./dom.js";
import { rove, hint } from "./tip.js";

export { runTimesPlot, sizeUseTable, boxTimeBars, jobUse, RUN_BY, RUN_SCALES };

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
    { class: "figures", tabindex: 0, role: "region", "aria-label": name },
    h(
      "table",
      null,
      h("thead", null, h("tr", null, cols.map(([label, about]) => h("th", { scope: "col" }, about ? h("span", hint(about, {}, name + "-" + label), label) : label)))),
      h("tbody", null, rows.map(([title, ...cells]) => h("tr", null, h("th", { scope: "row" }, title), cells.map((c) => h("td", null, c))))),
    ),
  );
}

// Under this many jobs the p99 is the longest one, so it is shown as that (dash.P99Jobs).
const P99_JOBS = 100;
const RUN_BY = [
  ["byResult", "Result", "Passed and failed jobs apart: a job that fails early makes the times look shorter."],
  ["bySize", "Size", "Jobs by the size of their box."],
  ["byRepo", "Repo", "The repos with the most jobs, at most eight."],
  ["byKind", "Kind", "What sort of run it was, read from the command."],
];
const RUN_SCALES = [
  ["log", "Log", "Logarithmic scale: short and long runs stay readable side by side."],
  ["linear", "Linear", "Linear scale: horizontal distance is proportional to elapsed time."],
];
const RESULT = { pass: "Passed", fail: "Failed" };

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
  if (by === "byResult") return key === "pass" ? "var(--success)" : key === "fail" ? "var(--destructive)" : "var(--s7)";
  if (by === "bySize") {
    const i = SIZES.indexOf(key);
    return i >= 0 ? "var(--s" + (i + 1) + ")" : "var(--s8)";
  }
  return "var(--s7)";
}

function clip(text, max) {
  return text.length > max ? text.slice(0, max - 1) + "…" : text;
}

function rowTip(name, r, hasIQR) {
  const head = name + " · " + plural(r.jobs, "job");
  if (r.jobs <= 1) return head + "\n" + dur(r.p50);
  const lines = [head, "p50 (median): " + dur(r.p50) + " · avg: " + dur(r.mean)];
  if (hasIQR) lines.push("p25–p75: " + dur(r.p25) + " – " + dur(r.p75));
  lines.push("p10–p90: " + dur(r.p10) + " – " + dur(r.p90));
  if (r.jobs >= P99_JOBS) lines.push("p99: " + dur(r.p99) + (r.max > r.p99 ? " · max: " + dur(r.max) : ""));
  else lines.push("max: " + dur(r.max) + " (under " + P99_JOBS + " jobs for p99)");
  return lines.join("\n");
}

// Inline legend glyphs (18x12 SVG) so every part of the box plot explains itself.
function bpKey(kids) {
  return s("svg", { class: "bp-key", viewBox: "0 0 18 12", "aria-hidden": "true" }, kids);
}

function bpLegend(hasIQR, hasP99, hasMax) {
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
      "The mean. A few long jobs pull it right of the median.",
      bpKey([s("polygon", { class: "bp-mean", points: "9,2 13,6 9,10 5,6" })]),
    ],
  );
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

// Horizontal box plot of job run times on a log (default) or linear duration scale, labelled
// directly with p10, p50, p90 and p99/max (with collision checks so labels stay readable).
function runTimesPlot(rt, by, scale = "log", width = 640) {
  if (!rt?.all?.jobs) return none("No job passed or failed in this range.");
  const names = Object.keys(rt[by] || {});
  if (by === "bySize") names.sort(bySize);
  else if (by === "byResult") names.sort().reverse(); // passed first
  else names.sort((a, b) => rt[by][b].jobs - rt[by][a].jobs);

  const rows = [
    { key: "all", name: "All jobs", r: rt.all, all: true, color: "var(--foreground)" },
    ...names.slice(0, 8).map((k) => ({ key: k, name: RESULT[k] || k || "(none)", r: rt[by][k], all: false, color: rowColor(by, k) })),
  ];
  const hasIQR = rows.every(({ r }) => r.p25 != null && r.p75 != null);
  const tailOf = (r) => (r.jobs >= P99_JOBS ? r.p99 : r.max);

  const W = Math.max(260, Math.floor(width));
  const narrow = W < 520;
  const jobsX = 126;
  const plotLeft = narrow ? 40 : jobsX + 48;
  const rightPad = narrow ? 66 : 78;
  const plotRight = Math.max(plotLeft + 100, W - rightPad);
  const plotW = plotRight - plotLeft;

  // Compute axis domain and ticks.
  const vals = [];
  for (const { r } of rows) {
    vals.push(r.p10, r.p50, r.p90, r.mean, tailOf(r));
    if (hasIQR) vals.push(r.p25, r.p75);
  }
  const maxVal = Math.max(1, ...vals);
  const posVals = vals.filter((v) => v > 0);
  const minPos = posVals.length ? Math.min(...posVals) : 1;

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
    const logMin = Math.log10(domMin);
    const logSpan = Math.log10(domMax) - logMin;
    xOf = (sec) => plotLeft + ((Math.log10(Math.max(domMin, Math.min(domMax, sec))) - logMin) / logSpan) * plotW;
    ticks = allTicks.filter((t) => t >= domMin && t <= domMax);
  }

  // Thin ticks so labels never crowd; always keep the outer ends.
  const minGap = 42;
  const shownTicks = [];
  if (ticks.length <= 2) {
    shownTicks.push(...ticks);
  } else {
    const last = ticks[ticks.length - 1];
    const xLast = xOf(last);
    shownTicks.push(ticks[0]);
    let prevX = xOf(ticks[0]);
    for (let i = 1; i < ticks.length - 1; i++) {
      const tx = xOf(ticks[i]);
      if (tx - prevX >= minGap && xLast - tx >= minGap) {
        shownTicks.push(ticks[i]);
        prevX = tx;
      }
    }
    shownTicks.push(last);
  }

  const top = narrow ? 4 : 18;
  const rowH = narrow ? 64 : 48;
  const sepGap = rows.length > 1 ? 10 : 0;
  const bottom = 22;
  const axisY = top + rows.length * rowH + sepGap;
  const height = axisY + bottom;
  const gridTop = narrow ? top : top + 2;

  const kids = [];
  if (!narrow) {
    kids.push(s("text", { class: "bp-head", x: jobsX, y: 11, "text-anchor": "end" }, "Jobs"));
  }
  for (const t of shownTicks) {
    const tx = xOf(t);
    kids.push(
      s("line", { class: "axis", x1: tx, x2: tx, y1: gridTop, y2: axisY }),
      s("text", { class: "bp-tick", x: tx, y: axisY + 14, "text-anchor": "middle" }, tickDur(t)),
    );
  }
  kids.push(s("line", { class: "axis", x1: plotLeft, x2: plotRight, y1: axisY, y2: axisY }));

  if (rows.length > 1) {
    const sepY = top + rowH + sepGap / 2;
    kids.push(s("line", { class: "bp-sep", x1: 0, x2: W, y1: sepY, y2: sepY }));
  }

  const tw = (str, px = 6.2) => str.length * px;
  const p10MinX = narrow ? 2 : jobsX + 8;

  rows.forEach(({ name, r, all, color }, idx) => {
    const rowTop = top + idx * rowH + (idx > 0 ? sepGap : 0);
    const cy = narrow ? rowTop + 44 : rowTop + 29;
    const isP99 = r.jobs >= P99_JOBS;
    const tail = tailOf(r);

    // Row label and job count.
    if (narrow) {
      kids.push(
        s("text", { class: all ? "bp-name bp-name-all" : "bp-name", x: 0, y: rowTop + 13 }, clip(name, 26)),
        s("text", { class: "bp-jobs", x: W, y: rowTop + 13, "text-anchor": "end" }, plural(r.jobs, "job")),
      );
    } else {
      kids.push(
        s("text", { class: all ? "bp-name bp-name-all" : "bp-name", x: 0, y: cy + 3.5 }, clip(name, 15)),
        s("text", { class: "bp-jobs", x: jobsX, y: cy + 3.5, "text-anchor": "end" }, String(r.jobs)),
      );
    }

    const x10 = xOf(r.p10);
    const x50 = xOf(r.p50);
    const x90 = xOf(r.p90);
    const xMean = xOf(r.mean);
    const xTail = xOf(tail);
    const xBoxL = hasIQR ? xOf(r.p25) : x10;
    const xBoxR = hasIQR ? xOf(r.p75) : x90;

    if (r.p10 === tail) {
      // Single value (e.g. one job): one crisp marker and its duration.
      kids.push(
        s("line", { x1: x50, x2: x50, y1: cy - 8, y2: cy + 8, stroke: "var(--foreground)", "stroke-width": 2.5, "stroke-linecap": "round" }),
        s("circle", { cx: x50, cy, r: 3.5, fill: color }),
      );
    } else {
      const wOp = all ? 0.55 : 0.75;
      // Dashed tail extension from p90 to p99/max.
      if (xTail - x90 > 2) {
        kids.push(s("line", { x1: x90, x2: xTail, y1: cy, y2: cy, stroke: color, "stroke-width": 1.25, "stroke-dasharray": "2 3", "stroke-opacity": all ? 0.45 : 0.6 }));
      }
      // Whiskers and end-caps: drawn outside the IQR box so the translucent box stays clean, and
      // an end-cap is skipped when the whisker has zero length (p10 == p25 or p75 == p90).
      if (hasIQR) {
        if (xBoxL - x10 > 1) {
          kids.push(
            s("line", { x1: x10, x2: xBoxL, y1: cy, y2: cy, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp }),
            s("line", { x1: x10, x2: x10, y1: cy - 5, y2: cy + 5, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp, "stroke-linecap": "round" }),
          );
        }
        if (x90 - xBoxR > 1) {
          kids.push(
            s("line", { x1: xBoxR, x2: x90, y1: cy, y2: cy, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp }),
            s("line", { x1: x90, x2: x90, y1: cy - 5, y2: cy + 5, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp, "stroke-linecap": "round" }),
          );
        }
      } else if (x90 - x10 > 1) {
        kids.push(
          s("line", { x1: x10, x2: x10, y1: cy - 5, y2: cy + 5, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp, "stroke-linecap": "round" }),
          s("line", { x1: x90, x2: x90, y1: cy - 5, y2: cy + 5, stroke: color, "stroke-width": 1.5, "stroke-opacity": wOp, "stroke-linecap": "round" }),
        );
      }
      // IQR box (p25 to p75, or p10 to p90 when older data lacks quartiles).
      if (xBoxR - xBoxL >= 1.5) {
        kids.push(
          s("rect", {
            x: xBoxL,
            y: cy - 7,
            width: xBoxR - xBoxL,
            height: 14,
            rx: 3,
            fill: color,
            "fill-opacity": all ? 0.14 : 0.24,
            stroke: color,
            "stroke-width": 1.5,
            "stroke-opacity": all ? 0.55 : 0.9,
          }),
        );
      }
      // Median bar (p50).
      kids.push(s("line", { x1: x50, x2: x50, y1: cy - 9, y2: cy + 9, stroke: "var(--foreground)", "stroke-width": 2.5, "stroke-linecap": "round" }));
      // Average (mean) hollow diamond.
      if (r.jobs > 1) {
        kids.push(s("polygon", { class: "bp-mean", points: `${xMean},${cy - 4} ${xMean + 4},${cy} ${xMean},${cy + 4} ${xMean - 4},${cy}` }));
      }
      // Tail dot (filled for p99, open circle for max under P99_JOBS).
      if (tail > r.p90 || (!isP99 && r.jobs > 1)) {
        kids.push(isP99 ? s("circle", { cx: xTail, cy, r: 3, fill: color }) : s("circle", { class: "bp-max", cx: xTail, cy, r: 3, stroke: color }));
      }
    }

    // Direct numeric labels: p50 above median (always), p90 above when clear, p10 left, tail right.
    const l50 = dur(r.p50);
    const w50 = tw(l50, 5.8);
    const cx50 = Math.min(plotRight - w50 / 2, Math.max(plotLeft + w50 / 2, x50));
    kids.push(s("text", { class: "bp-med-lbl", x: cx50, y: cy - 13, "text-anchor": "middle" }, l50));

    if (r.p90 > r.p50 && r.p90 < tail) {
      const l90 = dur(r.p90);
      const w90 = tw(l90, 5.4);
      const cx90 = Math.min(plotRight - w90 / 2, Math.max(plotLeft + w90 / 2, x90));
      if (cx90 - w90 / 2 >= cx50 + w50 / 2 + 6) {
        kids.push(s("text", { class: "bp-lbl", x: cx90, y: cy - 13, "text-anchor": "middle" }, l90));
      }
    }
    if (r.p10 < r.p50) {
      const l10 = dur(r.p10);
      if (x10 - 6 - tw(l10, 5.4) >= p10MinX) {
        kids.push(s("text", { class: "bp-lbl", x: x10 - 6, y: cy + 3.5, "text-anchor": "end" }, l10));
      }
    }
    if (tail > r.p50) {
      const lTail = isP99 ? dur(r.p99) : "max " + dur(r.max);
      kids.push(s("text", { class: "bp-lbl", x: xTail + 7, y: cy + 3.5, "text-anchor": "start" }, lTail));
    }

    // Full-row interactive hit target for hover, focus and tap.
    const tipText = rowTip(name, r, hasIQR);
    kids.push(
      s("rect", {
        class: "hit",
        x: 0,
        y: rowTop,
        width: W,
        height: rowH,
        rx: 4,
        tabindex: -1,
        "data-tip": tipText,
        "aria-label": tipText.replace(/\n/g, "; "),
      }),
    );
  });

  const hasP99 = rows.some(({ r }) => r.jobs >= P99_JOBS);
  const hasMax = rows.some(({ r }) => r.jobs < P99_JOBS && r.jobs > 1);
  return [
    rove(s("svg", { class: "bp-plot", viewBox: `0 0 ${W} ${height}`, role: "group", "aria-label": "Job run times (" + (scale === "linear" ? "linear" : "log") + " scale)" }, kids)),
    bpLegend(hasIQR, hasP99, hasMax),
  ];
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
    // Boxes count against the cap at their Full CPUs, in every mode.
    all.cpu += (idle / 3600) * (spec?.fullCpus || 0);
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
