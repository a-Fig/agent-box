// The dashboard's notes on a host's page (#499): /api/notes, behind Access, by the owner's email.
import test from "node:test";
import assert from "node:assert/strict";
import { makeWorker, Fleet } from "../src/index.js";
import { createAccessVerifier } from "../src/access.js";
import { createMockStorage } from "./sqlshim.mjs";
import { AUD, TEAM, fakeCerts, makeKey, signToken } from "./jwt.mjs";

const key = await makeKey("k1");

async function setup() {
  const storage = createMockStorage();
  const fleet = new Fleet({ storage }, {}, { now: () => new Date("2026-12-10T05:00:00Z") });
  const worker = makeWorker({ verifyAccess: createAccessVerifier({ fetch: fakeCerts([key]).fetch }) });
  const env = {
    HOST_TOKEN: "host-secret-token",
    CLIENT_TOKEN: "client-secret-token",
    ACCESS_TEAM: TEAM,
    ACCESS_AUD: AUD,
    OWNERS: "owner@example.com",
    FLEET: { idFromName: (n) => n, get: () => ({ fetch: (req) => fleet.fetch(req) }) },
  };
  const jwt = await signToken(key);
  const call = async (method, headers = {}, body) => {
    const res = await worker.fetch(new Request("https://ctl.example/api/notes", {
      method,
      headers: { "cf-access-jwt-assertion": jwt, "content-type": "application/json", ...headers },
      body: body === undefined ? undefined : JSON.stringify(body),
    }), env);
    return { status: res.status, body: await res.json() };
  };
  const v1 = (path, token) => worker.fetch(new Request("https://ctl.example" + path, { headers: { authorization: "Bearer " + token } }), env);
  return { call, v1, close: () => storage.close() };
}

test("the page reads and saves a host's notes, recorded by the Access email", async (t) => {
  const { call, v1, close } = await setup();
  t.after(close);
  const host = { "x-agent-box-host": "example-pc" };

  let r = await call("GET", host);
  assert.equal(r.status, 200);
  assert.deepEqual(r.body, { notes: { id: "example-pc", rev: 0 }, editable: true });

  r = await call("POST", { ...host, "x-agent-box": "1" }, { rev: 0, prose: "Old gaming PC.", specs: { gpu: "Example GPU" }, by: "someone else" });
  assert.equal(r.status, 200);
  assert.equal(r.body.editable, true);
  assert.equal(r.body.notes.rev, 1);
  assert.deepEqual(r.body.notes.prose, { text: "Old gaming PC.", by: "owner@example.com", at: "2026-12-10T05:00:00Z" });
  assert.equal(r.body.notes.specs.gpu.by, "owner@example.com");

  // The same notes hosts and box read.
  const got = await (await v1("/v1/hosts/example-pc/notes", "client-secret-token")).json();
  assert.equal(got.rev, 1);
  assert.equal(got.prose.text, "Old gaming PC.");

  // A save from an older revision changes nothing.
  r = await call("POST", { ...host, "x-agent-box": "1" }, { rev: 0, prose: "Mine." });
  assert.equal(r.status, 409);
  assert.equal(r.body.error, "conflict");
  assert.equal((await call("GET", host)).body.notes.prose.text, "Old gaming PC.");
});

test("notes need a host, and a save needs the control header", async (t) => {
  const { call, close } = await setup();
  t.after(close);
  assert.equal((await call("GET")).status, 400);
  assert.equal((await call("GET", { "x-agent-box-host": "Not A Host" })).status, 400);
  const r = await call("POST", { "x-agent-box-host": "example-pc" }, { rev: 0, prose: "x" });
  assert.equal(r.status, 403);
  assert.equal((await call("PUT", { "x-agent-box-host": "example-pc", "x-agent-box": "1" }, {})).status, 405);
});
