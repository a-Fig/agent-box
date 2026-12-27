export const MAX_BODY_BYTES = 262144; // 256 KiB
// A page's control body, and a command result's body once encoded (docs/dashboard-cloud.md).
export const MAX_CONTROL_BYTES = 16384; // 16 KiB
export const MAX_RESULT_BODY_BYTES = 16384;
// A result's request: its body plus room for the {status, body} envelope.
export const MAX_RESULT_REQUEST_BYTES = MAX_RESULT_BODY_BYTES + 1024;
export const MAX_PAUSE_BYTES = 4096;
// The tier list's PUT and the page's POST (#537), as boxd's MemServer allows.
export const MAX_PRIORITIES_BYTES = 8192;
// A queue ticket, and a check of many (#844).
export const MAX_TICKET_BYTES = 8192;
export const MAX_CHECK_BYTES = 32768;
export const HOST_ID_RE = /^[a-z0-9-]{1,40}$/;
export const TICKET_JOB_RE = /^[a-z0-9][a-z0-9-]{0,62}\.[0-9a-zA-Z-]{1,64}$/; // <box>.<id>

const JSON_HEADERS = { "content-type": "application/json; charset=utf-8" };

export function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

// RFC 3339 UTC without fractional seconds.
export function toRFC3339(date) {
  return date.toISOString().replace(/\.\d{3}Z$/, "Z");
}

export function jsonResponse(status, payload, extraHeaders = {}) {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { ...JSON_HEADERS, ...extraHeaders },
  });
}

// A controller-v1 error envelope.
export function jsonError(status, error, message, extraHeaders = {}) {
  return jsonResponse(status, { error, message }, extraHeaders);
}

// Matches a controller-v1 route path to { route, methods, role, rawId, rawCid, job }, or null. methods
// are the ones the route takes; role is the bearer token it needs, "host", "client" or "any"
// (either), and requiredRole has it where it depends on the method.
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
  // The queue (#844): agents' token adds tickets. Either asks about them, starts and drops them,
  // since a PC does so for the runs in its own queue (#850). Who goes first is the owner's to say,
  // so moving one to the front takes a host's.
  if (pathname === "/v1/queue") return { route: "queue", methods: ["POST"], role: "client" };
  if (pathname === "/v1/queue/check") return { route: "queue_check", methods: ["POST"], role: "any" };
  let m = /^\/v1\/queue\/([^/]+)(?:\/(start|release|front))?$/.exec(pathname);
  if (m && TICKET_JOB_RE.test(m[1])) {
    if (!m[2]) return { route: "queue_drop", methods: ["DELETE"], role: "any", job: m[1] };
    return { route: `queue_${m[2]}`, methods: ["POST"], role: m[2] === "front" ? "host" : "any", job: m[1] };
  }
  // Cloud jobs' kept files (kept.js). A PUT is a job's upload: its signed address is what lets it in.
  m = /^\/v1\/kept\/([^/]+)$/.exec(pathname);
  if (m && TICKET_JOB_RE.test(m[1])) return { route: "kept", methods: ["GET", "POST", "PUT"], role: "client", job: m[1] };
  m = /^\/v1\/hosts\/([^/]*)\/state$/.exec(pathname);
  if (m) return { route: "host_state", methods: ["PUT"], role: "host", rawId: m[1] };
  // Turning a free host off can send runs to a paid one (#567), so it takes the list's token.
  m = /^\/v1\/hosts\/([^/]*)\/off$/.exec(pathname);
  if (m) return { route: "host_off", methods: ["PUT"], role: "host", rawId: m[1] };
  // A cap is money, so agents' token can't change it (#564).
  m = /^\/v1\/hosts\/([^/]*)\/limits$/.exec(pathname);
  if (m) return { route: "host_limits", methods: ["PUT"], role: "host", rawId: m[1] };
  // What a cloud host has spent, which box counts or asks the runner for (#874): agents' token can
  // only add to it, and the owner's correction is a limit.
  m = /^\/v1\/hosts\/([^/]*)\/spend$/.exec(pathname);
  if (m) return { route: "host_spend", methods: ["POST"], role: "client", rawId: m[1] };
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

// The bearer role a matched route needs for a method: GET /v1/cloud/pause takes either token,
// and setting it takes the host's.
export function requiredRole(matched, method) {
  if (matched.route === "cloud_pause") return method === "GET" ? "any" : "host";
  // Notes are the client token's only write (#478): box on the laptop writes them for the
  // owner and for agents. A host's token reads them but can't change them.
  if (matched.route === "host_notes") return method === "GET" ? "any" : "client";
  return matched.role;
}

// Whether a path is the dashboard's API, which Cloudflare Access guards.
export function isApiPath(pathname) {
  return pathname === "/api" || pathname.startsWith("/api/");
}

function decodeSegment(seg) {
  try {
    return decodeURIComponent(seg);
  } catch {
    return null;
  }
}

export const COMMAND_ID_RE = /^c-[0-9a-f]{12}$/;

/**
 * Matches the dashboard API paths the controller answers. Any other POST is a control, queued
 * for its host with the path as sent: boxd has the list of controls and refuses the rest
 * (allowedCommand in internal/boxd/commands.go). Any other GET is a boxd path the controller
 * doesn't serve.
 * @param {string} pathname
 * @param {string} method
 * @returns {{ route: "state" | "cloud_pause" | "notes" | "priorities" | "host_off" | "host_limits" | "queue_front" | "queue_drop" | "command" | "job" | "control", methods: string[], id?: string, job?: string, key?: string, path?: string } | null}
 */
export function matchApiRoute(pathname, method) {
  if (pathname === "/api/state") return { route: "state", methods: ["GET"] };
  if (pathname === "/api/cloud/pause") return { route: "cloud_pause", methods: ["POST"] };
  if (pathname === "/api/notes") return { route: "notes", methods: ["GET", "POST"] };
  if (pathname === "/api/fleet/priorities") return { route: "priorities", methods: ["POST"] };
  let m = /^\/api\/hosts\/([^/]+)\/off$/.exec(pathname);
  if (m) return { route: "host_off", methods: ["POST"], id: m[1] };
  m = /^\/api\/hosts\/([^/]+)\/limits$/.exec(pathname);
  if (m) return { route: "host_limits", methods: ["POST"], id: m[1] };
  m = /^\/api\/fleet\/queue\/([^/]+)\/(front|cancel)$/.exec(pathname);
  if (m && TICKET_JOB_RE.test(m[1])) return { route: m[2] === "front" ? "queue_front" : "queue_drop", methods: ["POST"], job: m[1] };
  m = /^\/api\/commands\/([^/]+)$/.exec(pathname);
  if (m) return { route: "command", methods: ["GET"], id: m[1] };
  m = /^\/api\/jobs\/([^/]+)$/.exec(pathname);
  if (m) {
    const key = decodeSegment(m[1]);
    if (key !== null) return { route: "job", methods: ["GET"], key };
  }
  if (method === "POST") return { route: "control", methods: ["POST"], path: pathname };
  return null;
}

// Reads a request body up to maxBytes, refusing one whose Content-Length or streamed bytes are
// more: { tooLarge: true } or { tooLarge: false, bytes }.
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
  return { tooLarge: false, bytes: new Uint8Array(await new Blob(chunks).arrayBuffer()) };
}
