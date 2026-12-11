// Which hosts the owner turned off (#567): host ID to who and when. box starts no new run on
// one. The same rules as internal/controller/hostoff.go, which boxd's manager applies. Both are
// tested against docs/protocol/controller-v1/host-off.json and fleet-off.json.
import { MAX_PRIORITIES_BY } from "./priorities.js";

export const MAX_OFF_HOSTS = 64;

function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

/**
 * Checks an {off, by} body. Returns off and by trimmed, or { error } with the message for a 400.
 * @param {unknown} body
 * @returns {{ off: boolean, by: string } | { error: string }}
 */
export function checkHostOff(body) {
  if (!isPlainObject(body) || typeof body.off !== "boolean" || (body.by != null && typeof body.by !== "string")) {
    return { error: "The body needs a boolean off, and optionally a string by." };
  }
  const by = (body.by ?? "").trim();
  if ([...by].length > MAX_PRIORITIES_BY) {
    return { error: `by is at most ${MAX_PRIORITIES_BY} characters.` };
  }
  return { off: body.off, by };
}

/**
 * hosts, a map of host ID to {by, at}, with id turned off or on; or { error } for a 400. The IDs
 * are sorted as Go writes a map.
 * @param {Record<string, { by?: string, at: string }>} hosts
 */
export function withHostOff(hosts, id, { off, by }, at) {
  const entries = Object.entries(hosts).filter(([k]) => k !== id);
  if (off) entries.push([id, by ? { by, at } : { at }]);
  if (entries.length > MAX_OFF_HOSTS) {
    return { error: `${MAX_OFF_HOSTS} hosts are off already, the most there can be.` };
  }
  entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  return { hosts: Object.fromEntries(entries) };
}
