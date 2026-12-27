// The cloud hosts' limits (#564): PUT /v1/hosts/{id}/limits, the page's POST /api/hosts/{id}/limits
// and GET /v1/fleet, with the same rules as internal/controller/limits.go.
import test from "node:test";
import assert from "node:assert/strict";
import { CLIENT_TOKEN, HOST_TOKEN, readFixture, setup as setupWorker } from "./harness.mjs";

async function setup(t) {
  const s = await setupWorker({ start: "2026-12-26T18:00:00Z" });
  t.after(() => s.close());
  return {
    ...s,
    put: (id, body, token = HOST_TOKEN) => s.send(`/v1/hosts/${id}/limits`, { method: "PUT", headers: { authorization: `Bearer ${token}` }, body: typeof body === "string" ? body : JSON.stringify(body) }),
    page: (id, body, headers = {}) => s.send(`/api/hosts/${id}/limits`, { method: "POST", headers: { "content-type": "application/json", "cf-access-jwt-assertion": s.jwt, "x-agent-box": "1", ...headers }, body: JSON.stringify(body) }),
    state: async () => (await s.send("/api/state", { headers: { "cf-access-jwt-assertion": s.jwt } })).json(),
    fleet: async () => (await s.send("/v1/fleet", { headers: { authorization: `Bearer ${CLIENT_TOKEN}` } })).json(),
  };
}

test("a change sets what it gives, keeps the rest, and answers as the fixtures", async (t) => {
  const s = await setup(t);
  const want = readFixture("host-limits.json");
  s.setNow(want.at);
  assert.equal((await s.put("daytona", { capUSD: 1e5 }, CLIENT_TOKEN)).status, 403);
  assert.equal("limits" in (await s.fleet()), false);
  assert.equal((await s.put("daytona", { capUSD: 10, maxConcurrent: 8, spentAdjust: want.spentAdjust, by: "someone" })).status, 200);
  const res = await s.put("daytona", { capUSD: want.capUSD, by: `  ${want.by} ` });
  assert.equal(res.status, 200);
  assert.deepEqual(await res.json(), want);
  assert.deepEqual(await s.fleet(), readFixture("fleet-limits.json"));
});

test("a change is checked as boxd's manager checks it", async (t) => {
  const s = await setup(t);
  // internal/controller/limits_test.go has the same cases.
  for (const [id, body, status, msg] of [
    ["m", { capUSD: 0, maxConcurrent: 1, maxTimeoutSec: 86400, keepSec: 0 }, 200, ""],
    ["m", { capUSD: 12.5, maxConcurrent: null, extra: true }, 200, ""],
    ["m", "{", 400, "needs numbers"],
    ["m", { capUSD: "40" }, 400, "needs numbers"],
    ["m", { capUSD: 40, by: 7 }, 400, "needs numbers"],
    ["m", {}, 400, "at least one"],
    ["m", { capUSD: null }, 400, "at least one"],
    ["m", { capUSD: -1 }, 400, "capUSD must be from 0"],
    ["m", { capUSD: 1000001 }, 400, "from 0 to 1000000"],
    ["m", { maxConcurrent: 0 }, 400, "whole number from 1 to 100"],
    ["m", { maxConcurrent: 1.5 }, 400, "whole number"],
    ["m", { maxTimeoutSec: 86401 }, 400, "maxTimeoutSec"],
    ["m", { keepSec: -1 }, 400, "keepSec"],
    ["m", { queueWaitSec: 0 }, 200, ""],
    ["m", { queueWaitSec: 86401 }, 400, "queueWaitSec must be a whole number from 0 to 86400"],
    ["m", { queueWaitSec: 1.5 }, 400, "queueWaitSec"],
    ["m", { spentAdjust: { month: "2026-12", usd: -3.5, extra: 1 } }, 200, ""],
    ["m", { spentAdjust: 5 }, 400, "needs numbers"],
    ["m", { spentAdjust: { month: "2026-12", usd: "5" } }, 400, "needs numbers"],
    ["m", { spentAdjust: { month: "2026-12" } }, 400, "spentAdjust must be"],
    ["m", { spentAdjust: { month: "December", usd: 5 } }, 400, "spentAdjust must be"],
    ["m", { spentAdjust: { month: "2026-12", usd: 1000001 } }, 400, "spentAdjust must be"],
    ["m", { capUSD: 1, by: "é".repeat(101) }, 400, "by is at most 100"],
    ["m", { capUSD: 1, by: " ".repeat(5000) }, 413, "limit"],
    ["M", { capUSD: 1 }, 400, "host ID"],
  ]) {
    const res = await s.put(id, body);
    assert.equal(res.status, status, JSON.stringify(body).slice(0, 60));
    if (msg) assert.match((await res.json()).message, new RegExp(msg));
  }
  for (let i = 0; i < 63; i++) assert.equal((await s.put(`h${i}`, { capUSD: 1 })).status, 200);
  assert.match((await (await s.put("one-more", { capUSD: 1 })).json()).message, /64 hosts have limits/);
  assert.equal((await s.put("m", { capUSD: 2 })).status, 200);
});

test("the page's change needs X-Agent-Box: 1, is by the Access email, and is never queued", async (t) => {
  const s = await setup(t);
  assert.equal((await s.page("daytona", { capUSD: 40 }, { "x-agent-box": "0" })).status, 403);
  assert.equal((await s.page("Daytona", { capUSD: 40 })).status, 400);
  assert.equal((await s.page("daytona", { capUSD: "x" })).status, 400);
  const res = await s.page("daytona", { capUSD: 40, by: "someone-else" });
  const want = { capUSD: 40, by: "owner@example.com", at: "2026-12-26T18:00:00Z" };
  assert.equal(res.status, 200);
  assert.deepEqual(await res.json(), want);
  assert.deepEqual((await s.fleet()).limits, { daytona: want });
  assert.deepEqual((await s.state()).hostLimits, { daytona: want });
  assert.equal(s.storage.sql.exec("SELECT count(*) AS n FROM commands").one().n, 0);
});

test("saved limits that can't be read fail the request, and aren't written over", async (t) => {
  const s = await setup(t);
  await s.fleet(); // makes the tables
  for (const bad of ["{not json", "[]", "null"]) {
    s.storage.sql.exec("INSERT INTO meta (key, value) VALUES ('host_limits', ?)", bad);
    await assert.rejects(s.fleet());
    await assert.rejects(s.put("modal", { capUSD: 9 }));
    assert.equal(s.storage.sql.exec("SELECT value FROM meta WHERE key = 'host_limits'").one().value, bad);
    s.storage.sql.exec("DELETE FROM meta WHERE key = 'host_limits'");
  }
});
