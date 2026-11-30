// Checks the Cloudflare Access token on the dashboard's /api/* requests (docs/dashboard-cloud.md,
// "Login: Cloudflare Access"). Access in front of the hostname isn't relied on alone: a hostname
// can be reached without it by mistake, so every request's token is verified here too.
//
// RS256 is verified with WebCrypto, which is native code, so a check costs well under a
// millisecond of the Worker's 10 ms CPU budget.

export const JWKS_TTL_MS = 60 * 60 * 1000;

const ALGORITHM = { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" };
const encoder = new TextEncoder();
const decoder = new TextDecoder();

/**
 * Accepts the team as its bare name ("myteam") and, forgivingly, as its domain or URL.
 * @param {string} team
 * @returns {string}
 */
export function teamName(team) {
  return team
    .trim()
    .replace(/^https?:\/\//i, "")
    .replace(/\/+$/, "")
    .replace(/\.cloudflareaccess\.com$/i, "");
}

/**
 * The issuer Access puts in its tokens, and where its signing keys are published.
 * @param {string} team
 */
export function teamUrls(team) {
  const issuer = `https://${teamName(team)}.cloudflareaccess.com`;
  return { issuer, certs: `${issuer}/cdn-cgi/access/certs` };
}

function base64urlBytes(s) {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) throw new Error("not base64url");
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function base64urlJSON(s) {
  const value = JSON.parse(decoder.decode(base64urlBytes(s)));
  if (value === null || typeof value !== "object" || Array.isArray(value)) throw new Error("not an object");
  return value;
}

/**
 * Makes a verifier with its own JWKS cache. The Worker keeps one per isolate.
 * @param {{ fetch?: typeof fetch, now?: () => number }} [options]
 * @returns {(token: string, config: { team: string, aud: string }) => Promise<{ ok: true, email: string } | { ok: false, reason: string }>}
 */
export function createAccessVerifier(options = {}) {
  const doFetch = options.fetch ?? ((...args) => globalThis.fetch(...args));
  const now = options.now ?? (() => Date.now());
  /** @type {Map<string, { fetchedAt: number, keys: Map<string, CryptoKey> }>} */
  const cache = new Map();

  async function fetchKeys(certsUrl) {
    const res = await doFetch(certsUrl, { headers: { accept: "application/json" } });
    if (!res.ok) throw new Error(`certs answered ${res.status}`);
    const body = await res.json();
    const keys = new Map();
    for (const jwk of Array.isArray(body?.keys) ? body.keys : []) {
      if (jwk?.kty !== "RSA" || typeof jwk.kid !== "string" || (jwk.alg && jwk.alg !== "RS256")) continue;
      try {
        keys.set(jwk.kid, await crypto.subtle.importKey("jwk", { kty: "RSA", n: jwk.n, e: jwk.e }, ALGORITHM, false, ["verify"]));
      } catch {
        // A key WebCrypto can't import can't have signed a token we accept.
      }
    }
    const entry = { fetchedAt: now(), keys };
    cache.set(certsUrl, entry);
    return entry;
  }

  // The cached keys while they are under an hour old, fetched again once they are older or
  // don't hold the token's kid (Access has rotated its key). If the certs can't be fetched,
  // a key already cached still verifies.
  async function keyFor(certsUrl, kid) {
    let entry = cache.get(certsUrl);
    if (!entry || now() - entry.fetchedAt >= JWKS_TTL_MS || !entry.keys.has(kid)) {
      try {
        entry = await fetchKeys(certsUrl);
      } catch {
        // fall through to whatever is cached
      }
    }
    return entry?.keys.get(kid);
  }

  return async function verify(token, { team, aud }) {
    const parts = typeof token === "string" ? token.split(".") : [];
    if (parts.length !== 3) return { ok: false, reason: "malformed token" };
    let header, claims, signature;
    try {
      header = base64urlJSON(parts[0]);
      claims = base64urlJSON(parts[1]);
      signature = base64urlBytes(parts[2]);
    } catch {
      return { ok: false, reason: "malformed token" };
    }
    if (header.alg !== "RS256" || typeof header.kid !== "string") return { ok: false, reason: "not an RS256 token" };

    const { issuer, certs } = teamUrls(team);
    const key = await keyFor(certs, header.kid);
    if (!key) return { ok: false, reason: "unknown signing key" };
    const signed = encoder.encode(`${parts[0]}.${parts[1]}`);
    if (!(await crypto.subtle.verify(ALGORITHM, key, signature, signed))) return { ok: false, reason: "bad signature" };

    const auds = Array.isArray(claims.aud) ? claims.aud : [claims.aud];
    if (!auds.includes(aud)) return { ok: false, reason: "wrong audience" };
    if (claims.iss !== issuer) return { ok: false, reason: "wrong issuer" };
    const nowSec = now() / 1000;
    if (typeof claims.exp !== "number" || claims.exp <= nowSec) return { ok: false, reason: "expired" };
    if (typeof claims.nbf === "number" && claims.nbf > nowSec) return { ok: false, reason: "not yet valid" };
    if (typeof claims.email !== "string" || claims.email === "") return { ok: false, reason: "no email" };
    return { ok: true, email: claims.email };
  };
}

/**
 * OWNERS as a set of lower-cased emails.
 * @param {unknown} owners
 * @returns {Set<string>}
 */
export function parseOwners(owners) {
  if (typeof owners !== "string") return new Set();
  return new Set(owners.split(",").map((s) => s.trim().toLowerCase()).filter(Boolean));
}
