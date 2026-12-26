// The limits a cloud host's page sets (#564): host ID to {capUSD, maxConcurrent, maxTimeoutSec,
// keepSec, by, at}, each limit only if it was set. box gives them to the runner before it next
// starts a job there. The same rules as internal/controller/limits.go, which boxd's manager
// applies. Both are tested against docs/protocol/controller-v1/host-limits.json and
// fleet-limits.json.
import { isPlainObject } from "./http.js";
import { MAX_PRIORITIES_BY } from "./priorities.js";

export const MAX_LIMIT_HOSTS = 64;

const MAX_CAP_USD = 1e6;
const WHOLE = [
  ["maxConcurrent", 1, 100],
  ["maxTimeoutSec", 1, 86400],
  ["keepSec", 0, 86400],
];
const NAMES = ["capUSD", ...WHOLE.map(([name]) => name)];

// Checks a body. Returns { limits, by } with the limits it gives, or { error } with the message for
// a 400. A null is a limit not given.
export function checkLimits(body) {
  const given = isPlainObject(body) ? NAMES.filter((n) => body[n] != null) : [];
  if (!isPlainObject(body) || given.some((n) => typeof body[n] !== "number") || (body.by != null && typeof body.by !== "string")) {
    return { error: "The body needs numbers: capUSD, maxConcurrent, maxTimeoutSec or keepSec, and optionally a string by." };
  }
  if (!given.length) return { error: "The body needs at least one of capUSD, maxConcurrent, maxTimeoutSec and keepSec." };
  if (body.capUSD != null && !(body.capUSD >= 0 && body.capUSD <= MAX_CAP_USD)) {
    return { error: `capUSD must be from 0 to ${MAX_CAP_USD}.` };
  }
  for (const [name, min, max] of WHOLE) {
    const v = body[name];
    if (v != null && !(Number.isInteger(v) && v >= min && v <= max)) {
      return { error: `${name} must be a whole number from ${min} to ${max}.` };
    }
  }
  const by = (body.by ?? "").trim();
  if ([...by].length > MAX_PRIORITIES_BY) return { error: `by is at most ${MAX_PRIORITIES_BY} characters.` };
  return { limits: Object.fromEntries(given.map((n) => [n, body[n]])), by };
}

// { hosts, set }: the map with the limits given for id set and its others kept, and id's entry; or
// { error } for a 400. Fields and IDs are in the order Go writes them.
export function withLimits(hosts, id, { limits, by }, at) {
  const all = { ...hosts[id], ...limits };
  const set = Object.fromEntries(NAMES.filter((n) => all[n] != null).map((n) => [n, all[n]]));
  if (by) set.by = by;
  set.at = at;
  const entries = [...Object.entries(hosts).filter(([k]) => k !== id), [id, set]];
  if (entries.length > MAX_LIMIT_HOSTS) {
    return { error: `${MAX_LIMIT_HOSTS} hosts have limits already, the most there can be.` };
  }
  entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  return { hosts: Object.fromEntries(entries), set };
}
