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

test("Settings holds only what can be changed, and is reached from the sidebar's foot", async (t) => {
  const { page } = await hostPage(t);
  await page.locator(".sidebar-foot").getByRole("link", { name: "Settings" }).click();
  await page.getByRole("heading", { name: "This browser", exact: true }).waitFor();
  assert.equal(await page.getByRole("heading", { name: "Builds", exact: true }).count(), 0);
  assert.equal(await page.locator(".sidebar-menu").getByRole("link", { name: "Settings" }).count(), 0);
});

test("Settings renames a host, keeps what is typed through a redraw, and shows a failed save", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  let reply = { status: 502, json: { error: "Incus didn't answer", code: "incus" } };
  const sent = [];
  await page.route("**/api/machine/name", (route) => {
    sent.push(route.request().postDataJSON());
    return route.fulfill(reply);
  });
  await page.goto(fixture + "/#settings");
  const field = page.locator(`[data-key="set-name-${m.id}"]`);
  // Untouched, the field follows the host's name.
  await event(page, "machine", { ...m, name: "Elsewhere" });
  assert.equal(await field.inputValue(), "Elsewhere");
  // Touched, it keeps what is typed, the caret and the focus.
  await field.fill("Tower");
  await field.press("ArrowLeft");
  await event(page, "machine", m);
  assert.equal(await field.inputValue(), "Tower");
  assert.deepEqual(await field.evaluate((el) => [el === document.activeElement, el.selectionStart]), [true, 4]);
  await field.press("Enter");
  await row(page, "Name").getByRole("alert").filter({ hasText: "Incus didn't answer" }).waitFor();
  assert.equal(await field.inputValue(), "Tower");

  reply = { json: { ...m, name: "Tower" } };
  await field.press("Enter");
  await page.getByRole("heading", { name: "Tower", exact: true, level: 2 }).waitFor();
  assert.equal(await row(page, "Name").getByRole("alert").count(), 0);
  assert.deepEqual(sent, [{ name: "Tower" }, { name: "Tower" }]);

  // Escape puts the name back, and an unchanged name sends nothing.
  await field.fill("Other");
  await field.press("Escape");
  await page.waitForFunction((k) => document.querySelector(`[data-key="${k}"]`).value === "Tower", "set-name-" + m.id);
  await field.press("Enter");
  assert.equal(sent.length, 2);

  // Empty asks for the name from the host's setup.
  reply = { json: m };
  await field.fill("");
  await row(page, "Name").getByRole("button", { name: "Save" }).click();
  await page.getByRole("heading", { name: m.name, exact: true, level: 2 }).waitFor();
  assert.deepEqual(sent[2], { name: "" });
});

test("Settings switches a host's mode, and says when nothing will apply it", async (t) => {
  const { page, state } = await hostPage(t, (state) => {
    state.machines[0].trayLastSeen = null;
    state.machines[0].modeRequested = null;
    state.machines[0].mode = "shared";
  });
  const m = state.machines[0];
  let sent;
  await page.route("**/api/mode", (route) => {
    sent = route.request().postDataJSON();
    return route.fulfill({ status: 202, json: { ...m, modeRequested: { mode: "full", at: state.now, by: "phone" } } });
  });
  await page.goto(fixture + "/#settings");
  const mode = row(page, "Mode");
  await mode.getByText(/Nothing is enforcing modes/).waitFor();
  await mode.getByRole("button", { name: "Full" }).click();
  await mode.getByText(/Full is waiting: nothing is applying requests/).waitFor();
  assert.deepEqual(sent, { mode: "full" });
});

test("a redraw keeps the Settings name field's undo and a composition going", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  await page.goto(fixture + "/#settings");
  const field = page.locator(`[data-key="set-name-${m.id}"]`);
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
  await cdp.send("Input.insertText", { text: "\u4f60" });
  assert.equal(await field.inputValue(), "A\u4f60");
});

test("Save on an untouched name doesn't undo another device's rename", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  let posts = 0;
  await page.route("**/api/machine/name", (route) => {
    posts++;
    return route.fulfill({ json: m });
  });
  await page.goto(fixture + "/#settings");
  await row(page, "Name").getByRole("button", { name: "Save" }).hover();
  // Redraws wait while the pointer is down, so the field still shows the old name at the click.
  await page.mouse.down();
  await event(page, "machine", { ...m, name: "Elsewhere" });
  await page.mouse.up();
  await page.getByRole("heading", { name: "Elsewhere", exact: true, level: 2 }).waitFor();
  assert.equal(posts, 0);
});

test("a rename whose reply is lost clears its error once the name arrives", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  await page.route("**/api/machine/name", (route) => route.abort());
  await page.goto(fixture + "/#settings");
  const field = page.locator(`[data-key="set-name-${m.id}"]`);
  await field.fill("Tower");
  await field.press("Enter");
  await row(page, "Name").getByRole("alert").waitFor();
  await event(page, "machine", { ...m, name: "Tower" });
  await row(page, "Name").getByRole("alert").waitFor({ state: "detached" });
});

test("Settings says the mode in force while another is pending, and when a host doesn't answer", async (t) => {
  const { page, state } = await hostPage(t);
  const m = state.machines[0];
  await page.goto(fixture + "/#settings");
  await page.getByRole("heading", { name: "This browser", exact: true }).waitFor();
  await event(page, "machine", { ...m, mode: "full", reachable: false, modeRequested: { mode: "shared", at: state.now, by: "phone" } });
  await row(page, "Mode").getByText("now Full", { exact: true }).waitFor();
  await page.locator(".section-head").getByText("Not answering", { exact: true }).waitFor();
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

test("Settings' browser choices take the arrow keys and last through a reload", async (t) => {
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

test("Settings fits a phone's width", async (t) => {
  const { page } = await hostPage(t, (state) => {
    state.machines[0].name = "W".repeat(40);
  });
  await page.setViewportSize({ width: 360, height: 740 });
  await page.goto(fixture + "/#settings");
  await page.getByRole("heading", { name: "This browser", exact: true }).waitFor();
  assert.equal(await page.locator(".content").evaluate((el) => el.scrollWidth <= el.clientWidth), true);
  const edge = await page.locator(".group").evaluateAll((gs) => gs.every((g) => g.scrollWidth <= g.clientWidth));
  assert.equal(edge, true);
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
