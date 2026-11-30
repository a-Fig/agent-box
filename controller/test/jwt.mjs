// Test helpers: RSA keys, Access-style tokens and a fake certs endpoint.

export const TEAM = "example-team";
export const AUD = "aud-0123456789abcdef";
export const ISSUER = "https://example-team.cloudflareaccess.com";
export const CERTS = `${ISSUER}/cdn-cgi/access/certs`;

const ALG = { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" };

export function b64url(bytes) {
  return Buffer.from(bytes).toString("base64url");
}

/** Makes an RSA signing key and its public JWK, as Access publishes it. */
export async function makeKey(kid) {
  const pair = await crypto.subtle.generateKey(
    { ...ALG, modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]) },
    true,
    ["sign", "verify"]
  );
  const jwk = await crypto.subtle.exportKey("jwk", pair.publicKey);
  return { kid, privateKey: pair.privateKey, jwk: { kid, kty: "RSA", alg: "RS256", use: "sig", n: jwk.n, e: jwk.e } };
}

/** Signs an Access-style token; claims default to a good one for owner@example.com. */
export async function signToken(key, claims = {}, header = {}) {
  const nowSec = Math.floor(Date.now() / 1000);
  const h = b64url(JSON.stringify({ alg: "RS256", kid: key.kid, typ: "JWT", ...header }));
  const p = b64url(JSON.stringify({
    aud: [AUD],
    email: "owner@example.com",
    exp: nowSec + 3600,
    iat: nowSec,
    nbf: nowSec,
    iss: ISSUER,
    sub: "user-id",
    type: "app",
    ...claims,
  }));
  const sig = await crypto.subtle.sign(ALG, key.privateKey, new TextEncoder().encode(`${h}.${p}`));
  return `${h}.${p}.${b64url(new Uint8Array(sig))}`;
}

/** A fake fetch for the certs URL that serves whichever keys are published now. */
export function fakeCerts(keys) {
  const calls = [];
  const published = { keys };
  const fetch = async (url) => {
    calls.push(String(url));
    if (String(url) !== CERTS) return new Response("not found", { status: 404 });
    return Response.json({ keys: published.keys.map((k) => k.jwk), public_cert: {}, public_certs: [] });
  };
  return { fetch, calls, published };
}
