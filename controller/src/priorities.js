// The fleet's tier list (#537): host ID to priority, higher first. The same rules as
// internal/controller/priorities.go, which boxd's manager applies. Both are tested against
// docs/protocol/controller-v1/priorities.json and fleet.json.
import { HOST_ID_RE } from "./http.js";

export const MAX_PRIORITY_HOSTS = 64;
export const MAX_PRIORITY = 1000; // a priority is from -MAX_PRIORITY to MAX_PRIORITY
export const MAX_PRIORITIES_BY = 100; // characters

function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

/**
 * Checks a {hosts, by} body. Returns the list, its IDs sorted as Go writes a map, and by
 * trimmed; or { error } with the message for a 400.
 * @param {unknown} body
 * @returns {{ hosts: Record<string, number>, by: string } | { error: string }}
 */
export function checkPriorities(body) {
  if (!isPlainObject(body) || !isPlainObject(body.hosts) || (body.by != null && typeof body.by !== "string")) {
    return { error: "The body needs hosts, an object of host IDs to priorities, and optionally a string by." };
  }
  const entries = Object.entries(body.hosts);
  if (entries.length > MAX_PRIORITY_HOSTS) {
    return { error: `The list has ${entries.length} hosts; it takes at most ${MAX_PRIORITY_HOSTS}.` };
  }
  for (const [id, v] of entries) {
    if (!HOST_ID_RE.test(id)) {
      return { error: `${JSON.stringify(id)} isn't a host ID: it needs 1 to 40 of a-z, 0-9 and -.` };
    }
    if (!Number.isInteger(v) || Math.abs(v) > MAX_PRIORITY) {
      return { error: `${id}'s priority must be an integer from ${-MAX_PRIORITY} to ${MAX_PRIORITY}.` };
    }
  }
  const by = (body.by ?? "").trim();
  if ([...by].length > MAX_PRIORITIES_BY) {
    return { error: `by is at most ${MAX_PRIORITIES_BY} characters.` };
  }
  entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  return { hosts: Object.fromEntries(entries), by };
}

/**
 * The list as priorities.json has it: hosts, then by and at once someone has set it.
 * @param {{ hosts: Record<string, number>, by?: string, at?: string }} p
 */
export function prioritiesJSON(p) {
  const out = { hosts: p.hosts };
  if (p.by) out.by = p.by;
  if (p.at) out.at = p.at;
  return out;
}
