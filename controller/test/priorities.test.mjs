// The fleet's tier list (#537): GET /v1/fleet, PUT /v1/fleet/priorities and the page's
// POST /api/fleet/priorities, with the same rules as internal/controller/priorities.go.
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { MAX_PRIORITIES_BYTES } from "../src/http.js";
import { createMockStorage } from "./sqlshim.mjs";
import { AUD, TEAM, fakeCerts, makeKey, signToken } from "./jwt.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const FIXTURES = path.join(ROOT, "docs", "protocol", "controller-v1");
const HOST_TOKEN = "host-secret-token";
const CLIENT_TOKEN = "client-secret-token";

function readFixture(name) {
  return JSON.parse(fs.readFileSync(path.join(FIXTURES, name), "utf8"));
}

const key = await makeKey("k1");

async function setup() {
  let nowMs = Date.parse("2026-12-10T17:00:00Z");
  const storage = createMockStorage();
  const fleet = new Fleet({ storage }, {}, { now: () => new Date(nowMs) });
  const worker = makeWorker({ verifyAccess: createAccessVerifier({ fetch: fakeCerts([key]).fetch }) });
  const env = {
    HOST_TOKEN,
    CLIENT_TOKEN,
    ACCESS_TEAM: TEAM,
    ACCESS_AUD: AUD,
    OWNERS: "owner@example.com",
    FLEET: { idFromName: (n) => n, get: () => ({ fetch: (req) => fleet.fetch(req) }) },
  };
  const jwt = await signToken(key);
  const send = (pathname, init) => worker.fetch(new Request(`https://ctl.example${pathname}`, init), env);
  return {
    storage,
    setNow(iso) {
      nowMs = Date.parse(iso);
    },
    v1(pathname, { method = "GET", token = CLIENT_TOKEN, body } = {}) {
      const headers = token ? { authorization: `Bearer ${token}` } : {};
      return send(pathname, { method, headers, body });
    },
    put(body, token = HOST_TOKEN) {
      return send("/v1/fleet/priorities", {
        method: "PUT",
        headers: token ? { authorization: `Bearer ${token}` } : {},
        body: typeof body === "string" ? body : JSON.stringify(body),
      });
    },
    page(body, { xab = "1", token = jwt } = {}) {
      const headers = { "content-type": "application/json" };
      if (token) headers["cf-access-jwt-assertion"] = token;
      if (xab !== null) headers["x-agent-box"] = xab;
      return send("/api/fleet/priorities", { method: "POST", headers, body: typeof body === "string" ? body : JSON.stringify(body) });
    },
    state: () => send("/api/state", { headers: { "cf-access-jwt-assertion": jwt } }),
    close: () => storage.close(),
  };
}

test("GET /v1/fleet and PUT /v1/fleet/priorities answer as fleet.json and priorities.json", async () => {
  const s = await setup();
  try {
    // Never set: not paused and an empty list, for either token.
    for (const token of [CLIENT_TOKEN, HOST_TOKEN]) {
      const res = await s.v1("/v1/fleet", { token });
      assert.equal(res.status, 200);
      assert.deepEqual(await res.json(), { cloudPause: { paused: false }, priorities: { hosts: {} } });
    }

    const want = readFixture("fleet.json");
    const wantPut = readFixture("priorities.json");
    assert.deepEqual(want.priorities, wantPut);

    s.setNow(want.cloudPause.at);
    const pause = await s.v1("/v1/cloud/pause", { method: "PUT", token: HOST_TOKEN, body: JSON.stringify({ paused: true, by: want.cloudPause.by }) });
    assert.equal(pause.status, 200);

    s.setNow(wantPut.at);
    // Only the host token sets it, as the pause: agents hold the client token.
    assert.equal((await s.put({ hosts: { laptop: 5 }, by: "agent" }, CLIENT_TOKEN)).status, 403);
    const put = await s.put({ hosts: { pc: 10, modal: -2 }, by: `  ${wantPut.by} ` });
    assert.equal(put.status, 200);
    assert.deepEqual(await put.json(), wantPut);
    for (const token of [CLIENT_TOKEN, HOST_TOKEN]) {
      assert.deepEqual(await (await s.v1("/v1/fleet", { token })).json(), want);
    }
    // The old route still answers the pause alone.
    assert.deepEqual(await (await s.v1("/v1/cloud/pause")).json(), want.cloudPause);

    // An empty list clears it; with no by, none is shown.
    const cleared = await s.put({ hosts: {} });
    assert.deepEqual(await cleared.json(), { hosts: {}, at: wantPut.at });
  } finally {
    s.close();
  }
});

test("the tier list's routes need a token, and take only their own methods", async () => {
  const s = await setup();
  try {
    for (const token of [null, "wrong"]) {
      assert.equal((await s.v1("/v1/fleet", { token })).status, 401);
      assert.equal((await s.put({ hosts: {} }, token)).status, 401);
    }
    const post = await s.v1("/v1/fleet", { method: "POST", body: "{}" });
    assert.equal(post.status, 405);
    assert.equal(post.headers.get("allow"), "GET");
    const get = await s.v1("/v1/fleet/priorities");
    assert.equal(get.status, 405);
    assert.equal(get.headers.get("allow"), "PUT");
  } finally {
    s.close();
  }
});

test("a list is checked as boxd's manager checks it, and a refused one changes nothing", async () => {
  const s = await setup();
  try {
    assert.equal((await s.put({ hosts: { pc: 1 } })).status, 200);
    const many = Object.fromEntries(Array.from({ length: 65 }, (_, i) => [`h${i}`, 1]));
    const cases = [
      ["", "needs hosts"],
      ["{hosts", "needs hosts"],
      [{ by: "x" }, "needs hosts"],
      [{ hosts: null }, "needs hosts"],
      [{ hosts: ["pc"] }, "needs hosts"],
      [{ hosts: {}, by: 7 }, "needs hosts"],
      [{ hosts: { PC: 1 } }, "isn't a host ID"],
      [{ hosts: { ["a".repeat(41)]: 1 } }, "isn't a host ID"],
      [{ hosts: { pc: 1.5 } }, "integer from -1000 to 1000"],
      [{ hosts: { pc: 1001 } }, "integer from -1000 to 1000"],
      [{ hosts: { pc: -1001 } }, "integer from -1000 to 1000"],
      [{ hosts: { pc: null } }, "integer from -1000 to 1000"],
      [{ hosts: { pc: "1" } }, "integer from -1000 to 1000"],
      [{ hosts: many }, "at most 64"],
      [{ hosts: {}, by: "é".repeat(101) }, "by is at most 100"],
    ];
    for (const [body, msg] of cases) {
      const res = await s.put(body);
      assert.equal(res.status, 400, JSON.stringify(body));
      const err = await res.json();
      assert.equal(err.error, "bad_request");
      assert.match(err.message, new RegExp(msg), JSON.stringify(body));
    }
    const big = await s.put({ hosts: {}, by: " ".repeat(MAX_PRIORITIES_BYTES) });
    assert.equal(big.status, 413);
    assert.equal((await big.json()).error, "too_large");
    assert.deepEqual((await (await s.v1("/v1/fleet")).json()).priorities.hosts, { pc: 1 });

    // The edges are taken: ±1000, exactly 64 hosts, a by of exactly 100 characters.
    const edge = Object.fromEntries(Array.from({ length: 64 }, (_, i) => [`h${i}`, i % 2 ? 1000 : -1000]));
    const ok = await s.put({ hosts: edge, by: "é".repeat(100) });
    assert.equal(ok.status, 200);
    assert.equal(Object.keys((await ok.json()).hosts).length, 64);
  } finally {
    s.close();
  }
});

test("the page's POST /api/fleet/priorities needs X-Agent-Box: 1, and by is the Access email", async () => {
  const s = await setup();
  try {
    assert.equal((await s.page({ hosts: { pc: 3 } }, { token: null })).status, 401);
    assert.equal((await s.page({ hosts: { pc: 3 } }, { xab: null })).status, 403);
    assert.equal((await s.page({ hosts: { pc: 1.5 } })).status, 400);
    const big = await s.page({ hosts: {}, by: " ".repeat(MAX_PRIORITIES_BYTES) });
    assert.equal(big.status, 413);

    s.setNow("2026-12-10T18:05:00Z");
    const res = await s.page({ hosts: { pc: 3, laptop: 0 }, by: "someone-else" });
    assert.equal(res.status, 200);
    const want = { hosts: { laptop: 0, pc: 3 }, by: "owner@example.com", at: "2026-12-10T18:05:00Z" };
    assert.deepEqual(await res.json(), want);
    assert.deepEqual((await (await s.v1("/v1/fleet")).json()).priorities, want);
    // Answered by the Worker, never queued for a host.
    assert.equal(s.storage.sql.exec("SELECT count(*) AS n FROM commands").one().n, 0);
  } finally {
    s.close();
  }
});

test("a saved pause that can't be read is a 500 on /v1/fleet; /v1/cloud/pause keeps reading it as unpaused", async () => {
  const s = await setup();
  try {
    const set = await s.v1("/v1/cloud/pause", { method: "PUT", token: HOST_TOKEN, body: '{"paused":true}' });
    assert.equal(set.status, 200);
    s.storage.sql.exec("UPDATE meta SET value = '{not json' WHERE key = 'cloud_pause'");
    const res = await s.v1("/v1/fleet");
    assert.equal(res.status, 500);
    assert.equal((await res.json()).error, "internal");
    const old = await s.v1("/v1/cloud/pause");
    assert.equal(old.status, 200);
    assert.deepEqual(await old.json(), { paused: false });
  } finally {
    s.close();
  }
});

test("a saved list that can't be read is a 500, never an empty list", async () => {
  const s = await setup();
  try {
    assert.equal((await s.put({ hosts: { pc: 1 } })).status, 200);
    s.storage.sql.exec("UPDATE meta SET value = '{not json' WHERE key = 'priorities'");
    const res = await s.v1("/v1/fleet");
    assert.equal(res.status, 500);
    assert.equal((await res.json()).error, "internal");
    // The page still gets its state, without an order it could save an empty one over.
    const state = await s.state();
    assert.equal(state.status, 200);
    assert.equal("priorities" in (await state.json()), false);
  } finally {
    s.close();
  }
});
