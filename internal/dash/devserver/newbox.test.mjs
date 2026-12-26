// Boxes' New box (#462) and its Service (#463): box new and box service add, run by box app's
// window.boxConnections. Run as host.test.mjs says: the devserver with -scenario headless -still.
// Each test stands in for box app.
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

// answer(op, arg) is box app's binding, or null for a browser tab; calls land in window.fixtureCalls.
async function boxesPage(t, answer, gpu = false) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  for (const m of state.machines || []) m.config = { ...m.config, gpu };
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  if (answer) {
    await page.exposeFunction("fixtureAnswer", (op, arg) => answer(op, JSON.parse(arg)));
    await page.addInitScript(() => {
      window.fixtureCalls = [];
      // A box from before op hosts: loading.test.mjs has one that knows it.
      window.boxConnections = (op, arg) => (op === "hosts" ? Promise.reject(new Error('unknown op "hosts"')) : (window.fixtureCalls.push([op, JSON.parse(arg)]), window.fixtureAnswer(op, arg)));
    });
  }
  await page.goto(fixture + "/#boxes");
  await page.locator(".page-head").waitFor();
  return page;
}

const dialog = (page) => page.getByRole("dialog");

test("a browser tab has no New box", async (t) => {
  const page = await boxesPage(t, null);
  assert.equal(await page.locator('[data-key="box-new"]').count(), 0);
});

test("New box sends box new's flags and closes when it is made", async (t) => {
  const page = await boxesPage(t, () => ({ ok: true, log: "", name: "held" }), true);
  await page.locator('[data-key="box-new"]').click();
  const d = dialog(page);
  await d.getByRole("button", { name: "Small" }).click();
  await d.getByRole("group", { name: "GPU" }).getByRole("button", { name: "Yes" }).click();
  await d.getByText("At most two boxes share").waitFor();
  await d.getByLabel("Keep it for").selectOption("8h");
  await d.getByLabel("Name").fill("held");
  await d.getByLabel("Why").fill("Holding the GPU for tonight's training run.");
  await d.getByRole("button", { name: "Make box" }).click();
  await page.getByText("Box held is up.").waitFor();
  assert.equal(await d.count(), 0);
  const [[op, arg]] = await page.evaluate(() => window.fixtureCalls);
  assert.equal(op, "new");
  assert.deepEqual(arg, { name: "held", values: { size: "small+gpu", ttl: "8h", reason: "Holding the GPU for tonight's training run." } });
});

test("no GPU on the PC, no GPU choice", async (t) => {
  const page = await boxesPage(t, () => ({ ok: true, log: "x" }));
  await page.locator('[data-key="box-new"]').click();
  assert.equal(await dialog(page).getByRole("group", { name: "GPU" }).count(), 0);
  await dialog(page).getByRole("button", { name: "Make box" }).click();
  await page.getByText("is up.").waitFor();
  const [[, arg]] = await page.evaluate(() => window.fixtureCalls);
  assert.equal(arg.values.size, "medium");
});

test("a refusal stays in the dialog, and bad input is caught before box runs", async (t) => {
  const page = await boxesPage(t, () => ({ ok: false, error: "refused: no room for a large box; nothing started" }));
  await page.locator('[data-key="box-new"]').click();
  const d = dialog(page);
  await d.getByLabel("Name").fill("Bad Name");
  await d.getByRole("button", { name: "Make box" }).click();
  await d.getByRole("alert").getByText("lowercase letters").waitFor();
  assert.equal((await page.evaluate(() => window.fixtureCalls)).length, 0);
  await d.getByLabel("Name").fill("");
  await d.getByRole("button", { name: "Make box" }).click();
  await d.getByRole("alert").getByText("refused: no room for a large box").waitFor();
  assert.ok(await d.getByRole("button", { name: "Make box" }).isEnabled());
});

test("Service starts box service add with a command and port, without a time or the GPU", async (t) => {
  const page = await boxesPage(t, () => ({ ok: true, log: "", name: "search" }), true);
  await page.locator('[data-key="box-new"]').click();
  const d = dialog(page);
  await d.getByRole("button", { name: "Service", exact: true }).click();
  assert.ok(await d.getByLabel("Keep it for").isHidden());
  assert.ok(await d.getByText("GPU", { exact: true }).isHidden());
  await d.getByRole("button", { name: "Start service" }).click();
  await d.getByRole("alert").getByText("needs a name").waitFor();
  await d.getByLabel("Name").fill("search");
  await d.getByLabel("Command").fill("docker run --rm -p 8080:8080 my/image");
  await d.getByLabel("Port").fill("8080");
  await d.getByRole("button", { name: "Start service" }).click();
  await page.getByText("Service search is running.").waitFor();
  const [[op, arg]] = await page.evaluate(() => window.fixtureCalls);
  assert.equal(op, "service");
  assert.deepEqual(arg, { name: "search", values: { size: "small", command: "docker run --rm -p 8080:8080 my/image", port: "8080", reason: "" } });
});

test("Cancel while box works closes the dialog, and box's answer comes as a toast", async (t) => {
  let finish;
  const page = await boxesPage(t, () => new Promise((r) => (finish = r)));
  await page.locator('[data-key="box-new"]').click();
  const d = dialog(page);
  await d.getByRole("button", { name: "Make box" }).click();
  await d.getByText("Making…").waitFor();
  await d.getByRole("button", { name: "Cancel" }).click();
  assert.equal(await d.count(), 0);
  finish({ ok: false, error: "The PC is in My PC mode, so no box starts until its owner switches to Shared or Full." });
  await page.getByText("The PC is in My PC mode").waitFor();
});

test("Box, Service, Box keeps the size Box had, and Service's fields go", async (t) => {
  const page = await boxesPage(t, () => ({ ok: true, name: "x" }));
  await page.locator('[data-key="box-new"]').click();
  const d = dialog(page);
  await d.getByRole("button", { name: "Large" }).click();
  await d.getByRole("button", { name: "Service", exact: true }).click();
  await d.getByRole("button", { name: "Service", exact: true }).click();
  await d.getByRole("button", { name: "Box", exact: true }).click();
  assert.equal(await d.getByRole("button", { name: "Large" }).getAttribute("aria-pressed"), "true");
  assert.ok(await d.getByLabel("Command").isHidden());
  assert.match(await d.locator(".new-field .row-description").first().textContent(), /^8 CPUs, 8\.0 GiB of memory/);
});
