// Which hosts are off (#567): PUT /v1/hosts/{id}/off, the page's POST /api/hosts/{id}/off and
// GET /v1/fleet, with the same rules as internal/controller/hostoff.go.
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { MAX_PAUSE_BYTES } from "../src/http.js";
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
    put(id, body, token = HOST_TOKEN) {
      return send(`/v1/hosts/${id}/off`, {
        method: "PUT",
        headers: token ? { authorization: `Bearer ${token}` } : {},
        body: typeof body === "string" ? body : JSON.stringify(body),
      });
    },
    page(id, body, { xab = "1", token = jwt } = {}) {
      const headers = { "content-type": "application/json" };
      if (token) headers["cf-access-jwt-assertion"] = token;
      if (xab !== null) headers["x-agent-box"] = xab;
      return send(`/api/hosts/${id}/off`, { method: "POST", headers, body: JSON.stringify(body) });
    },
    state: async () => (await send("/api/state", { headers: { "cf-access-jwt-assertion": jwt } })).json(),
    fleet: async () => (await send("/v1/fleet", { headers: { authorization: `Bearer ${CLIENT_TOKEN}` } })).json(),
    close: () => storage.close(),
  };
}

test("PUT /v1/hosts/{id}/off and GET /v1/fleet answer as host-off.json and fleet-off.json", async () => {
  const s = await setup();
  try {
    const want = readFixture("host-off.json");
    s.setNow(want.at);
    assert.equal((await s.put("pc", { off: true }, CLIENT_TOKEN)).status, 403);
    assert.equal((await s.put("pc", { off: true }, null)).status, 401);
    const res = await s.put("pc", { off: true, by: `  ${want.by} ` });
    assert.equal(res.status, 200);
    assert.deepEqual(await res.json(), want);
    assert.deepEqual(await s.fleet(), readFixture("fleet-off.json"));

    // One host's change leaves the others alone; with none off, the field goes.
    assert.deepEqual(await (await s.put("modal", { off: true })).json(), { off: true, at: want.at });
    assert.equal((await s.put("pc", { off: false, by: "owner" })).status, 200);
    assert.deepEqual((await s.fleet()).off, { modal: { at: want.at } });
    await s.put("modal", { off: false });
    assert.equal("off" in (await s.fleet()), false);
    const get = await s.v1("/v1/hosts/pc/off");
    assert.equal(get.status, 405);
    assert.equal(get.headers.get("allow"), "PUT");
  } finally {
    s.close();
  }
});

test("a change is checked as boxd's manager checks it, and a refused one changes nothing", async () => {
  const s = await setup();
  try {
    for (const [id, body, msg] of [
      ["pc", "{off", "boolean off"],
      ["pc", {}, "boolean off"],
      ["pc", { off: null }, "boolean off"],
      ["pc", { off: "true" }, "boolean off"],
      ["pc", { off: true, by: 7 }, "boolean off"],
      ["pc", { off: true, by: "é".repeat(101) }, "by is at most 100"],
      ["PC", { off: true }, "host ID"],
    ]) {
      const res = await s.put(id, body);
      assert.equal(res.status, 400, JSON.stringify(body));
      assert.match((await res.json()).message, new RegExp(msg));
    }
    assert.equal((await s.put("pc", { off: true, by: " ".repeat(MAX_PAUSE_BYTES) })).status, 413);
    assert.equal("off" in (await s.fleet()), false);

    for (let i = 0; i < 64; i++) assert.equal((await s.put(`h${i}`, { off: true })).status, 200);
    const over = await s.put("one-more", { off: true });
    assert.equal(over.status, 400);
    assert.match((await over.json()).message, /64 hosts are off/);
    assert.equal((await s.put("h0", { off: true })).status, 200); // already off
    assert.equal((await s.put("h0", { off: false })).status, 200);
  } finally {
    s.close();
  }
});

test("the page's POST /api/hosts/{id}/off needs X-Agent-Box: 1, and by is the Access email", async () => {
  const s = await setup();
  try {
    assert.equal((await s.page("pc", { off: true }, { token: null })).status, 401);
    assert.equal((await s.page("pc", { off: true }, { xab: null })).status, 403);
    assert.equal((await s.page("pc", { off: 1 })).status, 400);
    assert.equal((await s.page("PC", { off: true })).status, 400);
    const res = await s.page("pc", { off: true, by: "someone-else" });
    assert.equal(res.status, 200);
    const at = "2026-12-10T17:00:00Z";
    assert.deepEqual(await res.json(), { off: true, by: "owner@example.com", at });
    assert.deepEqual((await s.fleet()).off, { pc: { by: "owner@example.com", at } });
    // The page's state has it, for its switches.
    assert.deepEqual((await s.state()).hostsOff, { pc: { by: "owner@example.com", at } });
    await s.page("pc", { off: false });
    assert.equal("hostsOff" in (await s.state()), false);
    // Answered by the Worker, never queued for a host.
    assert.equal(s.storage.sql.exec("SELECT count(*) AS n FROM commands").one().n, 0);
  } finally {
    s.close();
  }
});

test("a saved row that can't be read is a 500, and isn't written over", async () => {
  const s = await setup();
  try {
    assert.equal((await s.put("pc", { off: true })).status, 200);
    s.storage.sql.exec("UPDATE meta SET value = '{not json' WHERE key = 'hosts_off'");
    assert.equal((await s.v1("/v1/fleet")).status, 500);
    assert.equal((await s.put("modal", { off: true })).status, 500);
    assert.equal(s.storage.sql.exec("SELECT value FROM meta WHERE key = 'hosts_off'").one().value, "{not json");
  } finally {
    s.close();
  }
});
