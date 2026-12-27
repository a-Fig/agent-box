// What each cloud host has spent this month and has running (#874), with the same rules as
// internal/controller/spend.go.
import test from "node:test";
import assert from "node:assert/strict";
import { Fleet } from "../src/index.js";
import { CLIENT_TOKEN, HOST_TOKEN, readFixture, setup } from "./harness.mjs";
import { assertSubset } from "./subset.mjs";

const scenario = readFixture("spend-scenario.json");
const START = "2026-12-26T12:00:00Z";
const report = (more) => JSON.stringify({ source: "aaaa", laptop: "laptop-a", month: "2026-12", spentUSD: 2, running: 0, capUSD: 10, maxConcurrent: 1, ...more });

test("the Worker follows spend-scenario.json", async () => {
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

test("a month and what runs outlive the Worker's memory, and the page gets them", async () => {
  const c = await setup({ start: START });
  try {
    const job = "api.1";
    await c.v1("/v1/queue", { method: "POST", body: JSON.stringify({ job, size: "medium", agent: { client: "codex", session: "one", host: "laptop-a" }, hosts: [{ id: "cloud-one", cloud: true }] }) });
    const res = await c.v1(`/v1/queue/${job}/start`, { method: "POST", body: JSON.stringify({ host: "cloud-one", spend: JSON.parse(report({ rateUSD: 0.001, maxSec: 600 })) }) });
    assert.equal(res.status, 200);
    const again = new Fleet({ storage: c.storage }, {}, { now: () => new Date(Date.parse(START) + 100_000) });
    const view = await (await again.fetch(new Request("https://ctl.example/v1/fleet", { headers: { "x-controller-role": "client" } }))).json();
    const want = { month: "2026-12", spentUSD: 2, runningUSD: 0.1, adjustUSD: 0, running: 1, capUSD: 10, maxConcurrent: 1 };
    assert.deepEqual(view.spend, { "cloud-one": want });
    const state = await (await c.send("/api/state", { headers: { "cf-access-jwt-assertion": c.jwt } })).json();
    assert.deepEqual(state.cloudSpend, { "cloud-one": { ...want, runningUSD: 0 } });
  } finally {
    c.close();
  }
});
