// Settings' This laptop row (#465): this laptop's box, its update channel, Update now and Roll back,
// run through box app's window.boxConnections. Run as host.test.mjs says: the devserver with
// -scenario headless -still. Each test stands in for box app with its own answers.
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

const self = (more = {}) => ({ version: "v0.4.2", channel: "stable", latest: "v0.4.3", checked: "2026-12-10T03:40:00Z", rollback: true, ...more });

// answer(op, arg) is what box app's binding says; null leaves window.boxConnections out, as in a
// browser tab. The page's calls are kept in window.fixtureCalls.
async function settingsPage(t, answer) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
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
  await page.goto(fixture + "/#settings");
  await page.getByRole("heading", { name: "Updates" }).waitFor();
  return page;
}

const laptop = (page) => page.locator(".row", { has: page.locator(".row-title", { hasText: /^This laptop$/ }) });
const calls = (page) => page.evaluate(() => window.fixtureCalls.map(([op]) => op));

test("a browser tab has no This laptop row", async (t) => {
  const page = await settingsPage(t, null);
  await page.getByRole("heading", { name: "History" }).waitFor();
  assert.equal(await laptop(page).count(), 0);
});

test("the row says what the laptop runs and what is out", async (t) => {
  const page = await settingsPage(t, () => self());
  const row = laptop(page);
  await row.getByText("Runs v0.4.2.").waitFor();
  assert.match(await row.locator(".row-description").textContent(), /v0\.4\.3 is out; box mcp installs it within the hour while an agent session runs\./);
  assert.equal((await row.locator('[data-key="laptop-update"]').textContent()).trim(), "Update now");
  assert.equal(await row.locator('[data-key="laptop-channel-stable"]').getAttribute("aria-pressed"), "true");
  await row.locator('[data-key="laptop-rollback"]').waitFor();
});

test("a dev build has no Update now, no channel and no Roll back without a build to go back to", async (t) => {
  const page = await settingsPage(t, () => self({ version: "", latest: "", rollback: false }));
  const row = laptop(page);
  await row.getByText("Runs a dev build").waitFor();
  assert.equal(await row.locator('[data-key="laptop-update"]').count(), 0);
  assert.equal(await row.locator('[data-key="laptop-channel-stable"]').count(), 0);
  assert.equal(await row.locator('[data-key="laptop-rollback"]').count(), 0);
});

test("after a rollback the row says only a press installs the release rolled back from", async (t) => {
  const page = await settingsPage(t, () => self({ skip: "v0.4.3" }));
  const row = laptop(page);
  await row.getByText("v0.4.3 is out; you rolled back from it, so only Update now installs it.").waitFor();
});

test("up to date, the button checks rather than updates", async (t) => {
  const page = await settingsPage(t, () => self({ version: "v0.4.3" }));
  const row = laptop(page);
  await row.getByText("Runs v0.4.3. Up to date.").waitFor();
  assert.equal((await row.locator('[data-key="laptop-update"]').textContent()).trim(), "Check for updates");
});

test("an update installed while the window is open says to reopen it", async (t) => {
  const page = await settingsPage(t, () => self({ version: "v0.4.3", running: "v0.4.2" }));
  await laptop(page).getByText("This window still runs v0.4.2; reopen box app to use v0.4.3.").waitFor();
});

test("the window running what is installed says nothing of reopening, and box app installs", async (t) => {
  const page = await settingsPage(t, () => self({ running: "v0.4.2" }));
  const row = laptop(page);
  await row.getByText("Runs v0.4.2.").waitFor();
  const text = await row.locator(".row-description").textContent();
  assert.doesNotMatch(text, /reopen/);
  assert.match(text, /v0\.4\.3 is out; box app installs it at its next hourly check\./);
});

test("Update now runs box update, shows its last line and asks again", async (t) => {
  let version = "v0.4.2";
  const page = await settingsPage(t, (op) => {
    if (op === "update") return (version = "v0.4.3"), { ok: true, log: "box: updating v0.4.2 -> v0.4.3\nbox: updated to v0.4.3" };
    return self({ version });
  });
  const row = laptop(page);
  await row.locator('[data-key="laptop-update"]').click();
  await row.getByText("box: updated to v0.4.3").waitFor();
  await row.getByText("Runs v0.4.3. Up to date.").waitFor();
  assert.deepEqual(await calls(page), ["self", "update", "self"]);
});

test("a channel change sends the channel, and a failure shows inline", async (t) => {
  const page = await settingsPage(t, (op) => (op === "channel" ? { ok: false, error: "another box is updating; try again in a minute" } : self()));
  const row = laptop(page);
  await row.locator('[data-key="laptop-channel-nightly"]').click();
  await row.getByRole("alert").getByText("another box is updating").waitFor();
  const sent = await page.evaluate(() => window.fixtureCalls.find(([op]) => op === "channel")[1]);
  assert.deepEqual(sent, { values: { channel: "nightly" } });
});

test("Roll back asks first, then runs box update --rollback", async (t) => {
  const page = await settingsPage(t, (op) => (op === "rollback" ? { ok: true, log: "box: rolled back to v0.4.1" } : self()));
  const row = laptop(page);
  await row.locator('[data-key="laptop-rollback"]').click();
  assert.deepEqual(await calls(page), ["self"]);
  await page.getByRole("button", { name: "Roll back", exact: true }).last().click();
  await row.getByText("box: rolled back to v0.4.1").waitFor();
  assert.ok((await calls(page)).includes("rollback"));
});
