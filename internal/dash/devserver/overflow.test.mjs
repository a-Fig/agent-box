// An overflow host (#910): it is in Fleet while it sleeps, with what fits there or why nothing does,
// and has a page. Run as host.test.mjs says: the devserver with -scenario headless -still.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { after, before, test } from "node:test";

const { chromium } = createRequire(import.meta.url)("playwright-core");
const fixture = process.env.DASH_FIXTURE_URL || "http://127.0.0.1:7767";
let browser;

before(async () => {
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
});
after(() => browser?.close());

async function open(t, hash, change, box) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  t.after(async () => {
    await page.close();
    assert.deepEqual(errors, []);
  });
  const state = await (await page.request.get(fixture + "/api/state")).json();
  change(state);
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  if (box) {
    await page.exposeFunction("fixtureAnswer", (op, arg) => box(op, JSON.parse(arg || "null")));
    await page.addInitScript(() => (window.boxConnections = (op, arg) => window.fixtureAnswer(op, arg)));
  }
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.goto(fixture + "/" + hash);
  await page.locator(".sidebar").waitFor();
  return page;
}

const laptop = (now, more) => ({ id: "laptop", name: "laptop", asleep: true, cpuPct: 18, memFree: 2.6 * 2 ** 30, memTotal: 15.4 * 2 ** 30, diskFree: 64 * 2 ** 30, reportedAt: now, reportedBy: "laptop", ...more });
const why = "2.6GiB RAM free, and a mini box needs 1GiB with 3.0GiB kept back";
const side = (page) => page.locator('[data-key="host-overflow/laptop"] .side-host-line');

test("an asleep host is in Fleet, and its page says why no job goes there", async (t) => {
  const page = await open(t, "#overview", (s) => (s.overflow = [laptop(s.now, { noRoom: why })]));
  assert.equal(await side(page).textContent(), "Asleep · no room");
  await page.locator('[data-key="host-overflow/laptop"]').click();
  await page.getByRole("heading", { name: "laptop" }).waitFor();
  await page.locator("#content").getByText("No job goes there now: " + why + ".").waitFor();
  await page.getByText("2.6 GiB of 15.4 GiB").waitFor();
});

test("one with room says the largest job that can wake it, and one awake says so", async (t) => {
  const page = await open(t, "#overview", (s) => (s.overflow = [laptop(s.now, { size: "small" }), laptop(s.now, { id: "spare", name: "spare", asleep: false })]));
  assert.equal(await side(page).textContent(), "Asleep · room for a small");
  assert.match(await page.locator('[data-key="host-overflow/spare"] .side-host-line').textContent(), /^Awake /);
});

test("a machine that reports itself has one row, which says it is asleep once it is quiet", async (t) => {
  const seen = (s, stale, min) => {
    s.overflow = [laptop(s.now, { noRoom: why })];
    s.machines.push({ ...s.machines[0], id: "laptop", name: "Laptop", stale, seenAt: new Date(Date.parse(s.now) - min * 60e3).toISOString() });
  };
  const row = (page) => page.locator('[data-key="host-laptop"] .side-host-line');
  let page = await open(t, "#overview", (s) => seen(s, false, 0));
  assert.doesNotMatch(await row(page).textContent(), /Asleep/);
  assert.equal(await side(page).count(), 0);
  page = await open(t, "#overview", (s) => seen(s, true, 30));
  assert.equal(await row(page).textContent(), "Asleep · no room");
  assert.equal(await side(page).count(), 0);
  await page.locator('[data-key="host-laptop"]').click();
  await page.locator("#content").getByText("No job goes there now: " + why + ".").waitFor();
  await page.getByText("2.6 GiB of 15.4 GiB").waitFor();
});

test("box app asks the overflow hosts as it opens, so that box reports them", async (t) => {
  const asked = [];
  const row = (name, wake) => ({ id: name, name, kind: "pc", state: "checking", line: "", values: { wake } });
  const page = await open(t, "#overview", () => {}, (op, arg) => {
    if (op === "hosts") return { kinds: [], connections: [row("pc", ""), row("laptop", "https://laptop.example")] };
    if (op === "probe") asked.push(arg.name);
    return row(arg?.name, "");
  });
  await page.waitForFunction(() => document.querySelector(".sidebar"));
  for (let i = 0; i < 50 && !asked.length; i++) await page.waitForTimeout(50);
  assert.deepEqual(asked, ["laptop"]);
});
