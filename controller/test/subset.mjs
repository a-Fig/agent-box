import assert from "node:assert/strict";

// want is a subset of got: an object's listed keys, an array's every element.
export function assertSubset(got, want, where) {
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
