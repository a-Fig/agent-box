import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import worker, { Fleet } from "../src/index.js";
import { createMockStorage } from "./sqlshim.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const scenario = JSON.parse(
  fs.readFileSync(path.join(ROOT, "docs", "protocol", "controller-v1", "notes-scenario.json"), "utf8")
);
const TOKENS = { host: "host-secret-token", client: "client-secret-token" };

// expect is a subset of got: an object's listed keys, an array's every element.
function assertSubset(got, want, where) {
  if (Array.isArray(want)) {
    assert.ok(Array.isArray(got), `${where}: want an array, got ${JSON.stringify(got)}`);
    assert.equal(got.length, want.length, `${where}: length`);
    want.forEach((w, i) => assertSubset(got[i], w, `${where}[${i}]`));
  } else if (want !== null && typeof want === "object") {
    assert.ok(got !== null && typeof got === "object", `${where}: want an object, got ${JSON.stringify(got)}`);
    for (const [k, w] of Object.entries(want)) assertSubset(got[k], w, `${where}.${k}`);
  } else {
    assert.equal(got, want, where);
  }
}

// The step's body with fill and $rev applied.
function stepBody(step, rev) {
  if (!step.body) return undefined;
  const body = structuredClone(step.body);
  if (body.rev === "$rev") body.rev = rev;
  for (const [field, n] of Object.entries(step.fill ?? {})) {
    const parts = field.split(".");
    let obj = body;
    for (const p of parts.slice(0, -1)) obj = obj[p] ??= {};
    obj[parts.at(-1)] = "x".repeat(n);
  }
  return JSON.stringify(body);
}

test("the Worker follows notes-scenario.json (#478)", async () => {
  const storage = createMockStorage();
  const fleet = new Fleet({ storage }, {}, { now: () => new Date(scenario.now) });
  const env = { ...{ HOST_TOKEN: TOKENS.host, CLIENT_TOKEN: TOKENS.client }, FLEET: { idFromName: (n) => n, get: () => fleet } };
  let rev = 0;
  try {
    for (const step of scenario.steps) {
      let got;
      for (let i = 0; i < (step.times ?? 1); i++) {
        const headers = {};
        if (step.token !== "none") headers.authorization = `Bearer ${TOKENS[step.token]}`;
        const body = stepBody(step, rev);
        if (body !== undefined) headers["content-type"] = "application/json";
        const res = await worker.fetch(
          new Request(`https://ctl.example${step.path}`, { method: step.method, headers, body }),
          env
        );
        got = await res.json();
        assert.equal(res.status, step.status, `${step.name}: status (${JSON.stringify(got)})`);
        if (res.status === 200 && Number.isInteger(got.rev) && !step.path.includes("?")) rev = got.rev;
      }
      if (step.expect) assertSubset(got, step.expect, step.name);
      if (step.logLength !== undefined) assert.equal((got.log ?? []).length, step.logLength, `${step.name}: log length`);
      if (step.firstLogText !== undefined) assert.equal(got.log[0].text, step.firstLogText, `${step.name}: first entry`);
      if (step.specCount !== undefined) assert.equal(Object.keys(got.specs ?? {}).length, step.specCount, `${step.name}: specs`);
    }
  } finally {
    storage.close();
  }
});
