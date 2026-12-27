import assert from "node:assert/strict";
import test from "node:test";
import { createMockStorage } from "../../controller/test/sqlshim.mjs";
import { MAX_KEPT, MAX_PER_HOUR, Notes, PAGE } from "../src/notes.js";
import { MAX_BODY_BYTES, MAX_TEXT, makeWorker } from "../src/worker.js";

function setup(t, { allow = () => true, token = "read-me" } = {}) {
  const storage = createMockStorage();
  t.after(() => storage.close());
  const clock = { now: new Date("2026-12-26T12:00:00Z") };
  const notes = new Notes(storage.sql, () => clock.now);
  const keys = [];
  const env = {
    READ_TOKEN: token,
    INBOX: { idFromName: (n) => n, get: () => notes },
    PER_SENDER: { limit: async ({ key }) => (keys.push(key), { success: allow() }) },
  };
  const worker = makeWorker();
  const call = (method, query = "", { body, auth, headers = {} } = {}) =>
    worker.fetch(
      new Request(`https://tell.example/v1/notes${query}`, {
        method,
        body: typeof body === "object" ? JSON.stringify(body) : body,
        headers: { ...headers, ...(auth ? { authorization: `Bearer ${auth}` } : {}) },
      }),
      env,
    );
  const list = async (query = "") => (await (await call("GET", query, { auth: "read-me" })).json()).notes;
  return { call, clock, env, keys, list, notes, storage, worker };
}

test("anyone can send a note, and the token's holder reads it", async (t) => {
  const s = setup(t);
  const lastJob = { host: "incus", size: "medium", state: "lost", exit: 75 };
  const res = await s.call("POST", "", { body: { text: " the queue confused me ", version: "v0.9.0", os: "windows", lastJob } });
  assert.equal(res.status, 202);
  assert.deepEqual(await s.list(), [
    { id: 1, at: "2026-12-26T12:00:00.000Z", text: "the queue confused me", version: "v0.9.0", os: "windows", lastJob },
  ]);
});

test("only the known fields are kept, and nothing about the sender", async (t) => {
  const s = setup(t);
  await s.call("POST", "", {
    body: { text: "hi", repo: "secret-repo", version: "a path/with spaces", os: 7, lastJob: { host: "incus", job: "secret-repo.1", exit: "x" } },
    headers: { "cf-connecting-ip": "203.0.113.9", "user-agent": "secret-agent" },
  });
  assert.deepEqual(s.keys, ["203.0.113.9"]);
  const stored = JSON.stringify(s.storage.sql.exec("SELECT * FROM notes").toArray());
  assert.doesNotMatch(stored, /secret|203\.0|path/);
  assert.deepEqual((await s.list())[0].lastJob, { host: "incus" });
});

test("reading and deleting need the token", async (t) => {
  const s = setup(t);
  await s.call("POST", "", { body: { text: "hi" } });
  for (const auth of [undefined, "wrong", "read-me2"]) {
    assert.equal((await s.call("GET", "", { auth })).status, 401);
    assert.equal((await s.call("DELETE", "?through=9", { auth })).status, 401);
  }
  assert.equal((await s.list()).length, 1);
});

test("with no token set, nobody reads", async (t) => {
  const s = setup(t, { token: undefined });
  for (const auth of ["undefined", "", "x"]) assert.equal((await s.call("GET", "", { auth })).status, 401);
});

test("a body that is too big or isn't a note is refused", async (t) => {
  const s = setup(t);
  assert.equal((await s.call("POST", "", { body: "x".repeat(MAX_BODY_BYTES + 1) })).status, 413);
  const stream = new ReadableStream({
    pull(c) {
      c.enqueue(new Uint8Array(16384));
    },
  });
  const req = new Request("https://tell.example/v1/notes", { method: "POST", body: stream, duplex: "half" });
  assert.equal((await s.worker.fetch(req, s.env)).status, 413);
  for (const body of ["", "nope", "null", "[]", { text: "  " }, { text: 3 }]) {
    assert.equal((await s.call("POST", "", { body })).status, 400);
  }
  await s.call("POST", "", { body: { text: "y".repeat(MAX_TEXT + 5) } });
  assert.equal((await s.list())[0].text.length, MAX_TEXT);
});

test("one sender's flood stops before the inbox", async (t) => {
  const s = setup(t, { allow: () => false });
  assert.equal((await s.call("POST", "", { body: { text: "hi" } })).status, 429);
  assert.equal((await s.list()).length, 0);
});

test("everyone's notes together are limited by the hour", async (t) => {
  const s = setup(t);
  for (let i = 0; i < MAX_PER_HOUR; i++) assert.equal(s.notes.add({ text: "x" }), "ok");
  assert.equal((await s.call("POST", "", { body: { text: "one more" } })).status, 429);
  s.clock.now = new Date("2026-12-26T13:00:01Z");
  assert.equal((await s.call("POST", "", { body: { text: "one more" } })).status, 202);
});

test("a full inbox takes no more until notes are deleted, and ids go on", async (t) => {
  const s = setup(t);
  for (let i = 0; i < MAX_KEPT; i++) {
    if (i % MAX_PER_HOUR === 0) s.clock.now = new Date(s.clock.now.getTime() + 3600_000);
    assert.equal(s.notes.add({ text: "x" }), "ok");
  }
  s.clock.now = new Date(s.clock.now.getTime() + 3600_000);
  assert.equal((await s.call("POST", "", { body: { text: "late" } })).status, 503);
  assert.equal(s.notes.list(MAX_KEPT).full, true);
  assert.equal((await s.call("DELETE", `?through=${MAX_KEPT}`, { auth: "read-me" })).status, 200);
  assert.equal(s.notes.list(0).full, false);
  assert.equal((await s.call("POST", "", { body: { text: "late" } })).status, 202);
  assert.deepEqual((await s.list(`?after=${MAX_KEPT}`)).map((n) => [n.id, n.text]), [[MAX_KEPT + 1, "late"]]);
});

test("notes list in pages, oldest first, after an id", async (t) => {
  const s = setup(t);
  for (let i = 1; i <= PAGE + 2; i++) s.notes.add({ text: `n${i}` });
  assert.equal((await s.list()).length, PAGE);
  assert.deepEqual((await s.list(`?after=${PAGE}`)).map((n) => n.text), [`n${PAGE + 1}`, `n${PAGE + 2}`]);
});

test("bad queries, methods and paths", async (t) => {
  const s = setup(t);
  assert.equal((await s.call("GET", "?after=x", { auth: "read-me" })).status, 400);
  assert.equal((await s.call("DELETE", "", { auth: "read-me" })).status, 400);
  assert.equal((await s.call("PUT", "", { body: "x" })).status, 405);
  assert.equal((await s.worker.fetch(new Request("https://tell.example/"), s.env)).status, 404);
});
