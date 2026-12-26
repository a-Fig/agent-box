// Which hosts are off (#567): PUT /v1/hosts/{id}/off, the page's POST /api/hosts/{id}/off and
// GET /v1/fleet, with the same rules as internal/controller/hostoff.go.
import test from "node:test";
import assert from "node:assert/strict";
import { MAX_PAUSE_BYTES } from "../src/http.js";
import { CLIENT_TOKEN, HOST_TOKEN, readFixture, setup as setupWorker } from "./harness.mjs";

async function setup() {
  const base = await setupWorker({ start: "2026-12-10T17:00:00Z" });
  const { send, jwt } = base;
  return {
    ...base,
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

test("a saved setting that can't be read fails the request, and isn't written over", async () => {
  const s = await setup();
  try {
    await s.put("pc", { off: true });
    s.storage.sql.exec("UPDATE meta SET value = '{not json' WHERE key = 'hosts_off'");
    await assert.rejects(s.put("modal", { off: true }));
    assert.equal(s.storage.sql.exec("SELECT value FROM meta WHERE key = 'hosts_off'").one().value, "{not json");

    // A row of the wrong shape isn't "not paused", "every host is on" or "no tiers".
    s.storage.sql.exec("DELETE FROM meta WHERE key = 'hosts_off'");
    for (const [key, bad, error] of [
      ["cloud_pause", "{}", /cloud pause/],
      ["cloud_pause", "null", /cloud pause/],
      ["hosts_off", "[]", /hosts off/],
      ["hosts_off", "null", /hosts off/],
      ["priorities", "{}", /priorities/],
      ["priorities", "null", /priorities/],
    ]) {
      s.storage.sql.exec("INSERT INTO meta (key, value) VALUES (?, ?)", key, bad);
      await assert.rejects(s.v1("/v1/fleet"), error, `${key} ${bad}`);
      if (key === "cloud_pause") await assert.rejects(s.v1("/v1/cloud/pause"), error);
      s.storage.sql.exec("DELETE FROM meta WHERE key = ?", key);
    }
  } finally {
    s.close();
  }
});
