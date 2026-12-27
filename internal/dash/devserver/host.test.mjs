// Start the devserver with -scenario headless -still, make playwright-core
// available on NODE_PATH, then run node --test internal/dash/devserver/host.test.mjs.
// DASH_FIXTURE_URL and CHROMIUM_PATH override the fixture URL and Chromium path.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { after, before, test } from "node:test";

const { chromium } = createRequire(import.meta.url)("playwright-core");
const fixture = process.env.DASH_FIXTURE_URL || "http://127.0.0.1:7767";
const tick = "2026-11-26T12:00:00";
let browser;

before(async () => {
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
});
after(() => browser?.close());

async function hostPage(t, arrange = () => {}) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  arrange(state);
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.addInitScript(() => {
    // Deliver the fixture's events in the test's order.
    window.EventSource = class extends EventTarget {
      constructor() {
        super();
        window.fixtureEvents = this;
      }
      close() {}
    };
  });
  await page.goto(fixture + "/#fleet/" + state.machines[0].id);
  await page.getByRole("heading", { name: "Builds", exact: true }).waitFor();
  return { page, state };
}

function event(page, type, payload) {
  return page.evaluate(async ({ type, payload }) => {
    window.fixtureEvents.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(payload) }));
    await new Promise(requestAnimationFrame);
  }, { type, payload });
}

function row(page, title) {
  return page.locator(".row").filter({ has: page.locator(".row-title").filter({ hasText: new RegExp("^" + title) }) });
}

test("custom prereleases compare against stable and unsupported tags show unknown", async (t) => {
  const { page, state } = await hostPage(t, (state) => {
    state.updates = { latest: "v0.3.0", checkedAt: tick + "Z" };
    state.machines[0].boxd.tag = "v0.3.1-rc.1";
    state.machines[0].tray.tag = "custom";
  });
  const boxd = row(page, "boxd");
  const tray = row(page, "Tray");
  await boxd.getByText("ahead of stable", { exact: true }).waitFor();
  await tray.getByText("unknown", { exact: true }).waitFor();
  assert.equal(await page.getByText(/is a dev build/).count(), 0);

  state.machines[0].boxd.tag = "v0.3.0-rc.1";
  state.machines[0].tray.tag = "";
  await event(page, "machine", state.machines[0]);
  await boxd.getByText("update available", { exact: true }).waitFor();
  await tray.getByText("dev build", { exact: true }).waitFor();
});

test("the update badge describes the comparison without promising an install", async (t) => {
  const { page } = await hostPage(t, (state) => {
    state.updates = { latest: "v0.3.1", checkedAt: tick + "Z" };
  });
  const badge = row(page, "Tray").getByText("update available", { exact: true });
  assert.equal(await badge.getAttribute("aria-description"), "Behind the latest stable release (v0.3.1).");
});

test("delayed checks cannot replace a newer result from either path", async (t) => {
  const { page } = await hostPage(t);
  const older = { latest: "v0.3.0", checkedAt: tick + "Z" };
  const first = { latest: "v0.3.1", checkedAt: tick + ".000000001Z" };
  const newer = { latest: "v0.3.2", checkedAt: tick + ".000000002Z" };
  const latest = row(page, "Latest stable release");
  const check = page.getByRole("button", { name: "Check for updates" });
  let releaseDelayed;
  const delayReply = new Promise((resolve) => { releaseDelayed = resolve; });
  let checks = 0;
  await page.route("**/api/updates/check", async (route) => {
    if (++checks === 1) return route.fulfill({ json: first });
    await delayReply;
    return route.fulfill({ json: older });
  });
  await check.click();
  await latest.getByText(first.latest, { exact: true }).waitFor();
  await event(page, "updates", older);
  assert.equal(await latest.locator("[data-t]").getAttribute("data-t"), first.checkedAt);
  await event(page, "updates", newer);
  await latest.getByText(newer.latest, { exact: true }).waitFor();
  await check.click();
  try {
    await page.getByRole("button", { name: "Checking…" }).waitFor();
  } finally {
    releaseDelayed();
  }
  await check.waitFor();
  assert.equal(await latest.locator("[data-t]").getAttribute("data-t"), newer.checkedAt);
});

test("the initial stream snapshot cannot replace a newer check response", async (t) => {
  const { page, state } = await hostPage(t, (state) => {
    state.updates = { latest: "v0.3.0", checkedAt: tick + "Z" };
  });
  const newer = { latest: "v0.3.1", checkedAt: tick + ".000000001Z" };
  const latest = row(page, "Latest stable release");
  await page.route("**/api/updates/check", (route) => route.fulfill({ json: newer }));
  await page.getByRole("button", { name: "Check for updates" }).click();
  await latest.getByText(newer.latest, { exact: true }).waitFor();
  await event(page, "state", state);
  assert.equal(await latest.locator("[data-t]").getAttribute("data-t"), newer.checkedAt);
  assert.equal(await latest.getByText(newer.latest, { exact: true }).count(), 1);
});

test("matching release badges keep keyboard focus on the same component after a redraw", async (t) => {
  const { page, state } = await hostPage(t, (state) => {
    state.updates = { latest: "" };
  });
  const tray = row(page, "Tray").getByText("not checked", { exact: true });
  await tray.focus();
  await event(page, "machine", state.machines[0]);
  assert.equal(await tray.evaluate((el) => el === document.activeElement), true);
});

test("Settings holds the host's Updates and this browser's choices, and is reached from the sidebar's foot", async (t) => {
  const { page, state } = await hostPage(t);
  await page.locator(".sidebar-foot").getByRole("link", { name: "Settings" }).click();
  await page.getByRole("heading", { name: "This browser", exact: true }).waitFor();
  // The host's Updates row, then its History row (#337).
  assert.deepEqual(await page.locator(".content .row-title").allTextContents(), [state.machines[0].name, state.machines[0].name, "Theme", "Running job logs"]);
  assert.equal(await page.getByRole("heading", { name: "Builds", exact: true }).count(), 0);
  assert.equal(await page.locator(".sidebar-menu").getByRole("link", { name: "Settings" }).count(), 0);
});

test("Settings' Updates row says what runs, switches the channel and goes back to stable", async (t) => {
  const nightly = "v0.3.2-nightly.20261128.1";
  const { page, state } = await hostPage(t, (state) => {
    const m = state.machines[0];
    m.boxd = { ...m.boxd, tag: nightly };
    m.tray = { ...m.tray, commit: m.boxd.commit, tag: nightly, updatesOff: true };
    m.updates = { channel: "nightly" };
    state.updates = { latest: "v0.3.1", nightly, checkedAt: state.now };
  });
  const m = state.machines[0];
  const sent = [];
  const reply = (body) => ({ ...m, updates: { channel: body.channel || "nightly", ...(body.channel ? {} : { hold: nightly }) } });
  for (const path of ["**/api/machine/updates", "**/api/machine/updates/back"]) {
    await page.route(path, (route) => {
      const body = route.request().postDataJSON();
      sent.push([new URL(route.request().url()).pathname, body]);
      return route.fulfill({ json: reply(body) });
    });
  }
  await page.goto(fixture + "/#settings");
  const updates = row(page, m.name);
  await updates.getByText("Runs " + nightly + ". Up to date.").waitFor();
  await updates.getByText(/AGENT_BOX_NO_UPDATE turns the tray's updates off/).waitFor();
  assert.equal(await updates.getByRole("button", { name: "On, nightly" }).getAttribute("aria-pressed"), "true");

  await updates.getByRole("button", { name: "Go back to stable" }).click();
  await updates.getByText("Going back to the latest stable release from " + nightly + " at the hourly check.").waitFor();
  // Held: nothing more to go back from, and the line no longer calls the nightly up to date.
  assert.equal(await updates.getByRole("button", { name: "Go back to stable" }).count(), 0);
  assert.equal(await updates.getByText("Up to date.").count(), 0);

  await updates.getByRole("button", { name: "Off", exact: true }).click();
  await page.waitForFunction((k) => document.querySelector(`[data-key="${k}"]`)?.getAttribute("aria-pressed") === "true", "updates-" + m.id + "-off");
  assert.deepEqual(sent, [
    ["/api/machine/updates/back", {}],
    ["/api/machine/updates", { channel: "off" }],
  ]);

  // A failed change says why in the row.
  await page.unroute("**/api/machine/updates");
  await page.route("**/api/machine/updates", (route) => route.fulfill({ status: 502, json: { error: "Incus didn't answer", code: "incus" } }));
  await updates.getByRole("button", { name: "On", exact: true }).click();
  await updates.getByRole("alert").filter({ hasText: "Incus didn't answer" }).waitFor();
});

test("Settings has no Updates row for a boxd from before the choice", async (t) => {
  const { page } = await hostPage(t, (state) => {
    delete state.machines[0].updates;
  });
  await page.goto(fixture + "/#settings");
  await page.getByRole("heading", { name: "This browser", exact: true }).waitFor();
  assert.equal(await page.getByRole("heading", { name: "Updates", exact: true }).count(), 0);
});

test("two arrow keys before a redraw move a choice twice", async (t) => {
  const { page } = await hostPage(t);
  await page.goto(fixture + "/#settings");
  await page.getByRole("radio", { name: "Dark" }).click();
  await page.getByRole("radio", { name: "Dark", checked: true }).waitFor();
  await page.evaluate(() => {
    for (let i = 0; i < 2; i++) document.activeElement.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true, cancelable: true }));
  });
  await page.getByRole("radio", { name: "Light", checked: true }).waitFor();
});

test("Settings' choices take the arrow keys and last through a reload", async (t) => {
  const { page } = await hostPage(t);
  await page.goto(fixture + "/#settings");
  await page.getByRole("radio", { name: "Folded" }).focus();
  await page.keyboard.press("ArrowRight");
  await page.getByRole("radio", { name: "Open", checked: true }).waitFor();
  assert.equal(await page.getByRole("radio", { name: "Open" }).evaluate((el) => el === document.activeElement), true);
  await page.getByRole("radio", { name: "Light" }).click();
  await page.reload();
  await page.getByRole("radio", { name: "Open", checked: true }).waitFor();
  await page.getByRole("radio", { name: "Light", checked: true }).waitFor();
});

test("an overflow PC's page has its queue wait and no other limit; an ordinary PC's has neither", async (t) => {
  const { page, state } = await hostPage(t, (state) => {
    Object.assign(state, { priorities: { hosts: {} }, hostLimits: {} });
    Object.assign(state.machines[0], { controllerId: "example-laptop" });
    state.machines[0].config.overflow = true;
  });
  let sent;
  await page.route("**/api/hosts/*/limits", async (route) => {
    sent = [new URL(route.request().url()).pathname, route.request().postDataJSON()];
    await route.fulfill({ json: { queueWaitSec: 120, by: "owner@example.com", at: state.now } });
  });
  assert.equal(await page.locator("form.limits input").count(), 1);
  const wait = page.getByLabel("Queue wait (minutes)");
  assert.equal(await wait.inputValue(), "0");
  await wait.fill("2");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText("by owner@example.com").waitFor();
  assert.deepEqual(sent, ["/api/hosts/example-laptop/limits", { queueWaitSec: 120 }]);
  assert.equal(await wait.inputValue(), "2");

  // A save that fails says so on the row alone: a toast is for a page that was left.
  await page.route("**/api/hosts/*/limits", (route) => route.fulfill({ status: 502, json: { error: "no answer" } }));
  await wait.fill("3");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByRole("alert").getByText("Not saved", { exact: false }).waitFor();
  assert.equal(await page.locator(".toast.bad").count(), 0);

  const plain = await hostPage(t, (state) => Object.assign(state, { priorities: { hosts: {} }, hostLimits: {} }));
  assert.equal(await plain.page.locator("form.limits").count(), 0);
});

test("a host in the sidebar's Fleet opens its page", async (t) => {
  const { page, state } = await hostPage(t);
  await page.goto(fixture + "/#overview");
  const m = state.machines[0];
  await page.locator(".side-host").filter({ hasText: m.name }).click();
  await page.getByRole("heading", { name: m.name, exact: true, level: 2 }).waitFor();
  assert.equal(await page.locator('.side-host[aria-current="page"]').count(), 1);
});

test("the foot's notice opens the host only once its builds are out of step past the hourly updates", async (t) => {
  const long = new Date(Date.now() - 3 * 3600e3).toISOString();
  const { page, state } = await hostPage(t, (state) => {
    state.updates = { latest: "v0.3.2", checkedAt: tick + "Z" };
  });
  const notice = page.locator(".sidebar-foot .side-notice");
  // A release that is out, and builds 20 minutes apart: both update within the hour, so no notice.
  assert.equal(await notice.count(), 0);
  state.machines[0].boxd.since = long;
  state.machines[0].tray.since = long;
  await event(page, "machine", state.machines[0]);
  await notice.waitFor();
  await page.goto(fixture + "/#settings");
  await notice.click();
  await page.getByRole("heading", { name: "Builds", exact: true }).waitFor();
});

test("builds that differ are judged by the host's update channel", async (t) => {
  const long = new Date(Date.now() - 3 * 3600e3).toISOString();
  const { page, state } = await hostPage(t, (state) => {
    const m = state.machines[0];
    Object.assign(m.boxd, { tag: "v0.3.0", since: long });
    Object.assign(m.tray, { tag: "v0.2.0", since: long });
    m.updates = { channel: "off" };
  });
  const m = state.machines[0];
  const notice = page.locator(".sidebar-foot .side-notice");
  // Off: neither installs anything by itself, so a day apart is no fault.
  await row(page, "Different builds").getByText("Updates are off for tray", { exact: false }).waitFor();
  assert.equal(await notice.count(), 0);

  // Nightly: a nightly on one should reach the other, and warns once it hasn't.
  m.updates = { channel: "nightly" };
  m.boxd.tag = "v0.3.1-nightly.20261126.1";
  m.tray.tag = "v0.3.0";
  await event(page, "machine", m);
  await row(page, "Out of step").getByText("tray still on v0.3.0", { exact: false }).waitFor();
  assert.equal(await notice.count(), 1);

  // A held nightly is going back to stable, and on stable no nightly installs by itself.
  m.updates = { channel: "nightly", hold: m.boxd.tag };
  await event(page, "machine", m);
  await row(page, "Different builds").getByText("don't install v0.3.1-nightly.20261126.1", { exact: false }).waitFor();
  m.updates = { channel: "stable" };
  await event(page, "machine", m);
  await row(page, "Different builds").getByText("from stable releases only", { exact: false }).waitFor();
  assert.equal(await notice.count(), 0);
});

test("a host is renamed from its page, and an empty name goes back to the host's own", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  let sent;
  await page.route("**/api/machine/name", async (route) => {
    sent = route.request().postDataJSON();
    const name = sent.name.trim() || m.name;
    await route.fulfill({ json: { ...m, name } });
  });
  await page.getByRole("button", { name: "Rename " + m.name }).click();
  const field = page.getByRole("textbox", { name: "Host name" });
  assert.equal(await field.evaluate((el) => el === document.activeElement), true);
  await field.fill("Tower");
  // A redraw while typing keeps the field, what is in it, and the focus.
  await event(page, "machine", m);
  assert.equal(await field.inputValue(), "Tower");
  assert.equal(await field.evaluate((el) => el === document.activeElement), true);
  await field.press("Enter");
  await page.getByRole("heading", { name: "Tower", exact: true, level: 2 }).waitFor();
  assert.deepEqual(sent, { name: "Tower" });
  await page.locator(".side-host").filter({ hasText: "Tower" }).waitFor();

  await page.getByRole("button", { name: "Rename Tower" }).click();
  await field.fill("");
  await page.getByRole("button", { name: "Save" }).click();
  await page.getByRole("heading", { name: m.name, exact: true, level: 2 }).waitFor();

  await page.getByRole("button", { name: "Rename " + m.name }).click();
  await field.press("Escape");
  await field.waitFor({ state: "detached" });
});

// A redraw while the rename field is open leaves the field on the page, so an input method's
// composition and the undo history survive it (#328).
test("a redraw keeps the rename field's undo and a composition going", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  await page.getByRole("button", { name: "Rename " + m.name }).click();
  const field = page.getByRole("textbox", { name: "Host name" });
  await field.focus();
  await page.keyboard.press("End");
  await page.keyboard.type(" two");
  await event(page, "machine", m);
  await page.keyboard.press("ControlOrMeta+z");
  assert.equal(await field.inputValue(), m.name);

  await field.fill("A");
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Input.imeSetComposition", { text: "ni", selectionStart: 2, selectionEnd: 2 });
  await event(page, "machine", m);
  await cdp.send("Input.imeSetComposition", { text: "nih", selectionStart: 3, selectionEnd: 3 });
  await cdp.send("Input.insertText", { text: "你" });
  assert.equal(await field.inputValue(), "A你");
  // The rest of the page still follows the stream.
  await event(page, "machine", { ...m, mode: "mypc" });
  await page.locator(".machine-head .badge").filter({ hasText: "My PC" }).waitFor();
  assert.equal(await field.inputValue(), "A你");
});

test("Enter saves once, against the name as it is now, and a failed save keeps the field", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  let posts = 0;
  await page.route("**/api/machine/name", (route) => {
    posts++;
    route.fulfill({ status: 502, json: { error: "Incus didn't answer", code: "incus" } });
  });
  await page.getByRole("button", { name: "Rename " + m.name }).click();
  const field = page.getByRole("textbox", { name: "Host name" });
  // Another device renames the host while the field is open; typing the old name back is a change.
  await event(page, "machine", { ...m, name: "Elsewhere" });
  await field.fill(m.name);
  await field.press("Enter");
  await page.getByRole("alert").filter({ hasText: "Incus didn't answer" }).waitFor();
  assert.equal(posts, 1);
  assert.deepEqual(errors, []);
  await page.waitForFunction(() => document.activeElement?.getAttribute("aria-label") === "Host name");
});
