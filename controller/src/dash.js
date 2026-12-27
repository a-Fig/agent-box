// The dashboard's view of the cache (docs/dashboard-cloud.md, "Phase A"): every host's last
// reported dash.State joined into one, which the page reads as it reads boxd's.
import { isPlainObject } from "./http.js";

function list(value) {
  return Array.isArray(value) ? value : [];
}

function parseState(row) {
  try {
    const state = JSON.parse(row.state);
    return isPlainObject(state) ? state : null;
  } catch {
    return null;
  }
}

// Joins the hosts' cached states (rows of id, state as JSON text, and seen_at) into one dash.State.
//
// - machines, boxes and jobs are the hosts' lists joined, in host-ID order; each machine
//   carries its host's seenAt and stale (now - seenAt > staleMs);
// - updates comes from the most recently seen host that reports one;
// - now is the controller's clock, and source says the state came from here.
export function mergeStates(rows, now, staleMs, toRFC3339) {
  const nowMs = now.getTime();
  const machines = [];
  const boxes = [];
  const jobs = [];
  let updates;
  let updatesSeen = -Infinity;
  // Cloud hosts as box last reported them to any host (dash.CloudHost), the newest report per
  // name, and the controller usage from the host seen last: the page lists cloud hosts and their
  // pause switch from these.
  const cloud = new Map();
  const overflow = new Map(); // overflow hosts the same way (dash.OverflowHost), by ID
  let usage;
  let usageSeen = -Infinity;
  for (const row of [...rows].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))) {
    const state = parseState(row);
    if (!state) continue;
    const seenMs = Date.parse(row.seen_at);
    const stale = Number.isFinite(seenMs) ? nowMs - seenMs > staleMs : true;
    for (const m of list(state.machines)) {
      if (isPlainObject(m)) machines.push({ ...m, seenAt: row.seen_at, stale, controllerId: row.id });
    }
    boxes.push(...list(state.boxes));
    jobs.push(...list(state.jobs));
    if (isPlainObject(state.updates) && seenMs > updatesSeen) {
      updates = state.updates;
      updatesSeen = seenMs;
    }
    for (const c of list(state.cloud)) {
      if (!isPlainObject(c) || typeof c.name !== "string") continue;
      const prev = cloud.get(c.name);
      if (!prev || (Date.parse(c.reportedAt) || 0) > (Date.parse(prev.reportedAt) || 0)) cloud.set(c.name, c);
    }
    for (const o of list(state.overflow)) {
      if (!isPlainObject(o) || typeof o.id !== "string" || typeof o.name !== "string") continue;
      const prev = overflow.get(o.id);
      if (!prev || (Date.parse(o.reportedAt) || 0) > (Date.parse(prev.reportedAt) || 0)) overflow.set(o.id, o);
    }
    if (isPlainObject(state.controller) && seenMs > usageSeen) {
      usage = state.controller;
      usageSeen = seenMs;
    }
  }
  const merged = { machines, boxes, jobs };
  if (updates) merged.updates = updates;
  if (cloud.size) merged.cloud = [...cloud.values()].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  if (overflow.size) merged.overflow = [...overflow.values()].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  if (usage) merged.controller = usage;
  merged.now = toRFC3339(now);
  merged.source = "controller";
  return merged;
}

// Finds a job by key in the hosts' cached states, newest host first.
export function findJob(rows, key) {
  const newest = [...rows].sort((a, b) => (Date.parse(b.seen_at) || 0) - (Date.parse(a.seen_at) || 0));
  for (const row of newest) {
    const job = list(parseState(row)?.jobs).find((j) => isPlainObject(j) && j.key === key);
    if (job) return job;
  }
  return null;
}
