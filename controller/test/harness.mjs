// What the tests share: the protocol fixtures, and a Worker with its Fleet object over in-memory
// storage, a clock the test moves, and an owner's Access token.
import fs from "node:fs";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { createMockStorage } from "./sqlshim.mjs";
import { AUD, TEAM, fakeCerts, makeKey, signToken } from "./jwt.mjs";

export const HOST_TOKEN = "host-secret-token";
export const CLIENT_TOKEN = "client-secret-token";
export const key = await makeKey("k1");

export function readFixtureText(name) {
  return fs.readFileSync(new URL(`../../docs/protocol/controller-v1/${name}`, import.meta.url), "utf8");
}

export function readFixture(name) {
  return JSON.parse(readFixtureText(name));
}

export async function setup({ start, env: overrides = {} }) {
  let nowMs = Date.parse(start);
  const storage = createMockStorage();
  const fleet = new Fleet({ storage }, { KEPT: overrides.KEPT }, { now: () => new Date(nowMs) });
  const worker = makeWorker({ verifyAccess: createAccessVerifier({ fetch: fakeCerts([key]).fetch }), now: () => new Date(nowMs) });
  const env = {
    HOST_TOKEN,
    CLIENT_TOKEN,
    ACCESS_TEAM: TEAM,
    ACCESS_AUD: AUD,
    OWNERS: "owner@example.com",
    FLEET: { idFromName: (n) => n, get: () => ({ fetch: (req) => fleet.fetch(req) }) },
    ...overrides,
  };
  const send = (pathname, init) => worker.fetch(new Request(`https://ctl.example${pathname}`, init), env);
  return {
    worker,
    env,
    fleet,
    storage,
    jwt: await signToken(key),
    send,
    v1(pathname, { method = "GET", token = CLIENT_TOKEN, body } = {}) {
      const headers = token ? { authorization: `Bearer ${token}` } : {};
      return send(pathname, { method, headers, body });
    },
    nowIso: () => new Date(nowMs).toISOString(),
    setNow(iso) {
      nowMs = Date.parse(iso);
    },
    advance(ms) {
      nowMs += ms;
    },
    close: () => storage.close(),
  };
}
