import test from "node:test";
import assert from "node:assert/strict";
import { Fleet } from "../src/index.js";
import { CLIENT_TOKEN, HOST_TOKEN, readFixture, setup } from "./harness.mjs";
import { assertSubset } from "./subset.mjs";

const scenario = readFixture("queue-scenario.json");
const START = "2026-12-26T12:00:00Z";
const JOB = "api.20261226-120000-aaaa";
const ticket = (job, hosts = [{ id: "example-pc" }], more = {}) =>
  JSON.stringify({ job, size: "medium", agent: { client: "codex", session: "one", host: "laptop" }, hosts, ...more });

test("the Worker follows queue-scenario.json (#844)", async () => {
  const c = await setup({ start: scenario.now });
  try {
    for (const step of scenario.steps) {
      c.advance((step.after ?? 0) * 1000);
      const token = { host: HOST_TOKEN, client: CLIENT_TOKEN }[step.token];
      const res = await c.v1(step.path, { method: step.method, token: token ?? "", body: step.body && JSON.stringify(step.body) });
      const text = await res.text();
      assert.equal(res.status, step.status, `${step.name}: status (${text})`);
      if (step.expect) assertSubset(JSON.parse(text), step.expect, step.name);
    }
  } finally {
    c.close();
  }
});

test("the queue outlives the Worker's memory, and a check that changes nothing writes no row", async () => {
  const c = await setup({ start: START });
  try {
    await c.v1("/v1/hosts/example-pc/off", { method: "PUT", token: HOST_TOKEN, body: '{"off":true}' });
    for (const job of [JOB, "web.1"]) await c.v1("/v1/queue", { method: "POST", body: ticket(job) });
    const again = new Fleet({ storage: c.storage }, {}, { now: () => new Date(Date.parse(START) + 30_000) });
    const view = await (await again.fetch(new Request("https://ctl.example/v1/fleet", { headers: { "x-controller-role": "client" } }))).json();
    assert.deepEqual(view.queue.map((t) => [t.job, t.position, t.why]), [[JOB, 1, "off"], ["web.1", 2, "off"]]);

    const writes = [];
    const exec = c.storage.sql.exec.bind(c.storage.sql);
    c.storage.sql.exec = (q, ...args) => {
      if (/^\s*(INSERT|UPDATE|DELETE)/.test(q)) writes.push(q);
      return exec(q, ...args);
    };
    const res = await c.v1("/v1/queue/check", { method: "POST", body: JSON.stringify({ jobs: [JOB] }) });
    assert.equal((await res.json()).tickets[0].state, "waiting");
    assert.deepEqual(writes, []);
    const usage = await (await c.v1("/v1/usage")).json();
    assert.equal(usage.requests, 6, "the check is counted later, with the next request that writes");
  } finally {
    c.close();
  }
});

test("a ticket nobody asks about stays asleep when the Worker is loaded again (#866)", async () => {
  const c = await setup({ start: START });
  const check = () => c.v1("/v1/queue/check", { method: "POST", body: JSON.stringify({ jobs: [JOB] }) });
  const reloaded = async (seconds) => {
    const again = new Fleet({ storage: c.storage }, {}, { now: () => new Date(Date.parse(START) + seconds * 1000) });
    const res = await again.fetch(new Request("https://ctl.example/v1/fleet", { headers: { "x-controller-role": "client" } }));
    return (await res.json()).queue.map((t) => [t.job, t.asleep ?? false]);
  };
  try {
    await c.v1("/v1/hosts/example-pc/off", { method: "PUT", token: HOST_TOKEN, body: '{"off":true}' });
    for (const job of ["web.1", JOB]) await c.v1("/v1/queue", { method: "POST", body: ticket(job) });
    for (let i = 0; i < 8; i++) { // box asks about one of them every 15 seconds
      c.advance(15_000);
      await check();
      assert.deepEqual((await reloaded((i + 1) * 15 + 14)).find(([job]) => job === JOB), [JOB, false], `asked ${i + 1} times`);
    }
    assert.deepEqual(await reloaded(120), [[JOB, false], ["web.1", true]]);
    assert.deepEqual(await reloaded(181), [["web.1", true], [JOB, true]]);
  } finally {
    c.close();
  }
});

test("the queue takes at most 200 tickets", async () => {
  const c = await setup({ start: START });
  try {
    for (let i = 0; i < 200; i++) assert.equal((await c.v1("/v1/queue", { method: "POST", body: ticket(`api.${i}`) })).status, 200);
    const res = await c.v1("/v1/queue", { method: "POST", body: ticket("api.200") });
    assert.equal(res.status, 503);
    assert.equal((await res.json()).error, "queue_full");
  } finally {
    c.close();
  }
});

test("the owner's page lists the line, moves a job to the front and takes one out", async () => {
  const c = await setup({ start: START });
  const api = (path, method = "GET") =>
    c.send(path, { method, headers: { "cf-access-jwt-assertion": c.jwt, "x-agent-box": "1", "content-type": "application/json" }, body: method === "POST" ? "{}" : undefined });
  try {
    await c.v1("/v1/hosts/example-pc/off", { method: "PUT", token: HOST_TOKEN, body: '{"off":true}' });
    for (const job of [JOB, "web.1"]) await c.v1("/v1/queue", { method: "POST", body: ticket(job) });
    assert.equal((await api("/api/fleet/queue/web.1/front", "POST")).status, 200);
    let state = await (await api("/api/state")).json();
    assert.deepEqual(state.fleetQueue.map((t) => [t.job, t.front ?? false]), [["web.1", true], [JOB, false]]);
    assert.equal((await api("/api/fleet/queue/web.1/cancel", "POST")).status, 200);
    assert.equal((await api("/api/fleet/queue/web.1/cancel", "POST")).status, 409);
    state = await (await api("/api/state")).json();
    assert.deepEqual(state.fleetQueue.map((t) => t.job), [JOB]);
  } finally {
    c.close();
  }
});
