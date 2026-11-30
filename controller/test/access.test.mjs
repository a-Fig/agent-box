import test from "node:test";
import assert from "node:assert/strict";
import { createAccessVerifier, JWKS_TTL_MS, parseOwners, teamUrls } from "../src/access.js";
import { AUD, CERTS, ISSUER, TEAM, b64url, fakeCerts, makeKey, signToken } from "./jwt.mjs";

const config = { team: TEAM, aud: AUD };

test("teamUrls takes the bare team name, its domain or its URL", () => {
  for (const team of [TEAM, `${TEAM}.cloudflareaccess.com`, `${ISSUER}/`]) {
    assert.deepEqual(teamUrls(team), { issuer: ISSUER, certs: CERTS });
  }
});

test("parseOwners splits, trims and lower-cases OWNERS", () => {
  assert.deepEqual([...parseOwners(" Owner@Example.com , ,second@example.com")], ["owner@example.com", "second@example.com"]);
  assert.equal(parseOwners(undefined).size, 0);
  assert.equal(parseOwners(" , ").size, 0);
});

test("a good token verifies and gives its email; the keys are fetched once and cached", async () => {
  const key = await makeKey("k1");
  const certs = fakeCerts([key]);
  const verify = createAccessVerifier({ fetch: certs.fetch });
  const token = await signToken(key);
  assert.deepEqual(await verify(token, config), { ok: true, email: "owner@example.com" });
  assert.deepEqual(await verify(token, config), { ok: true, email: "owner@example.com" });
  assert.deepEqual(certs.calls, [CERTS]);
});

test("a string aud is accepted as well as an array", async () => {
  const key = await makeKey("k1");
  const verify = createAccessVerifier({ fetch: fakeCerts([key]).fetch });
  assert.equal((await verify(await signToken(key, { aud: AUD }), config)).ok, true);
});

test("bad tokens are refused: wrong aud, wrong iss, expired, not yet valid, no email, bad signature, other alg, junk", async () => {
  const key = await makeKey("k1");
  const other = await makeKey("k1"); // same kid, a key Access never published
  const verify = createAccessVerifier({ fetch: fakeCerts([key]).fetch });
  const nowSec = Math.floor(Date.now() / 1000);
  const good = await signToken(key);
  const [h, p] = good.split(".");
  const cases = {
    "wrong audience": await signToken(key, { aud: ["another-app"] }),
    "wrong issuer": await signToken(key, { iss: "https://other-team.cloudflareaccess.com" }),
    expired: await signToken(key, { exp: nowSec - 1 }),
    "no exp": await signToken(key, { exp: undefined }),
    "not yet valid": await signToken(key, { nbf: nowSec + 600 }),
    "no email": await signToken(key, { email: "" }),
    "bad signature": await signToken(other),
    "tampered payload": `${h}.${b64url(JSON.stringify({ ...JSON.parse(Buffer.from(p, "base64url")), email: "intruder@example.com" }))}.${good.split(".")[2]}`,
    "alg none": `${b64url(JSON.stringify({ alg: "none", kid: "k1" }))}.${p}.`,
    "HS256": await signToken(key, {}, { alg: "HS256" }),
    "two parts": `${h}.${p}`,
    "junk": "not.a.token",
    "empty": "",
  };
  for (const [name, token] of Object.entries(cases)) {
    const got = await verify(token, config);
    assert.equal(got.ok, false, `${name} should be refused`);
  }
});

test("an unknown kid fetches the keys again, so a rotated key verifies", async () => {
  const k1 = await makeKey("k1");
  const k2 = await makeKey("k2");
  const certs = fakeCerts([k1]);
  const verify = createAccessVerifier({ fetch: certs.fetch });
  assert.equal((await verify(await signToken(k1), config)).ok, true);

  certs.published.keys = [k1, k2]; // Access rotates
  assert.deepEqual(await verify(await signToken(k2), config), { ok: true, email: "owner@example.com" });
  assert.equal(certs.calls.length, 2);

  // A kid Access doesn't publish fetches again and is still refused.
  const k3 = await makeKey("k3");
  assert.equal((await verify(await signToken(k3), config)).ok, false);
  assert.equal(certs.calls.length, 3);
});

test("the keys are fetched again after an hour, and a cached key still verifies if that fetch fails", async () => {
  const key = await makeKey("k1");
  const certs = fakeCerts([key]);
  let now = Date.now();
  let failing = false;
  const verify = createAccessVerifier({
    fetch: async (url) => (failing ? new Response("down", { status: 502 }) : certs.fetch(url)),
    now: () => now,
  });
  const token = await signToken(key, { exp: Math.floor(now / 1000) + 3 * 3600 });
  assert.equal((await verify(token, config)).ok, true);
  now += JWKS_TTL_MS - 1;
  assert.equal((await verify(token, config)).ok, true);
  assert.equal(certs.calls.length, 1);
  now += 1;
  assert.equal((await verify(token, config)).ok, true);
  assert.equal(certs.calls.length, 2);

  now += JWKS_TTL_MS;
  failing = true;
  assert.equal((await verify(token, config)).ok, true);
});

test("with no keys reachable, every token is refused", async () => {
  const key = await makeKey("k1");
  const verify = createAccessVerifier({ fetch: async () => { throw new Error("offline"); } });
  assert.deepEqual(await verify(await signToken(key), config), { ok: false, reason: "unknown signing key" });
});
