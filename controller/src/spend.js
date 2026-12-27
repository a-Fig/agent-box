// What each cloud host has spent this month, and what runs there now (#874, docs/cloud.md): the same
// rules as internal/controller/spend.go, which boxd's manager applies. Both are tested against
// docs/protocol/controller-v1/spend-scenario.json.
//
// A host's month is the sum of:
// - its sources: whoever keeps a count of ended jobs reports it whole, each time, and its last
//   figure holds, since a runner may count a job at its dearest first and lower it later. A runner
//   of its own is one source; where box is the runner, each laptop's file is one.
// - owed: jobs that ended, or whose laptop went away, that no source has counted yet, at what box
//   said they cost a second.
// - the jobs running there, which are the queue's started tickets, at the same rate.
// When unsure it counts more: the report that comes with a job's start was read a while before, so
// it can only raise its source's figure.
//
// Times are Unix milliseconds.
import { isPlainObject, toRFC3339, TICKET_JOB_RE } from "./http.js";

const MAX_USD = 1e6;
const MAX_RATE_USD = 1; // a second
const MAX_SPEND_SEC = 8 * 24 * 3600;
const MAX_SPEND_HOSTS = 64;
const MAX_SOURCES = 64;
const MAX_JOBS = 100;
const SOURCE_RE = /^[a-z0-9-]{1,40}$/;

// A box from before this says nothing of a cloud run's cost, so its runs count at these until a
// source has counted them: the dearest a cloud host's sizes were on 2026-12-26 (Modal's Sandboxes).
const OLD_BOX_RATE_USD = 1.5 / 3600;
const OLD_BOX_GPU_RATE_USD = 2.5 / 3600;

// How long the line leaves out a host for a cap or a count it was last told of. Then a run is
// offered it again, and its box asks the runner, whose own limits may have changed.
const SPEND_FRESH_MS = 15 * 60_000;

const round = (usd) => Math.round(usd * 1e6) / 1e6;
const monthOf = (ms) => toRFC3339(new Date(ms)).slice(0, 7);

// Checks what box reports of a host. starting: it comes with a job's start, and says what the job
// can cost. Returns { report } or { error }.
export function checkReport(b, starting) {
  const from = (v, min, max) => typeof v === "number" && v >= min && v <= max;
  const whole = (v, min, max) => Number.isSafeInteger(v) && from(v, min, max);
  const jobs = b?.jobs ?? [];
  if (
    !isPlainObject(b) || typeof b.source !== "string" || !SOURCE_RE.test(b.source) ||
    typeof (b.laptop ?? "") !== "string" || [...(b.laptop ?? "")].length > 100 ||
    typeof (b.whole ?? false) !== "boolean" || typeof b.month !== "string" || !/^\d{4}-\d{2}$/.test(b.month) ||
    !from(b.spentUSD, 0, MAX_USD) || !from(b.capUSD ?? 0, 0, MAX_USD) || !from(b.adjustUSD ?? 0, -MAX_USD, MAX_USD) ||
    !whole(b.running ?? 0, 0, 1e6) || !whole(b.maxConcurrent ?? 0, 0, 1e6) ||
    !Array.isArray(jobs) || jobs.length > MAX_JOBS || !jobs.every((j) => typeof j === "string" && TICKET_JOB_RE.test(j))
  ) {
    return { error: "A spend report needs source, month and spentUSD, and optionally laptop, whole, running, capUSD, maxConcurrent, adjustUSD and jobs." };
  }
  const report = {
    source: b.source,
    laptop: b.laptop ?? "",
    whole: b.whole ?? false,
    month: b.month,
    spentUSD: b.spentUSD,
    running: b.running ?? 0,
    capUSD: b.capUSD ?? 0,
    maxConcurrent: b.maxConcurrent ?? 0,
    adjustUSD: b.adjustUSD ?? 0, // a correction the source holds itself
    jobs,
  };
  if (starting) {
    if (!from(b.rateUSD, 0, MAX_RATE_USD) || !whole(b.maxSec, 1, MAX_SPEND_SEC)) {
      return { error: "A job's start needs rateUSD, what it costs a second, and maxSec, the longest it can cost that." };
    }
    report.rateUSD = b.rateUSD;
    report.maxSec = b.maxSec;
  }
  return { report };
}

// What a run from a box from before this is taken to cost.
export function oldBoxCost(t, limits) {
  const sec = t.timeoutSec || limits?.maxTimeoutSec || 24 * 3600;
  return { source: "", laptop: t.agent.host ?? "", rateUSD: t.gpu ? OLD_BOX_GPU_RATE_USD : OLD_BOX_RATE_USD, maxSec: sec + 600 };
}

// What a started ticket has cost at the time at.
const costAt = (t, at) => t.spend.rateUSD * Math.min(Math.max(0, at - t.startedAt) / 1000, t.spend.maxSec);

export class Spend {
  #hosts; // {id: {month, sources: {source: {usd, adjustUSD}}, owed: [{job, source, laptop, usd, at}], capUSD,
  // maxConcurrent, at}}; at is the last report, or refused start

  constructor(hosts) {
    this.#hosts = hosts;
  }

  toJSON() {
    return this.#hosts;
  }

  // The host's entry for this month: a new month starts from nothing.
  #entry(id, now) {
    const month = monthOf(now);
    const had = Object.hasOwn(this.#hosts, id);
    const e = had ? this.#hosts[id] : { month, sources: {}, owed: [], capUSD: 0, maxConcurrent: 0, at: 0 };
    if (!had) this.#hosts[id] = e;
    if (e.month !== month) {
      e.month = month;
      e.sources = {};
      e.owed = e.owed.filter((o) => monthOf(o.at) === month);
    }
    return e;
  }

  // Takes a report. starting: it came with a job's start. Returns the message for a 400, or "".
  report(id, r, starting, now) {
    if (!Object.hasOwn(this.#hosts, id) && Object.keys(this.#hosts).length >= MAX_SPEND_HOSTS) return "Too many hosts have a spend.";
    const e = this.#entry(id, now);
    if (!Object.hasOwn(e.sources, r.source) && Object.keys(e.sources).length >= MAX_SOURCES) return "Too many sources count this host's spend.";
    e.capUSD = r.capUSD;
    e.maxConcurrent = r.maxConcurrent;
    e.at = now;
    if (r.month !== e.month) return ""; // read just before a month's end, or by a wrong clock
    const last = starting && Object.hasOwn(e.sources, r.source) ? e.sources[r.source].usd : 0;
    e.sources[r.source] = { usd: Math.max(last, r.spentUSD), adjustUSD: r.adjustUSD };
    // The report has the jobs it names. With none running there, it has every one of its own, except
    // one that came and went since a start's report was read.
    const its = (o) => r.whole || (o.source ? o.source === r.source : o.laptop === r.laptop);
    e.owed = e.owed.filter((o) => !r.jobs.includes(o.job) && !(!starting && r.running === 0 && its(o)));
    return "";
  }

  // A started ticket ended at the time at, and no source has counted it yet.
  owe(t, at, now) {
    const e = this.#entry(t.host, now);
    if (monthOf(at) !== e.month) return;
    e.owed = e.owed.filter((o) => o.job !== t.job);
    e.owed.push({ job: t.job, source: t.spend.source, laptop: t.spend.laptop, usd: round(costAt(t, at)), at });
  }

  // The host's month as pages and box show it, undefined before anything is known of it. spentUSD
  // has the owner's correction, adjustUSD.
  view(id, tickets, limits, now) {
    const started = tickets.filter((t) => t.state === "started" && t.host === id && t.spend);
    if (!Object.hasOwn(this.#hosts, id) && !started.length) return undefined;
    const e = this.#entry(id, now);
    let running = 0;
    for (const t of started) running += costAt(t, now);
    let spent = 0;
    let adjust = 0;
    for (const source of Object.keys(e.sources).sort()) {
      spent += e.sources[source].usd;
      adjust += e.sources[source].adjustUSD;
    }
    if (limits?.spentAdjust?.month === e.month) adjust = limits.spentAdjust.usd;
    spent += adjust;
    for (const o of e.owed) spent += o.usd;
    return {
      month: e.month,
      // What the settled spend can't absorb of a correction comes off the running jobs'.
      spentUSD: round(Math.max(0, spent)),
      runningUSD: round(Math.max(0, running + Math.min(0, spent))),
      adjustUSD: adjust,
      running: started.length,
      capUSD: limits?.capUSD ?? e.capUSD,
      maxConcurrent: limits?.maxConcurrent ?? e.maxConcurrent,
    };
  }

  // Why the host takes no new job, "" when it does: { why, message }.
  refuses(id, tickets, limits, now) {
    const v = this.view(id, tickets, limits, now);
    if (v?.capUSD > 0 && v.spentUSD + v.runningUSD >= v.capUSD) {
      return { why: "cap", message: `It reached its monthly cap (~$${(v.spentUSD + v.runningUSD).toFixed(2)} of $${v.capUSD.toFixed(2)}).` };
    }
    if (v?.maxConcurrent > 0 && v.running >= v.maxConcurrent) {
      return { why: "busy", message: `It runs all the jobs it may at once (${v.running} of ${v.maxConcurrent}).` };
    }
    return { why: "", message: "" };
  }

  // Why the line leaves the host out, "" when it doesn't.
  leavesOut(id, tickets, limits, now) {
    const fresh = Object.hasOwn(this.#hosts, id) && now - this.#hosts[id].at < SPEND_FRESH_MS;
    return fresh ? this.refuses(id, tickets, limits, now).why : "";
  }

  // A start was refused at the time now, so the line leaves the host out for a while.
  refused(id, now) {
    this.#entry(id, now).at = now;
  }

  // GET /v1/fleet's spend: every host whose month a source counts. With none, only runs of boxes
  // from before this are known, and the figure would be too low to show.
  all(tickets, limits, now) {
    const out = {};
    for (const id of Object.keys(this.#hosts).sort()) {
      const v = this.view(id, tickets, limits[id], now);
      if (Object.keys(this.#hosts[id].sources).length) out[id] = v;
    }
    return out;
  }
}
