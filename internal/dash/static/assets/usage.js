// What jobs and boxes use (#337): History's tables of run times and of how full each size gets, its
// bars of how boxes spend their time, and a finished job's own use. boxd works them out over the
// whole range (internal/dash/summary.go); nothing here adds up buckets.

import { h, dur, bytes, plural, stamp } from "./dom.js";
import { hint } from "./tip.js";

export { runTimesTable, sizeUseTable, boxTimeBars, jobUse, RUN_BY };

const SIZES = ["small", "medium", "large", "gpu"];
const bySize = (a, b) => SIZES.indexOf(a) - SIZES.indexOf(b);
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
const RESULT = { pass: "Passed", fail: "Failed" };

function runTimesTable(rt, by) {
  if (!rt?.all?.jobs) return none("No job passed or failed in this range.");
  const names = Object.keys(rt[by] || {});
  if (by === "bySize") names.sort(bySize);
  else if (by === "byResult") names.sort().reverse(); // passed first
  else names.sort((a, b) => rt[by][b].jobs - rt[by][a].jobs);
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
    [line("All jobs", rt.all), ...names.slice(0, 8).map((k) => line(RESULT[k] || k || "(none)", rt[by][k]))],
  );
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
