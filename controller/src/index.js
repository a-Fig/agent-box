import { createAccessVerifier, parseOwners } from "./access.js";
import { Fleet } from "./fleet.js";
import { keptGet, keptPut, keptUpload, sweepKept } from "./kept.js";
import { MAX_NOTES_REQUEST_BYTES } from "./notes.js";
import {
  HOST_ID_RE,
  MAX_BODY_BYTES,
  MAX_CHECK_BYTES,
  MAX_CONTROL_BYTES,
  MAX_PAUSE_BYTES,
  MAX_PRIORITIES_BYTES,
  MAX_RESULT_REQUEST_BYTES,
  MAX_TICKET_BYTES,
  isApiPath,
  jsonError,
  jsonResponse,
  matchRoute,
  readLimitedBody,
  requiredRole,
} from "./http.js";

export { Fleet };

const encoder = new TextEncoder();

// Constant-time UTF-8 string comparison; a missing or empty string never matches.
export function constantTimeEqual(a, b) {
  if (typeof a !== "string" || typeof b !== "string" || a.length === 0 || b.length === 0) {
    return false;
  }
  const ab = encoder.encode(a);
  const bb = encoder.encode(b);
  const maxLen = Math.max(ab.length, bb.length);
  let diff = ab.length ^ bb.length;
  for (let i = 0; i < maxLen; i++) {
    diff |= (ab[i] ?? 0) ^ (bb[i] ?? 0);
  }
  return diff === 0;
}

function extractBearer(request) {
  const header = request.headers.get("authorization");
  if (!header) return "";
  const m = /^Bearer\s+(.+)$/i.exec(header);
  return m ? m[1] : "";
}

// requiredRole is "host", "client" or "any" (either token).
function authorize(request, env, requiredRole) {
  const token = extractBearer(request);
  const isHost = constantTimeEqual(token, env?.HOST_TOKEN);
  const isClient = constantTimeEqual(token, env?.CLIENT_TOKEN);
  if (requiredRole === "any") {
    if (isHost) return { ok: true, role: "host" };
    if (isClient) return { ok: true, role: "client" };
  } else if (requiredRole === "host") {
    if (isHost) return { ok: true, role: "host" };
    if (isClient) return { ok: false, response: jsonError(403, "forbidden", "Token lacks permission for this endpoint.") };
  } else {
    if (isClient) return { ok: true, role: "client" };
    if (isHost) return { ok: false, response: jsonError(403, "forbidden", "Token lacks permission for this endpoint.") };
  }
  return { ok: false, response: jsonError(401, "unauthorized", "Missing or invalid bearer token.") };
}

function fleetStub(env) {
  return env.FLEET.get(env.FLEET.idFromName("fleet"));
}

function nonEmpty(value) {
  return typeof value === "string" && value.trim() !== "";
}

// The dashboard's /api/*: the owner's browser, behind Cloudflare Access. Every request's
// Access token is checked here (docs/dashboard-cloud.md, "Login: Cloudflare Access"), then the
// request goes to the Fleet Durable Object, which marks the viewer and answers it.
async function handleApi(request, env, verify) {
  const owners = parseOwners(env?.OWNERS);
  if (!nonEmpty(env?.ACCESS_TEAM) || !nonEmpty(env?.ACCESS_AUD) || owners.size === 0) {
    return jsonError(503, "not_configured", "Cloudflare Access isn't configured: set ACCESS_TEAM, ACCESS_AUD and OWNERS.");
  }
  const token = request.headers.get("cf-access-jwt-assertion");
  if (!token) {
    return jsonError(401, "unauthorized", "Missing or invalid Cloudflare Access token.");
  }
  const checked = await verify(token, { team: env.ACCESS_TEAM, aud: env.ACCESS_AUD.trim() });
  if (!checked.ok) {
    return jsonError(401, "unauthorized", "Missing or invalid Cloudflare Access token.");
  }
  if (!owners.has(checked.email.toLowerCase())) {
    return jsonError(403, "forbidden", "This Access login isn't one of the controller's owners.");
  }
  // The Fleet object trusts x-controller-by as the verified Access email: only this Worker
  // can reach it, and it sets the header itself.
  // x-controller-role is for a Fleet still on the old code mid-rollout: drop it once this is deployed.
  const headers = new Headers({ "x-controller-role": "owner", "x-controller-by": checked.email });
  for (const name of ["content-type", "x-agent-box", "x-agent-box-host"]) {
    const value = request.headers.get(name);
    if (value !== null) headers.set(name, value);
  }
  const url = new URL(request.url);
  let body;
  if (request.method === "POST") {
    const limit = url.pathname === "/api/fleet/priorities" ? MAX_PRIORITIES_BYTES : MAX_CONTROL_BYTES;
    const limited = await readLimitedBody(request, limit);
    if (limited.tooLarge) {
      return jsonError(413, "too_large", `Request body exceeds the ${limit}-byte limit.`);
    }
    body = limited.bytes;
  }
  return fleetStub(env).fetch(new Request(url.toString(), { method: request.method, headers, body }));
}

// Makes the Worker. Tests pass their own Access verifier as options.verifyAccess (its JWKS fetch
// and clock) and options.now; deployed, one verifier and its key cache live for the isolate.
export function makeWorker(options = {}) {
  const verifyAccess = options.verifyAccess ?? createAccessVerifier();
  const now = options.now ?? (() => new Date());
  return {
    // controller-v1 under /v1/, the dashboard's API under /api/. The page itself is Workers
    // Static Assets, served before the Worker runs.
    async fetch(request, env) {
      const url = new URL(request.url);
      if (isApiPath(url.pathname)) {
        return handleApi(request, env, verifyAccess);
      }
      return handleV1(request, env, url, now);
    },
    // The hourly cron in wrangler.jsonc.
    async scheduled(_event, env) {
      await sweepKept(env, now());
    },
  };
}

// The routes that take a body, and its limit in bytes.
const BODY_LIMITS = {
  host_state: MAX_BODY_BYTES,
  command_result: MAX_RESULT_REQUEST_BYTES,
  cloud_pause: MAX_PAUSE_BYTES,
  priorities: MAX_PRIORITIES_BYTES,
  host_off: MAX_PAUSE_BYTES,
  host_limits: MAX_PAUSE_BYTES,
  host_spend: MAX_TICKET_BYTES,
  host_notes: MAX_NOTES_REQUEST_BYTES,
  note_log: MAX_NOTES_REQUEST_BYTES,
  queue: MAX_TICKET_BYTES,
  queue_check: MAX_CHECK_BYTES,
  queue_start: MAX_TICKET_BYTES,
  queue_release: MAX_TICKET_BYTES,
  queue_front: MAX_TICKET_BYTES,
  kept: MAX_PAUSE_BYTES,
};

async function handleV1(request, env, url, now) {
  const matched = matchRoute(url.pathname);
  if (!matched) {
    return jsonError(404, "not_found", "Unknown route.");
  }
  if (!matched.methods.includes(request.method)) {
    return jsonError(405, "method_not_allowed", "Method not allowed.", { Allow: matched.methods.join(", ") });
  }
  if (matched.route === "health") {
    return jsonResponse(200, { ok: true, protocol: 1 });
  }
  if (matched.route === "kept" && request.method === "PUT") { // a job's machine, which holds no token
    return keptPut(request, env, url, matched.job, now());
  }

  const auth = authorize(request, env, requiredRole(matched, request.method));
  if (!auth.ok) {
    return auth.response;
  }

  if (matched.rawId !== undefined && !HOST_ID_RE.test(matched.rawId)) {
    return jsonError(400, "bad_request", "Invalid host ID.");
  }

  const headers = new Headers();
  const contentType = request.headers.get("content-type");
  if (contentType) headers.set("content-type", contentType);
  headers.set("x-controller-role", auth.role);

  let body;
  const limit = BODY_LIMITS[matched.route];
  if (limit !== undefined && request.method !== "GET") {
    const limited = await readLimitedBody(request, limit);
    if (limited.tooLarge) {
      return jsonError(413, "too_large", `Request body exceeds the ${limit}-byte limit.`);
    }
    body = limited.bytes;
  }

  if (matched.route === "kept") {
    return request.method === "GET" ? keptGet(env, matched.job, now()) : keptUpload(env, matched.job, body, now());
  }
  return fleetStub(env).fetch(new Request(url.toString(), {
    method: request.method,
    headers,
    body,
  }));
}

export default makeWorker();
