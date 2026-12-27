// Cloud jobs' kept files (#855): the upload address, the archive back, and the hourly clean-up.
import assert from "node:assert/strict";
import test from "node:test";
import { MAX_KEEP_SEC, MAX_KEPT_BYTES, UPLOAD_SEC } from "../src/kept.js";
import { CLIENT_TOKEN, HOST_TOKEN, readFixture, setup } from "./harness.mjs";

const START = "2026-12-26T12:00:00Z";
const JOB = "lantern.20261226-120000-a1b2";
const HOUR = 3600 * 1000;

// The parts of an R2 bucket kept.js uses. list gives two objects a page.
function fakeBucket() {
  const objects = new Map();
  return {
    objects,
    async head(key) {
      return objects.get(key) ?? null;
    },
    async get(key) {
      const o = objects.get(key);
      return o ? { ...o, body: new Blob([o.bytes]).stream() } : null;
    },
    async put(key, body, { customMetadata }) {
      const bytes = new Uint8Array(await new Response(body).arrayBuffer());
      objects.set(key, { key, bytes, size: bytes.length, customMetadata });
    },
    async list({ cursor, include }) {
      assert.deepEqual(include, ["customMetadata"]);
      const all = [...objects.values()].sort((a, b) => (a.key < b.key ? -1 : 1)).filter((o) => !cursor || o.key > cursor);
      return all.length > 2 ? { objects: all.slice(0, 2), truncated: true, cursor: all[1].key } : { objects: all, truncated: false };
    },
    async delete(keys) {
      for (const k of keys) objects.delete(k);
    },
  };
}

async function withBucket(t) {
  const bucket = fakeBucket();
  const s = await setup({ start: START, env: { KEPT: bucket } });
  t.after(() => s.close());
  const ask = async (job, keepSec) => {
    const res = await s.v1(`/v1/kept/${job}`, { method: "POST", body: JSON.stringify({ keepSec }) });
    assert.equal(res.status, 200);
    const { url } = await res.json();
    assert.ok(url.startsWith(`https://ctl.example/v1/kept/${job}?`), url);
    return url.slice("https://ctl.example".length);
  };
  const upload = (address, body = "archive", headers = {}) =>
    s.send(address, { method: "PUT", body, headers: { "content-length": String(body.length), ...headers } });
  return { ...s, bucket, ask, upload };
}

test("a job's archive goes up by its address and comes back with the client token, until it expires", async (t) => {
  const s = await withBucket(t);
  const put = await s.upload(await s.ask(JOB, 48 * 3600));
  assert.equal(put.status, 201);
  assert.deepEqual(await put.json(), { until: "2026-12-28T12:00:00Z" });

  const got = await s.v1(`/v1/kept/${JOB}`);
  assert.equal(got.status, 200);
  assert.equal(got.headers.get("x-box-kept-until"), "2026-12-28T12:00:00Z");
  assert.equal(await got.text(), "archive");
  for (const [token, status] of [[HOST_TOKEN, 403], ["", 401], ["nope", 401]]) {
    assert.equal((await s.v1(`/v1/kept/${JOB}`, { token })).status, status);
  }
  assert.equal((await s.v1("/v1/kept/lantern.20261226-120000-none")).status, 404);

  s.advance(48 * HOUR);
  assert.equal((await s.v1(`/v1/kept/${JOB}`)).status, 404, "expired, though the cron hasn't run");
});

test("an upload address takes one upload, for its own job and time only", async (t) => {
  const s = await withBucket(t);
  const address = await s.ask(JOB, 3600);
  const cases = {
    "another job": address.replace(JOB, "lantern.20261226-120000-ffff"),
    "a longer keep": address.replace("keep=3600", "keep=604800"),
    "a later end": address.replace(/exp=\d+/, "exp=9999999999"),
    "no signature": address.replace(/&sig=.*/, ""),
    "a bad signature": address.replace(/sig=.*/, "sig=zz"),
    "nothing": `/v1/kept/${JOB}`,
  };
  for (const [name, bad] of Object.entries(cases)) {
    assert.equal((await s.upload(bad, "archive", { authorization: `Bearer ${CLIENT_TOKEN}` })).status, 403, name);
  }
  assert.equal(s.bucket.objects.size, 0);

  assert.equal((await s.upload(address)).status, 201);
  const again = await s.upload(address, "another");
  assert.equal(again.status, 409);
  assert.equal((await again.json()).error, "already_kept");
  assert.equal(await (await s.v1(`/v1/kept/${JOB}`)).text(), "archive");

  const late = await s.ask("lantern.20261226-120000-late", 3600);
  s.advance(UPLOAD_SEC * 1000);
  assert.equal((await s.upload(late)).status, 403);
});

test("an upload says its size, within the limit", async (t) => {
  const s = await withBucket(t);
  const address = await s.ask(JOB, 3600);
  assert.equal((await s.upload(address, "archive", { "content-length": String(MAX_KEPT_BYTES + 1) })).status, 413);
  assert.equal((await s.send(address, { method: "PUT", body: "archive" })).status, 411);
  assert.equal((await s.send(address, { method: "PUT" })).status, 411);
  assert.equal(s.bucket.objects.size, 0);
});

test("a keep time is whole seconds, at most 7 days, and only the client token asks", async (t) => {
  const s = await withBucket(t);
  await s.ask(JOB, MAX_KEEP_SEC);
  for (const body of ['{"keepSec":0}', `{"keepSec":${MAX_KEEP_SEC + 1}}`, '{"keepSec":1.5}', '{"keepSec":"60"}', "{}", "null", "["]) {
    assert.equal((await s.v1(`/v1/kept/${JOB}`, { method: "POST", body })).status, 400, body);
  }
  assert.equal((await s.v1(`/v1/kept/${JOB}`, { method: "POST", token: HOST_TOKEN, body: '{"keepSec":60}' })).status, 403);
  assert.equal((await s.v1("/v1/kept/not_a_job", { method: "POST", body: '{"keepSec":60}' })).status, 404);
});

test("the hourly cron deletes what expired and nothing else", async (t) => {
  const s = await withBucket(t);
  const id = (n) => `lantern.20261226-120000-000${n}`;
  for (let n = 1; n <= 5; n++) await s.upload(await s.ask(id(n), n % 2 ? 3600 : 48 * 3600));
  await s.bucket.put("someone-elses", "x", { customMetadata: { until: "2020-01-01T00:00:00Z" } });
  await s.bucket.put("lantern.no-time", "x", {});
  await s.worker.scheduled({}, s.env);
  assert.equal(s.bucket.objects.size, 7);
  s.advance(HOUR);
  await s.worker.scheduled({}, s.env);
  assert.deepEqual([...s.bucket.objects.keys()].sort(), [id(2), id(4), "lantern.no-time", "someone-elses"]);
});

test("GET /v1/fleet says whether there is a bucket, and without one the routes say how to get it", async (t) => {
  const s = await withBucket(t);
  assert.equal((await (await s.v1("/v1/fleet")).json()).keptFiles, true);
  assert.equal(readFixture("fleet-kept.json").keptFiles, true);

  const none = await setup({ start: START });
  t.after(() => none.close());
  assert.equal("keptFiles" in (await (await none.v1("/v1/fleet")).json()), false);
  for (const init of [{ method: "GET" }, { method: "POST", body: '{"keepSec":60}' }]) {
    const res = await none.v1(`/v1/kept/${JOB}`, init);
    assert.equal(res.status, 501);
    assert.match((await res.json()).message, /box setup cloudflare --redeploy/);
  }
  await none.worker.scheduled({}, none.env);
});
