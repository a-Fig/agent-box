// Phase B of the dashboard on Cloudflare (docs/dashboard-cloud.md, "Phase B: controls"): the
// page's controls queued per host, collected by boxd, answered, and the cloud-launch pause.
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { CONTROL_ROUTES, MAX_CONTROL_BYTES, MAX_RESULT_BODY_BYTES, MAX_RESULT_REQUEST_BYTES } from "../src/http.js";
import { COMMAND_KEEP_MS, COMMAND_TTL_MS, VIEWER_WINDOW_MS } from "../src/fleet.js";
import { createMockStorage } from "./sqlshim.mjs";
import { AUD, TEAM, fakeCerts, makeKey, signToken } from "./jwt.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const FIXTURES = path.join(ROOT, "docs", "protocol", "controller-v1");
const HOST_TOKEN = "host-secret-token";
const CLIENT_TOKEN = "client-secret-token";
const START = "2026-11-29T18:04:11Z";
const JOB_KEY = "lantern/7/2026-11-29T18:00:00Z";

function readFixture(name) {
  return JSON.parse(fs.readFileSync(path.join(FIXTURES, name), "utf8"));
}

const key = await makeKey("k1");

async function setup() {
  let nowMs = Date.parse(START);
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
  const s = {
    fleet,
    storage,
    setNow(iso) {
      nowMs = Date.parse(iso);
    },
    advance(ms) {
      nowMs += ms;
    },
    async put(id) {
      const res = await send(`/v1/hosts/${id}/state`, {
        method: "PUT",
        headers: { authorization: `Bearer ${HOST_TOKEN}` },
        body: JSON.stringify({ id, name: id, seq: 1, sentAt: new Date(nowMs).toISOString(), state: { machines: [{ id }] } }),
      });
      assert.equal(res.status, 204);
    },
    // A page's POST, as store.js sends it, with X-Agent-Box-Host.
    control(pathname, { body = "{}", host = "pc", xab = "1", token = jwt, method = "POST" } = {}) {
      const headers = { "content-type": "application/json" };
      if (token) headers["cf-access-jwt-assertion"] = token;
      if (xab !== null) headers["x-agent-box"] = xab;
      if (host !== null) headers["x-agent-box-host"] = host;
      return send(pathname, { method, headers, body: method === "GET" || method === "HEAD" ? undefined : body });
    },
    async queue(pathname, body, host = "pc") {
      const res = await s.control(pathname, { body: JSON.stringify(body), host });
      assert.equal(res.status, 202, `${pathname}: ${await res.clone().text()}`);
      return (await res.json()).id;
    },
    api(pathname, token = jwt) {
      return send(pathname, { headers: token ? { "cf-access-jwt-assertion": token } : {} });
    },
    async pageCommand(id) {
      const res = await s.api(`/api/commands/${id}`);
      return { status: res.status, body: await res.json() };
    },
    poll(host, token = HOST_TOKEN) {
      return send(`/v1/hosts/${host}/commands`, { headers: { authorization: `Bearer ${token}` } });
    },
    async collect(host) {
      const res = await s.poll(host);
      assert.equal(res.status, 200);
      return res.json();
    },
    result(host, cid, payload, token = HOST_TOKEN) {
      return send(`/v1/hosts/${host}/commands/${cid}/result`, {
        method: "POST",
        headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
        body: typeof payload === "string" ? payload : JSON.stringify(payload),
      });
    },
    v1(pathname, { method = "GET", token = CLIENT_TOKEN, body } = {}) {
      const headers = token ? { authorization: `Bearer ${token}` } : {};
      return send(pathname, { method, headers, body });
    },
    changes() {
      return storage.sql.exec("SELECT total_changes() AS n").one().n;
    },
    close: () => storage.close(),
  };
  return s;
}

test("a control goes page → controller → host → page as the fixtures show", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const queuedRes = await s.control("/api/mode", { body: JSON.stringify({ mode: "shared" }) });
    assert.equal(queuedRes.status, 202);
    const queued = await queuedRes.json();
    assert.deepEqual(Object.keys(queued), Object.keys(readFixture("page-command-queued.json")));
    assert.match(queued.id, /^c-[0-9a-f]{12}$/);
    assert.equal(queued.status, "queued");

    assert.deepEqual(await s.pageCommand(queued.id), {
      status: 200,
      body: { id: queued.id, host: "pc", status: "queued", createdAt: START },
    });

    // The page was just open, so the host is told to ask again in 3 s.
    const fixture = readFixture("commands.json");
    const got = await s.collect("pc");
    assert.deepEqual(got, { ...fixture, commands: [{ ...fixture.commands[0], id: queued.id }] });

    assert.equal((await s.pageCommand(queued.id)).body.status, "running");

    const result = readFixture("command-result.json");
    const posted = await s.result("pc", queued.id, result);
    assert.equal(posted.status, 204);
    assert.equal(await posted.text(), "");

    const page = readFixture("page-command.json");
    assert.deepEqual(await s.pageCommand(queued.id), { status: 200, body: { ...page, id: queued.id } });
    assert.deepEqual(Object.keys((await s.pageCommand(queued.id)).body), Object.keys(page));
  } finally {
    s.close();
  }
});

test("controls need an owner's Access login, and the host side the host token", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    assert.equal((await s.control("/api/mode", { token: null })).status, 401);
    const stranger = await s.control("/api/mode", { token: await signToken(key, { email: "stranger@example.com" }) });
    assert.equal(stranger.status, 403);
    assert.equal((await s.api("/api/commands/c-000000000000", null)).status, 401);

    const id = await s.queue("/api/mode", { mode: "shared" });
    for (const [token, status] of [[null, 401], ["nope", 401], [CLIENT_TOKEN, 403]]) {
      assert.equal((await s.poll("pc", token)).status, status, `poll with ${token}`);
    }
    await s.collect("pc");
    for (const [token, status] of [[null, 401], [CLIENT_TOKEN, 403]]) {
      assert.equal((await s.result("pc", id, { status: 200 }, token)).status, status, `result with ${token}`);
    }

    // The Fleet object takes /api/* only with the owner role and the email the Worker sets.
    for (const headers of [{ "x-controller-role": "owner" }, { "x-controller-role": "host", "x-controller-by": "owner@example.com" }]) {
      const res = await s.fleet.fetch(new Request("https://ctl.example/api/mode", {
        method: "POST",
        headers: { ...headers, "x-agent-box": "1", "x-agent-box-host": "pc" },
        body: "{}",
      }));
      assert.equal(res.status, 403);
    }
    // ...and the host routes only with the host role.
    const asClient = await s.fleet.fetch(new Request("https://ctl.example/v1/hosts/pc/commands", { headers: { "x-controller-role": "client" } }));
    assert.equal(asClient.status, 403);
  } finally {
    s.close();
  }
});

test("only the fifteen control paths are queued, matched segment by segment", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const accepted = CONTROL_ROUTES.map((route) => "/" + route.map((seg) =>
      seg === "{name}" ? "lantern" : seg === "{key}" ? encodeURIComponent(JOB_KEY) : seg === "{job}" ? "lantern.20261129-180000-ab12" : seg
    ).join("/"));
    assert.equal(accepted.length, 15);
    for (const p of accepted) await s.queue(p, {});
    const { commands } = await s.collect("pc");
    assert.deepEqual(commands.map((c) => c.path), accepted, "queued as the page sent them");
    assert.ok(commands.every((c) => c.method === "POST" && c.by === "owner@example.com"));

    // Escapes in a name or key decode, and the path is queued rebuilt.
    await s.queue("/api/boxes/%6cantern/extend", {});
    assert.equal((await s.collect("pc")).commands[0].path, "/api/boxes/lantern/extend");

    for (const p of [
      "/api/mode%2F",
      "/api/mode/",
      "/api/Mode",
      "/api/machine%2Fname",
      "/api/machine/updates%2Fback",
      "/api/boxes/lantern%2Fdelete",
      "/api/boxes/Lantern/delete",
      "/api/boxes/a%2Fb/delete",
      "/api/boxes/%2E%2E/delete",
      "/api/boxes//delete",
      "/api/boxes/lantern/delete/now",
      "/api/boxes/lantern/start",
      "/api/jobs/" + JOB_KEY + "/cancel",
      "/api/jobs/" + encodeURIComponent("lantern/../x") + "/cancel",
      "/api/jobs/" + encodeURIComponent("lantern/7") + "/cancel",
      "/api/jobs/" + encodeURIComponent("lantern/7/a\u0001b") + "/cancel",
      "/api/jobs/%E0%A4%A/cancel",
      "/api/queue/lantern/cancel",
      "/api/queue/Lantern.20261129-180000-ab12/front",
      "/api/queue/" + encodeURIComponent("lantern.20261129-180000-ab12/x") + "/cancel",
      "/api/queue/lantern.20261129-180000-ab12/start",
      "/api/cloud/pause/now",
    ]) {
      const res = await s.control(p);
      assert.equal(res.status, 404, p);
      assert.equal((await res.json()).error, "not_on_controller", p);
    }

    for (const method of ["GET", "PUT", "DELETE", "PATCH"]) {
      const res = await s.control("/api/mode", { method });
      assert.equal(res.status, 405, method);
      assert.equal(res.headers.get("allow"), "POST");
    }
    const getPause = await s.control("/api/cloud/pause", { method: "GET" });
    assert.equal(getPause.status, 405);
    assert.equal((await s.control("/api/commands/c-000000000000", { method: "POST" })).status, 405);

    assert.deepEqual((await s.collect("pc")).commands, [], "nothing refused was queued");
  } finally {
    s.close();
  }
});

test("a control needs X-Agent-Box: 1, a known host and a JSON body of at most 16 KiB", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    for (const [opts, status, error] of [
      [{ xab: null }, 403, "forbidden"],
      [{ xab: "true" }, 403, "forbidden"],
      [{ host: null }, 400, "bad_request"],
      [{ host: "PC" }, 400, "bad_request"],
      [{ host: "lab" }, 400, "bad_request"],
      [{ body: "" }, 400, "bad_request"],
      [{ body: "{mode" }, 400, "bad_request"],
      [{ body: JSON.stringify({ pad: "x".repeat(MAX_CONTROL_BYTES) }) }, 413, "too_large"],
    ]) {
      const res = await s.control("/api/mode", opts);
      assert.equal(res.status, status, JSON.stringify(opts).slice(0, 80));
      assert.equal((await res.json()).error, error);
    }
    // Exactly 16 KiB is fine.
    const body = JSON.stringify({ pad: "x".repeat(MAX_CONTROL_BYTES - 10) });
    assert.equal(body.length, MAX_CONTROL_BYTES);
    assert.equal((await s.control("/api/mode", { body })).status, 202);
  } finally {
    s.close();
  }
});

test("a control nobody collects expires after 60 s; a collected one doesn't", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const late = await s.queue("/api/mode", { mode: "shared" });
    s.advance(COMMAND_TTL_MS + 1000);
    assert.deepEqual((await s.collect("pc")).commands, [], "too old to collect");
    assert.equal((await s.pageCommand(late)).body.status, "expired");
    assert.deepEqual((await s.collect("pc")).commands, []);

    const onTime = await s.queue("/api/mode", { mode: "full" });
    s.advance(COMMAND_TTL_MS);
    assert.equal((await s.pageCommand(onTime)).body.status, "queued", "60 s is still in time");
    assert.deepEqual((await s.collect("pc")).commands.map((c) => c.id), [onTime]);
    s.advance(5 * 60 * 1000);
    assert.equal((await s.pageCommand(onTime)).body.status, "running");
  } finally {
    s.close();
  }
});

test("controls and results are deleted ten minutes on, when the next control is queued", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const unanswered = await s.queue("/api/mode", { mode: "shared" });
    s.advance(1000);
    const answered = await s.queue("/api/mode", { mode: "full" });
    await s.collect("pc");
    s.advance(COMMAND_KEEP_MS - 500);
    assert.equal((await s.result("pc", answered, { status: 200 })).status, 204);

    s.advance(1000); // the first is 10 min + 0.5 s old; the second was answered 1 s ago
    await s.queue("/api/mode", { mode: "my-pc" });
    assert.equal((await s.pageCommand(unanswered)).status, 404);
    assert.equal((await s.pageCommand(answered)).body.status, "done");

    s.advance(COMMAND_KEEP_MS + 1);
    await s.queue("/api/mode", { mode: "my-pc" });
    assert.equal((await s.pageCommand(answered)).status, 404);
    assert.equal(s.storage.sql.exec("SELECT count(*) AS n FROM commands").one().n, 1, "only the newest is left");
  } finally {
    s.close();
  }
});

test("a host collects only its own controls, once, and answers only those", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    await s.put("lab");
    const forPc = await s.queue("/api/mode", { mode: "shared" }, "pc");
    const forLab = await s.queue("/api/boxes/lantern/delete", {}, "lab");
    const stillQueued = await s.queue("/api/mode", { mode: "full" }, "pc");

    // lab can't answer pc's control, collected or not.
    assert.equal((await s.result("lab", forPc, { status: 200 })).status, 404);
    assert.deepEqual((await s.collect("lab")).commands.map((c) => c.id), [forLab]);
    assert.equal((await s.result("pc", forLab, { status: 200 })).status, 404, "pc didn't collect lab's");
    assert.equal((await s.result("pc", forPc, { status: 200 })).status, 404, "pc hasn't collected it yet");

    assert.deepEqual((await s.collect("pc")).commands.map((c) => c.id), [forPc, stillQueued]);
    assert.deepEqual((await s.collect("pc")).commands, [], "collected once");
    assert.deepEqual((await s.collect("lab")).commands, []);
    assert.equal((await s.result("lab", forPc, { status: 200 })).status, 404);
    assert.equal((await s.result("pc", forPc, { status: 200 })).status, 204);

    for (const cid of ["c-000000000000", "nope", "C-" + forPc.slice(2)]) {
      const res = await s.result("pc", cid, { status: 200 });
      assert.equal(res.status, 404, cid);
      assert.equal((await res.json()).error, "not_found");
    }
    assert.equal((await s.poll("PC")).status, 400);
    assert.equal((await s.result("a".repeat(41), forPc, { status: 200 })).status, 400);
    assert.equal((await s.pageCommand("nope")).status, 404);
  } finally {
    s.close();
  }
});

test("a result is a status and an optional JSON body of at most 16 KiB", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const ids = [];
    for (let i = 0; i < 4; i++) ids.push(await s.queue("/api/mode", { mode: "shared" }));
    await s.collect("pc");

    for (const payload of ["", "nope", "[]", { body: {} }, { status: "200" }, { status: 99 }, { status: 600 }, { status: 200.5 }]) {
      const res = await s.result("pc", ids[0], payload);
      assert.equal(res.status, 400, JSON.stringify(payload));
    }
    const over = await s.result("pc", ids[0], { status: 200, body: "x".repeat(MAX_RESULT_BODY_BYTES - 1) });
    assert.equal(over.status, 413);
    const tooBig = await s.result("pc", ids[0], JSON.stringify({ status: 200, pad: "x".repeat(MAX_RESULT_REQUEST_BYTES) }));
    assert.equal(tooBig.status, 413);
    assert.equal((await s.pageCommand(ids[0])).body.status, "running", "nothing refused was stored");

    // boxd sends a reply that isn't JSON, or doesn't fit, as a JSON string cut to fit.
    const text = "x".repeat(MAX_RESULT_BODY_BYTES - 2);
    assert.equal((await s.result("pc", ids[0], { status: 502, body: text })).status, 204);
    assert.deepEqual((await s.pageCommand(ids[0])).body.result, { status: 502, body: text });

    // A 204 from boxd has no body.
    assert.equal((await s.result("pc", ids[1], { status: 204 })).status, 204);
    assert.deepEqual((await s.pageCommand(ids[1])).body.result, { status: 204 });

    const refusal = { error: "this login may not use this host's dashboard", code: "forbidden" };
    assert.equal((await s.result("pc", ids[2], { status: 403, body: refusal })).status, 204);
    assert.deepEqual((await s.pageCommand(ids[2])).body.result, { status: 403, body: refusal });
  } finally {
    s.close();
  }
});

test("pollSec is 3 while an owner was seen in the last 5 minutes, else 30", async () => {
  const s = await setup();
  try {
    assert.equal((await s.collect("pc")).pollSec, 30, "no viewer yet");
    await s.api("/api/state");
    assert.equal((await s.collect("pc")).pollSec, 3);
    s.advance(VIEWER_WINDOW_MS);
    assert.equal((await s.collect("pc")).pollSec, 3);
    s.advance(1000);
    assert.equal((await s.collect("pc")).pollSec, 30);
    // A host's own requests don't count as a viewer.
    await s.put("pc");
    assert.equal((await s.collect("pc")).pollSec, 30);
  } finally {
    s.close();
  }
});

test("a poll that finds nothing writes no row, and is still counted in usage", async () => {
  const s = await setup();
  try {
    await s.put("pc");
    const before = s.changes();
    for (let i = 0; i < 3; i++) assert.deepEqual((await s.collect("pc")).commands, []);
    assert.equal(s.changes(), before, "empty polls changed rows");

    // put (1) + three polls + this read (1).
    const usage = await (await s.v1("/v1/usage")).json();
    assert.equal(usage.requests, 5);
  } finally {
    s.close();
  }
});

test("the cloud pause is the controller's: read with either token, set by boxd or the page", async () => {
  const s = await setup();
  try {
    for (const token of [CLIENT_TOKEN, HOST_TOKEN]) {
      const res = await s.v1("/v1/cloud/pause", { token });
      assert.equal(res.status, 200);
      assert.deepEqual(await res.json(), { paused: false });
    }
    assert.equal((await s.v1("/v1/cloud/pause", { token: null })).status, 401);
    assert.equal((await s.v1("/v1/cloud/pause", { method: "PUT", body: '{"paused":true}' })).status, 403, "client token can't set it");
    const post = await s.v1("/v1/cloud/pause", { method: "POST", token: HOST_TOKEN, body: "{}" });
    assert.equal(post.status, 405);
    assert.equal(post.headers.get("allow"), "GET, PUT");
    for (const body of ["", "{}", '{"paused":"yes"}', '{"paused":true,"by":7}', "[true]"]) {
      assert.equal((await s.v1("/v1/cloud/pause", { method: "PUT", token: HOST_TOKEN, body })).status, 400, body);
    }

    // boxd's own button: {paused, by}, answered with the pause as cloud-pause.json.
    s.setNow("2026-11-29T18:10:00Z");
    const fixture = readFixture("cloud-pause.json");
    const put = await s.v1("/v1/cloud/pause", { method: "PUT", token: HOST_TOKEN, body: JSON.stringify({ paused: true, by: "owner@example.com" }) });
    assert.equal(put.status, 200);
    assert.deepEqual(await put.json(), fixture);
    assert.deepEqual(await (await s.v1("/v1/cloud/pause")).json(), fixture);
    let state = await (await s.api("/api/state")).json();
    assert.equal(state.cloudPaused, true);
    assert.equal(state.cloudPausedBy, "owner@example.com");
    assert.equal(state.cloudPausedAt, "2026-11-29T18:10:00Z");

    // The page's switch is answered by the controller, never queued; by is the Access email.
    s.setNow("2026-11-29T18:20:00Z");
    assert.equal((await s.control("/api/cloud/pause", { body: '{"paused":false}', xab: null })).status, 403);
    assert.equal((await s.control("/api/cloud/pause", { body: '{"paused":0}' })).status, 400);
    const pageRes = await s.control("/api/cloud/pause", { body: '{"paused":false}', host: null });
    assert.equal(pageRes.status, 200);
    const unpaused = { paused: false, by: "owner@example.com", at: "2026-11-29T18:20:00Z" };
    assert.deepEqual(await pageRes.json(), unpaused);
    assert.deepEqual(await (await s.v1("/v1/cloud/pause", { token: HOST_TOKEN })).json(), unpaused);
    state = await (await s.api("/api/state")).json();
    assert.equal(state.cloudPaused, false);
    assert.equal(state.cloudPausedAt, "2026-11-29T18:20:00Z");
    assert.equal(s.storage.sql.exec("SELECT count(*) AS n FROM commands").one().n, 0);
  } finally {
    s.close();
  }
});
