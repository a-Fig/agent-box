import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { STALE_MS } from "../src/fleet.js";
import { createMockStorage } from "./sqlshim.mjs";
import { AUD, TEAM, fakeCerts, makeKey, signToken } from "./jwt.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const FIXTURES = path.join(ROOT, "docs", "protocol", "controller-v1");
const HOST_TOKEN = "host-secret-token";

function readFixture(name) {
  return JSON.parse(fs.readFileSync(path.join(FIXTURES, name), "utf8"));
}

const key = await makeKey("k1");

async function setup(envOverrides = {}) {
  let now = new Date("2026-11-27T15:50:00Z");
  const storage = createMockStorage();
  const fleet = new Fleet({ storage }, {}, { now: () => now });
  const certs = fakeCerts([key]);
  const worker = makeWorker({ verifyAccess: createAccessVerifier({ fetch: certs.fetch }) });
  const env = {
    HOST_TOKEN,
    CLIENT_TOKEN: "client-secret-token",
    ACCESS_TEAM: TEAM,
    ACCESS_AUD: AUD,
    OWNERS: "Owner@Example.com, second@example.com",
    FLEET: { idFromName: (n) => n, get: () => ({ fetch: (req) => fleet.fetch(req) }) },
    ...envOverrides,
  };
  const token = await signToken(key);
  return {
    fleet,
    certs,
    setNow(iso) {
      now = new Date(iso);
    },
    async put(id, name, state) {
      const res = await worker.fetch(new Request(`https://ctl.example/v1/hosts/${id}/state`, {
        method: "PUT",
        headers: { authorization: `Bearer ${HOST_TOKEN}`, "content-type": "application/json" },
        body: JSON.stringify({ id, name, seq: 1, sentAt: now.toISOString(), state }),
      }), env);
      assert.equal(res.status, 204);
    },
    api(pathname, { method = "GET", jwt = token } = {}) {
      const headers = jwt ? { "cf-access-jwt-assertion": jwt } : {};
      return worker.fetch(new Request(`https://ctl.example${pathname}`, { method, headers }), env);
    },
    close: () => storage.close(),
  };
}

test("/api/* answers 503 not_configured while ACCESS_TEAM, ACCESS_AUD or OWNERS is unset", async () => {
  for (const missing of [{ ACCESS_TEAM: undefined }, { ACCESS_AUD: "" }, { OWNERS: undefined }, { OWNERS: " , " }]) {
    const s = await setup(missing);
    try {
      const res = await s.api("/api/state");
      assert.equal(res.status, 503, JSON.stringify(missing));
      assert.equal((await res.json()).error, "not_configured");
      assert.equal(s.fleet.viewerSeenAt(), null);
    } finally {
      s.close();
    }
  }
});

test("/api/* refuses a missing or bad Access token (401) and a login that isn't an owner (403)", async () => {
  const s = await setup();
  try {
    const nowSec = Math.floor(Date.now() / 1000);
    for (const jwt of [
      null,
      "junk",
      await signToken(key, { aud: ["another-app"] }),
      await signToken(key, { exp: nowSec - 5 }),
      await signToken(await makeKey("k1")),
    ]) {
      const res = await s.api("/api/state", { jwt });
      assert.equal(res.status, 401);
      assert.deepEqual(await res.json(), {
        error: "unauthorized",
        message: "Missing or invalid Cloudflare Access token.",
      });
    }

    const stranger = await s.api("/api/state", { jwt: await signToken(key, { email: "stranger@example.com" }) });
    assert.equal(stranger.status, 403);
    assert.equal((await stranger.json()).error, "forbidden");

    // Nobody who failed the check counts as a viewer.
    assert.equal(s.fleet.viewerSeenAt(), null);

    // OWNERS matches emails whatever their case.
    const owner = await s.api("/api/state", { jwt: await signToken(key, { email: "OWNER@example.com" }) });
    assert.equal(owner.status, 200);
  } finally {
    s.close();
  }
});

test("GET /api/state joins every host's cached state, marks stale hosts and says it is the controller's", async () => {
  const s = await setup();
  try {
    const hosts = readFixture("hosts.json").hosts;
    const pcState = readFixture("put-state.json").state;
    const lab = hosts.find((h) => h.id === "lab-linux");

    // lab-linux reports first and goes quiet; pc reports four minutes later.
    s.setNow("2026-11-27T15:45:00Z");
    await s.put("lab-linux", lab.name, { ...lab.state, updates: { from: "lab-linux" } });
    s.setNow("2026-11-27T15:49:00Z");
    await s.put("pc", "Gaming PC", { ...pcState, updates: { from: "pc" } });

    s.setNow("2026-11-27T15:52:00Z");
    const res = await s.api("/api/state");
    assert.equal(res.status, 200);
    const state = await res.json();

    assert.deepEqual(Object.keys(state), ["machines", "boxes", "jobs", "updates", "now", "source", "cloudPaused", "priorities"]);
    assert.equal(state.source, "controller");
    assert.equal(state.now, "2026-11-27T15:52:00Z");
    assert.deepEqual(state.updates, { from: "pc" }, "updates come from the host seen last");

    assert.deepEqual(state.machines.map((m) => [m.id, m.seenAt, m.stale]), [
      ["lab-linux", "2026-11-27T15:45:00Z", true],
      ["pc", "2026-11-27T15:49:00Z", false],
    ]);
    assert.deepEqual(state.machines[1], { ...pcState.machines[0], seenAt: "2026-11-27T15:49:00Z", stale: false, controllerId: "pc" });
    assert.deepEqual(state.boxes, [...lab.state.boxes, ...pcState.boxes]);
    assert.deepEqual(state.jobs, [...lab.state.jobs, ...pcState.jobs]);

    // Staleness is strictly more than 180 s since the host was seen.
    s.setNow(new Date(Date.parse("2026-11-27T15:49:00Z") + STALE_MS).toISOString());
    assert.equal((await (await s.api("/api/state")).json()).machines[1].stale, false);
    s.setNow(new Date(Date.parse("2026-11-27T15:49:00Z") + STALE_MS + 1000).toISOString());
    assert.equal((await (await s.api("/api/state")).json()).machines[1].stale, true);
  } finally {
    s.close();
  }
});

test("GET /api/state carries the cloud hosts boxes reported, the newest report per name", async () => {
  const s = await setup();
  try {
    const pcState = readFixture("put-state.json").state;
    const modal = (spentUSD, reportedAt) => ({ name: "modal", kind: "modal", mode: "function", running: 0, maxConcurrent: 2, budget: { month: "2026-11", spentUSD, capUSD: 5 }, reportedAt, reportedBy: "laptop" });
    s.setNow("2026-11-27T15:45:00Z");
    await s.put("lab", "Lab", { ...pcState, cloud: [modal(1, "2026-11-27T15:44:00Z")], controller: { day: "2026-11-27", requests: 10, limit: 100000 } });
    s.setNow("2026-11-27T15:49:00Z");
    await s.put("pc", "Gaming PC", { ...pcState, cloud: [modal(2, "2026-11-27T15:48:00Z"), { ...modal(0, "2026-11-27T15:40:00Z"), name: "beta" }], controller: { day: "2026-11-27", requests: 20, limit: 100000 } });
    const state = await (await s.api("/api/state")).json();
    assert.deepEqual(state.cloud.map((c) => [c.name, c.budget.spentUSD]), [["beta", 0], ["modal", 2]]);
    assert.equal(state.controller.requests, 20, "usage comes from the host seen last");
    assert.equal(state.cloudPaused, false);
  } finally {
    s.close();
  }
});

test("GET /api/state with no hosts yet is an empty state", async () => {
  const s = await setup();
  try {
    const res = await s.api("/api/state");
    assert.equal(res.status, 200);
    assert.deepEqual(await res.json(), {
      machines: [],
      boxes: [],
      jobs: [],
      now: "2026-11-27T15:50:00Z",
      source: "controller",
      cloudPaused: false,
      priorities: { hosts: {} },
    });
  } finally {
    s.close();
  }
});

test("an owner's /api/* request marks when a viewer was last seen, whatever the path", async () => {
  const s = await setup();
  try {
    assert.equal(s.fleet.viewerSeenAt(), null);
    s.setNow("2026-11-27T15:51:00Z");
    await s.api("/api/state");
    assert.equal(s.fleet.viewerSeenAt(), "2026-11-27T15:51:00Z");
    s.setNow("2026-11-27T15:51:10Z");
    assert.equal((await s.api("/api/history")).status, 404);
    assert.equal(s.fleet.viewerSeenAt(), "2026-11-27T15:51:10Z");
  } finally {
    s.close();
  }
});

test("GET /api/jobs/{key} answers from the cached jobs; other /api/* paths are not on the controller", async () => {
  const s = await setup();
  try {
    const pcState = readFixture("put-state.json").state;
    await s.put("pc", "Gaming PC", pcState);
    const job = pcState.jobs[0];

    const res = await s.api("/api/jobs/" + encodeURIComponent(job.key));
    assert.equal(res.status, 200);
    assert.deepEqual(await res.json(), job);

    for (const [method, p] of [
      ["GET", "/api/jobs/" + encodeURIComponent("lantern/none/2026-11-27T00:00:00Z")],
      ["GET", "/api/jobs/" + encodeURIComponent(job.key) + "/log?offset=0"],
      ["GET", "/api/jobs?limit=50"],
      ["GET", "/api/history"],
      ["GET", "/api/events"],
      ["GET", "/api/jobs/%E0%A4%A"],
      ["POST", "/api/cloud"],
      ["POST", "/api/boxes/lantern"],
    ]) {
      const r = await s.api(p, { method });
      assert.equal(r.status, 404, `${method} ${p}`);
      assert.equal((await r.json()).error, "not_on_controller", `${method} ${p}`);
    }
  } finally {
    s.close();
  }
});

test("the Fleet object answers /api/* only for the owner role the Worker sets", async () => {
  const s = await setup();
  try {
    for (const role of [null, "client", "host"]) {
      const headers = role ? { "x-controller-role": role } : {};
      const res = await s.fleet.fetch(new Request("https://ctl.example/api/state", { headers }));
      assert.equal(res.status, 403);
    }
    assert.equal(s.fleet.viewerSeenAt(), null);
  } finally {
    s.close();
  }
});
