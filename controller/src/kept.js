// Kept files of cloud jobs (#855), in the R2 bucket bound as KEPT. A job's machine holds no token
// of the fleet, so box asks for an upload address before the job starts and gives it only that: it
// takes one archive for that one job and reads nothing. box pull reads it back with the client token.
// Each object says when it expires, and the Worker's hourly cron deletes the ones that have.
import { TICKET_JOB_RE, isPlainObject, jsonError, jsonResponse, toRFC3339 } from "./http.js";

export const MAX_KEPT_BYTES = 64 * 1024 * 1024; // jobrun.KeptFilesMax
export const MAX_KEEP_SEC = 7 * 24 * 3600; // jobrun.KeptFor
// How long an upload address works: past the end of the longest cloud run (24 hours).
export const UPLOAD_SEC = 25 * 3600;
export const UNTIL_HEADER = "x-box-kept-until"; // dash.KeptUntilHeader

const encoder = new TextEncoder();

function hmacKey(env, usage) {
  return crypto.subtle.importKey("raw", encoder.encode(`kept-upload:${env.CLIENT_TOKEN}`), { name: "HMAC", hash: "SHA-256" }, false, [usage]);
}

function signed(job, exp, keep) {
  return encoder.encode(`${job}\n${exp}\n${keep}`);
}

function hex(buffer) {
  return [...new Uint8Array(buffer)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function unhex(text) {
  if (!/^[0-9a-f]{64}$/.test(text)) return null;
  return Uint8Array.from(text.match(/../g), (b) => parseInt(b, 16));
}

const noBucket = () => jsonError(501, "no_bucket", "This controller has no R2 bucket for kept files: run box setup cloudflare --redeploy.");
const noFiles = () => jsonError(404, "not_found", "No kept files for this job: it kept none, or they expired.");

// POST /v1/kept/{job}: the address the job uploads its archive to, without the host: behind a proxy
// the Worker may not see the one box used.
export async function keptUpload(env, job, body, now) {
  if (!env.KEPT) return noBucket();
  let req;
  try {
    req = JSON.parse(new TextDecoder().decode(body));
  } catch {
    req = null;
  }
  const keep = isPlainObject(req) ? req.keepSec : undefined;
  if (!Number.isInteger(keep) || keep < 1 || keep > MAX_KEEP_SEC) {
    return jsonError(400, "bad_request", `keepSec must be a whole number from 1 to ${MAX_KEEP_SEC}.`);
  }
  const exp = Math.floor(now.getTime() / 1000) + UPLOAD_SEC;
  const sig = hex(await crypto.subtle.sign("HMAC", await hmacKey(env, "sign"), signed(job, exp, keep)));
  return jsonResponse(200, { path: `/v1/kept/${job}?exp=${exp}&keep=${keep}&sig=${sig}` });
}

// PUT /v1/kept/{job}?exp&keep&sig: the job's upload. The address is the permission.
export async function keptPut(request, env, url, job, now) {
  if (!env.KEPT) return noBucket();
  const exp = url.searchParams.get("exp") ?? "";
  const keep = url.searchParams.get("keep") ?? "";
  const sig = unhex(url.searchParams.get("sig") ?? "");
  if (!env.CLIENT_TOKEN || !sig || !(await crypto.subtle.verify("HMAC", await hmacKey(env, "verify"), sig, signed(job, exp, keep)))) {
    return jsonError(403, "forbidden", "This upload address isn't valid.");
  }
  if (now.getTime() >= Number(exp) * 1000) {
    return jsonError(403, "forbidden", "This upload address has expired.");
  }
  const length = Number(request.headers.get("content-length") ?? NaN);
  if (!Number.isInteger(length) || length < 1 || !request.body) {
    return jsonError(411, "length_required", "Send the archive with its Content-Length.");
  }
  if (length > MAX_KEPT_BYTES) {
    return jsonError(413, "too_large", `The archive exceeds the ${MAX_KEPT_BYTES}-byte limit.`);
  }
  // The first upload stands. A retry whose first answer was lost reads this as done.
  if (await env.KEPT.head(job)) {
    return jsonError(409, "already_kept", "This job's files are already kept.");
  }
  const until = toRFC3339(new Date(now.getTime() + Number(keep) * 1000));
  await env.KEPT.put(job, request.body, { httpMetadata: { contentType: "application/gzip" }, customMetadata: { until } });
  return jsonResponse(201, { until });
}

// An object without a readable time was put there by something else, and is left alone.
function expired(object, now) {
  return Date.parse(object.customMetadata?.until ?? "") <= now.getTime();
}

// GET /v1/kept/{job}: the archive, for box pull.
export async function keptGet(env, job, now) {
  if (!env.KEPT) return noBucket();
  const object = await env.KEPT.get(job);
  if (!object || expired(object, now)) {
    await object?.body?.cancel();
    return noFiles();
  }
  return new Response(object.body, {
    headers: { "content-type": "application/gzip", "content-length": String(object.size), [UNTIL_HEADER]: object.customMetadata.until },
  });
}

// Deletes the archives that have expired.
export async function sweepKept(env, now) {
  if (!env.KEPT) return;
  let cursor;
  do {
    const page = await env.KEPT.list({ cursor, include: ["customMetadata"] });
    const keys = page.objects.filter((o) => TICKET_JOB_RE.test(o.key) && expired(o, now)).map((o) => o.key);
    if (keys.length) await env.KEPT.delete(keys);
    cursor = page.truncated ? page.cursor : undefined;
  } while (cursor);
}
