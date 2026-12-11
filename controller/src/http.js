export const MAX_BODY_BYTES = 262144; // 256 KiB
// A page's control body, and a command result's body once encoded (docs/dashboard-cloud.md).
export const MAX_CONTROL_BYTES = 16384; // 16 KiB
export const MAX_RESULT_BODY_BYTES = 16384;
// A result's request: its body plus room for the {status, body} envelope, as boxd's MemServer allows.
export const MAX_RESULT_REQUEST_BYTES = MAX_RESULT_BODY_BYTES + 1024;
export const MAX_PAUSE_BYTES = 4096;
// The tier list's PUT and the page's POST (#537), as boxd's MemServer allows.
export const MAX_PRIORITIES_BYTES = 8192;
export const HOST_ID_RE = /^[a-z0-9-]{1,40}$/;

const JSON_HEADERS = { "content-type": "application/json; charset=utf-8" };

/**
 * Formats a Date as RFC 3339 UTC without fractional milliseconds.
 * @param {Date} date
 * @returns {string}
 */
export function toRFC3339(date) {
  return date.toISOString().replace(/\.\d{3}Z$/, "Z");
}

/**
 * Returns a JSON response with status and optional extra headers.
 * @param {number} status
 * @param {unknown} payload
 * @param {Record<string, string>} [extraHeaders]
 * @returns {Response}
 */
export function jsonResponse(status, payload, extraHeaders = {}) {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { ...JSON_HEADERS, ...extraHeaders },
  });
}

/**
 * Returns a controller-v1 error envelope response.
 * @param {number} status
 * @param {string} error
 * @param {string} message
 * @param {Record<string, string>} [extraHeaders]
 * @returns {Response}
 */
export function jsonError(status, error, message, extraHeaders = {}) {
  return jsonResponse(status, { error, message }, extraHeaders);
}

/**
 * Matches a controller-v1 route path. `methods` are the ones the route takes; `role` is the
 * bearer token it needs ("any" takes either).
 * @param {string} pathname
 * @returns {{ route: string, methods: string[], role?: "host" | "client" | "any", rawId?: string, rawCid?: string } | null}
 */
export function matchRoute(pathname) {
  if (pathname === "/v1/health") return { route: "health", methods: ["GET"] };
  if (pathname === "/v1/hosts") return { route: "hosts", methods: ["GET"], role: "client" };
  if (pathname === "/v1/usage") return { route: "usage", methods: ["GET"], role: "client" };
  if (pathname === "/v1/cloud/pause") return { route: "cloud_pause", methods: ["GET", "PUT"] };
  // The pause and the tier list (#537): either token reads them.
  if (pathname === "/v1/fleet") return { route: "fleet", methods: ["GET"], role: "any" };
  // Like the pause, only a host's token sets the list (boxd's owner page): agents hold the
  // client token, and the list decides where paid runs go.
  if (pathname === "/v1/fleet/priorities") return { route: "priorities", methods: ["PUT"], role: "host" };
  if (pathname === "/v1/notes") return { route: "notes", methods: ["GET"], role: "any" };
  let m = /^\/v1\/hosts\/([^/]*)\/state$/.exec(pathname);
  if (m) return { route: "host_state", methods: ["PUT"], role: "host", rawId: m[1] };
  // Turning a free host off can send runs to a paid one (#567), so it takes the list's token.
  m = /^\/v1\/hosts\/([^/]*)\/off$/.exec(pathname);
  if (m) return { route: "host_off", methods: ["PUT"], role: "host", rawId: m[1] };
  m = /^\/v1\/hosts\/([^/]*)\/notes$/.exec(pathname);
  if (m) return { route: "host_notes", methods: ["GET", "PUT"], rawId: m[1] };
  m = /^\/v1\/hosts\/([^/]*)\/notes\/log$/.exec(pathname);
  if (m) return { route: "note_log", methods: ["POST"], role: "client", rawId: m[1] };
  m = /^\/v1\/hosts\/([^/]*)\/commands$/.exec(pathname);
  if (m) return { route: "commands", methods: ["GET"], role: "host", rawId: m[1] };
  m = /^\/v1\/hosts\/([^/]*)\/commands\/([^/]*)\/result$/.exec(pathname);
  if (m) return { route: "command_result", methods: ["POST"], role: "host", rawId: m[1], rawCid: m[2] };
  return null;
}

/**
 * The bearer role a matched route needs for a method: GET /v1/cloud/pause takes either
 * token, and setting it takes the host's.
 * @param {{ route: string, role?: string }} matched
 * @param {string} method
 */
export function requiredRole(matched, method) {
  if (matched.route === "cloud_pause") return method === "GET" ? "any" : "host";
  // Notes are the client token's only write (#478): box on the laptop writes them for the
  // owner and for agents. A host's token reads them but can't change them.
  if (matched.route === "host_notes") return method === "GET" ? "any" : "client";
  return matched.role;
}

/**
 * Whether a path is the dashboard's API, which Cloudflare Access guards.
 * @param {string} pathname
 */
export function isApiPath(pathname) {
  return pathname === "/api" || pathname.startsWith("/api/");
}

const BOX_NAME_RE = /^[a-z][a-z0-9-]{0,62}$/;
// eslint-disable-next-line no-control-regex
const CONTROL_CHAR_RE = /[\u0000-\u001f\u007f-\u009f]/;

/**
 * The controls the page may send (docs/dashboard-cloud.md, "Phase B"), the list boxd checks
 * too (internal/boxd/commands.go). {name} is a box name, {key} a job key and {job} a queued
 * job's name (<box>.<id>), each one path segment.
 */
export const CONTROL_ROUTES = [
  ["api", "mode"],
  ["api", "machine", "name"],
  ["api", "machine", "updates"],
  ["api", "machine", "updates", "back"],
  ["api", "machine", "history"],
  ["api", "updates", "check"],
  ["api", "jobs", "{key}", "cancel"],
  ["api", "queue", "{job}", "cancel"],
  ["api", "queue", "{job}", "front"],
  ["api", "boxes", "{name}", "delete"],
  ["api", "boxes", "{name}", "extend"],
  ["api", "boxes", "{name}", "claim"],
  ["api", "boxes", "{name}", "evict-idle"],
  ["api", "boxes", "{name}", "evict-kept"],
  ["api", "boxes", "{name}", "pool-expiry"],
];

function decodeSegment(seg) {
  try {
    return decodeURIComponent(seg);
  } catch {
    return null;
  }
}

// A queued job's name, <box>.<id>, as boxd's validJob has it.
const QUEUED_JOB_RE = /^[a-z][a-z0-9-]*\.[0-9]{8}-[0-9]{6}-[0-9a-f]+$/;

// A dash.JobKey: box/id/started, with no empty, dot or control-character parts.
function validJobKey(key) {
  const parts = key.split("/");
  if (parts.length !== 3 || !BOX_NAME_RE.test(parts[0])) return false;
  return parts.every((p) => p !== "" && p !== "." && p !== ".." && !CONTROL_CHAR_RE.test(p));
}

/**
 * Matches a control path segment by segment, as boxd does: fixed segments must be exactly
 * the route's (an escaped slash or dot is not one), and a {name} or {key} segment must decode
 * to a box name or job key. Returns the path rebuilt from its parts, which is what is queued,
 * or null.
 * @param {string} pathname
 * @returns {string | null}
 */
export function matchControl(pathname) {
  if (!pathname.startsWith("/")) return null;
  const segs = pathname.slice(1).split("/");
  for (const route of CONTROL_ROUTES) {
    if (route.length !== segs.length) continue;
    const out = [];
    let ok = true;
    for (let i = 0; ok && i < route.length; i++) {
      const want = route[i];
      if (want === "{name}") {
        const v = decodeSegment(segs[i]);
        ok = v !== null && BOX_NAME_RE.test(v);
        out.push(v);
      } else if (want === "{job}") {
        const v = decodeSegment(segs[i]);
        ok = v !== null && QUEUED_JOB_RE.test(v);
        out.push(v);
      } else if (want === "{key}") {
        const v = decodeSegment(segs[i]);
        ok = v !== null && validJobKey(v);
        out.push(ok ? encodeURIComponent(v) : "");
      } else {
        ok = segs[i] === want;
        out.push(want);
      }
    }
    if (ok) return "/" + out.join("/");
  }
  return null;
}

export const COMMAND_ID_RE = /^c-[0-9a-f]{12}$/;

/**
 * Matches the dashboard API paths the controller answers. Everything else under /api/ is a
 * boxd path the controller doesn't serve.
 * @param {string} pathname
 * @returns {{ route: "state" | "cloud_pause" | "notes" | "priorities" | "host_off" | "command" | "job" | "control", methods: string[], id?: string, key?: string, path?: string } | null}
 */
export function matchApiRoute(pathname) {
  if (pathname === "/api/state") return { route: "state", methods: ["GET"] };
  if (pathname === "/api/cloud/pause") return { route: "cloud_pause", methods: ["POST"] };
  if (pathname === "/api/notes") return { route: "notes", methods: ["GET", "POST"] };
  if (pathname === "/api/fleet/priorities") return { route: "priorities", methods: ["POST"] };
  let m = /^\/api\/hosts\/([^/]+)\/off$/.exec(pathname);
  if (m) return { route: "host_off", methods: ["POST"], id: m[1] };
  m = /^\/api\/commands\/([^/]+)$/.exec(pathname);
  if (m) return { route: "command", methods: ["GET"], id: m[1] };
  const control = matchControl(pathname);
  if (control) return { route: "control", methods: ["POST"], path: control };
  m = /^\/api\/jobs\/([^/]+)$/.exec(pathname);
  if (m) {
    const key = decodeSegment(m[1]);
    if (key !== null) return { route: "job", methods: ["GET"], key };
  }
  return null;
}

/**
 * Reads a request body up to maxBytes, rejecting oversized Content-Length or streamed bytes.
 * @param {Request} request
 * @param {number} [maxBytes]
 * @returns {Promise<{ tooLarge: true } | { tooLarge: false, bytes: Uint8Array }>}
 */
export async function readLimitedBody(request, maxBytes = MAX_BODY_BYTES) {
  const clHeader = request.headers.get("content-length");
  if (clHeader !== null) {
    const declared = Number(clHeader);
    if (Number.isFinite(declared) && declared > maxBytes) {
      return { tooLarge: true };
    }
  }
  if (!request.body) {
    return { tooLarge: false, bytes: new Uint8Array(0) };
  }
  const reader = request.body.getReader();
  const chunks = [];
  let total = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        return { tooLarge: true };
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  if (chunks.length === 0) {
    return { tooLarge: false, bytes: new Uint8Array(0) };
  }
  if (chunks.length === 1) {
    return { tooLarge: false, bytes: chunks[0] };
  }
  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return { tooLarge: false, bytes: out };
}
