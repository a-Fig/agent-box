import { createAccessVerifier, parseOwners } from "./access.js";
import { Fleet } from "./fleet.js";
import { HOST_ID_RE, MAX_BODY_BYTES, isApiPath, jsonError, jsonResponse, matchRoute, readLimitedBody } from "./http.js";

export { Fleet };

const encoder = new TextEncoder();

/**
 * Constant-time UTF-8 string comparison; rejects missing or empty strings fail-closed.
 * @param {unknown} a
 * @param {unknown} b
 * @returns {boolean}
 */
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

function authorize(request, env, requiredRole) {
  const token = extractBearer(request);
  const isHost = constantTimeEqual(token, env?.HOST_TOKEN);
  const isClient = constantTimeEqual(token, env?.CLIENT_TOKEN);
  if (requiredRole === "host") {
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
  const url = new URL(request.url);
  return fleetStub(env).fetch(new Request(url.toString(), {
    method: request.method,
    headers: { "x-controller-role": "owner" },
  }));
}

/**
 * Makes the Worker. Tests pass their own Access verifier (its JWKS fetch and clock); deployed,
 * one verifier and its key cache live for the isolate.
 * @param {{ verifyAccess?: ReturnType<typeof createAccessVerifier> }} [options]
 */
export function makeWorker(options = {}) {
  const verifyAccess = options.verifyAccess ?? createAccessVerifier();
  return {
    /**
     * Cloudflare Worker entrypoint: controller-v1 under /v1/, the dashboard's API under /api/.
     * The page itself is Workers Static Assets, served before the Worker runs.
     * @param {Request} request
     * @param {Record<string, any>} env
     * @returns {Promise<Response>}
     */
    async fetch(request, env) {
      const url = new URL(request.url);
      if (isApiPath(url.pathname)) {
        return handleApi(request, env, verifyAccess);
      }
      return handleV1(request, env, url);
    },
  };
}

async function handleV1(request, env, url) {
  const matched = matchRoute(url.pathname);
  if (!matched) {
    return jsonError(404, "not_found", "Unknown route.");
  }
  if (request.method !== matched.method) {
    return jsonError(405, "method_not_allowed", "Method not allowed.", { Allow: matched.method });
  }
  if (matched.route === "health") {
    return jsonResponse(200, { ok: true, protocol: 1 });
  }

  const requiredRole = matched.route === "host_state" ? "host" : "client";
  const auth = authorize(request, env, requiredRole);
  if (!auth.ok) {
    return auth.response;
  }

  if (matched.route === "host_state" && !HOST_ID_RE.test(matched.rawId)) {
    return jsonError(400, "bad_request", "Invalid host ID.");
  }

  const headers = new Headers();
  const contentType = request.headers.get("content-type");
  if (contentType) headers.set("content-type", contentType);
  headers.set("x-controller-role", auth.role);

  let body;
  if (matched.route === "host_state") {
    const limited = await readLimitedBody(request, MAX_BODY_BYTES);
    if (limited.tooLarge) {
      return jsonError(413, "too_large", "Request body exceeds the 262144-byte limit.");
    }
    body = limited.bytes;
  }

  return fleetStub(env).fetch(new Request(url.toString(), {
    method: request.method,
    headers,
    body,
  }));
}

export default makeWorker();
