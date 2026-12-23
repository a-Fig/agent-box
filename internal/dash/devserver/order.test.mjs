// The fleet's tier list on Connections (#539): in box app, with the test's own answers standing in
// for box, and on the fleet controller's page, against the devserver. Run as controller.test.mjs
// says: the devserver afresh with -scenario controller -still. DASH_HOST_URL is another devserver,
// with -scenario cloud -still, for a PC's own dashboard. SHOTS=<dir> also writes pictures.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import path from "node:path";
import { after, before, test } from "node:test";
import { numbers, place, step, tiersOf } from "../static/assets/order.js";

const { chromium } = createRequire(import.meta.url)("playwright-core");
const fixture = process.env.DASH_FIXTURE_URL || "http://127.0.0.1:7767";
const hostPage = process.env.DASH_HOST_URL; // without it, the tests of a PC's own dashboard are skipped
const shots = process.env.SHOTS;
let browser;

before(async () => {
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
});
after(() => browser?.close());

test("the list's steps: tiers, places and the numbers kept", () => {
  const tiers = tiersOf([{ id: "a", priority: 5 }, { id: "b", priority: -2 }, { id: "c", priority: 5 }, { id: "d", priority: 0 }]);
  assert.deepEqual(tiers, [["a", "c"], ["d"], ["b"]]);
  assert.deepEqual(numbers(tiers, new Set()), { a: 3, c: 3, d: 2, b: 1 });
  // A PC nobody has placed is 0, so it stays ahead of every cloud host.
  assert.deepEqual(numbers(tiers, new Set(["b"])), { a: 1, c: 1, d: 0, b: -1 });
  assert.deepEqual(numbers([["b"]], new Set(["b"])), { b: -1 });
  assert.deepEqual(numbers([["b"], ["a"]], new Set(["b"])), { b: -1, a: -2 });
  assert.deepEqual(place(tiers, "b", { tier: 0 }), [["a", "c", "b"], ["d"]]);
  assert.deepEqual(place(tiers, "c", { gap: 3 }), [["a"], ["d"], ["b"], ["c"]]);
  assert.deepEqual(place(tiers, "b", { gap: 0 }), [["b"], ["a", "c"], ["d"]]);
  assert.deepEqual(place(tiers, "d", { gap: 1 }), tiers, "a gap beside a tier of one changes nothing");
  assert.deepEqual(step(tiers, "a", 1), { gap: 1 });
  assert.deepEqual(step(tiers, "a", -1), { gap: 0 });
  assert.deepEqual(step(tiers, "d", -1), { tier: 0 });
  assert.equal(step(tiers, "b", 1), null);
  assert.deepEqual(step(tiers, "new", -1), { gap: 3 });
});

const kinds = [
  { id: "pc", label: "PC", about: "A Windows PC that runs boxes in WSL, through Incus.", setup: "Set the PC up with provision/ (docs/DESIGN.md).", removable: true, options: [{ flag: "priority", label: "Priority", type: "number", about: "Higher goes first." }, { flag: "role", label: "Role", type: "choice", about: "When it runs.", choices: [["always-on", "Always on"], ["overflow", "Overflow"]] }] },
  { id: "modal", label: "Modal", about: "Cloud runs on Modal, paid per second.", setup: "box setup modal", removable: true, options: [{ flag: "cap", label: "Monthly cap, USD", type: "number", about: "Runs stop here." }] },
  { id: "cloudflare", label: "Fleet controller", about: "A free Cloudflare Worker that keeps each host's last state.", setup: "box setup cloudflare", once: true, slot: "manager" },
];
const host = (id, name, kind, line, priority) => ({ id, name, kind, state: "ok", line, where: kind === "modal" ? "https://runner.example.modal.run" : name + "/agents", values: { priority: String(priority), role: "always-on" } });
const connections = [
  host("main-pc", "pc", "pc", "Shared · room for 2 medium", 0),
  host("lab", "lab", "pc", "Full · room for 4 medium", 0),
  host("modal", "modal", "modal", "Ready · $3.16 of $25.00 this month", -2),
  { name: "controller", kind: "cloudflare", state: "ok", line: "On Cloudflare · 2,412 of 100,000 requests today", where: "https://controller.example.workers.dev" },
];
const saved = { hosts: { "main-pc": 2, lab: 2, modal: 1 }, by: "owner", at: "2026-12-10T09:00:00Z" };

async function open(t, answer, viewport = { width: 1100, height: 1000 }, at = fixture) {
  const page = await browser.newPage({ viewport, deviceScaleFactor: 2 });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  t.after(async () => {
    await page.close();
    assert.deepEqual(errors, []);
  });
  if (answer) {
    await page.exposeFunction("fixtureAnswer", (op, arg) => answer(op, JSON.parse(arg)));
    await page.addInitScript(() => {
      window.boxConnections = (op, arg) => window.fixtureAnswer(op, arg);
    });
  }
  await page.goto(at + "/#connections");
  await page.getByRole("heading", { name: "Connected" }).waitFor();
  return page;
}

// app answers as box does: the list with order, and what the page saves, which save(hosts) can refuse.
// off is the hosts turned off, as box has them from the controller.
function app(order, save = () => {}, off) {
  const puts = [];
  const answer = async (op, arg) => {
    if (op === "agents") return { agents: [], manual: "" };
    if (op === "list") return { kinds, connections, config: "C:\\Users\\you\\AppData\\Roaming\\agent-box", order, off };
    if (op === "off") {
      puts.push(arg);
      await save(arg);
      const { [arg.id]: was, ...rest } = off || {};
      const now = { by: "owner", at: new Date().toISOString() };
      off = arg.off ? { ...rest, [arg.id]: now } : rest;
      return { off: arg.off, ...now };
    }
    if (op !== "order") throw new Error("unexpected op " + op);
    puts.push(arg.hosts);
    await save(arg.hosts);
    return (order = { hosts: arg.hosts, by: "owner", at: "2026-12-10T10:00:00Z" });
  };
  return { answer, puts };
}

// What the page shows: each tier's names, top first.
const shown = (page) => page.locator(".tier[data-tier]").evaluateAll((tiers) => tiers.map((t) => [...t.querySelectorAll(".row-title")].map((n) => [...n.childNodes].find((c) => c.nodeType === 3).data)));
const until = async (page, want) => {
  for (let i = 0; i < 50; i++) {
    if (JSON.stringify(await shown(page)) === JSON.stringify(want)) return;
    await page.waitForTimeout(50);
  }
  assert.deepEqual(await shown(page), want);
};
const grip = (page, name) => page.locator(".tier .row", { hasText: name }).first().locator(".tier-grip");
const shot = async (page, name) => shots && (await page.screenshot({ path: path.join(shots, name + ".png"), fullPage: true }));

// drag holds a host over a place, and lets go unless told to hold.
async function drag(page, name, target, { hold = false } = {}) {
  await grip(page, name).hover();
  await page.mouse.down();
  const from = await grip(page, name).boundingBox();
  await page.mouse.move(from.x + 20, from.y + 20, { steps: 3 });
  await page.locator(".tiers.dragging").waitFor();
  const to = await page.locator(target).boundingBox();
  await page.mouse.move(to.x + to.width / 2, to.y + to.height / 2, { steps: 6 });
  await page.waitForTimeout(50);
  await page.mouse.move(to.x + to.width / 2 + 1, to.y + to.height / 2); // Chromium drops some moves in a drag
  await page.locator(target + ".drop-here").waitFor();
  if (!hold) await page.mouse.up();
}

test("box app: a host is dragged into a tier, and between two for one of its own", async (t) => {
  const { answer, puts } = app(saved);
  const page = await open(t, answer);
  await until(page, [["pc", "lab"], ["modal"]]);
  await shot(page, "app");
  await drag(page, "lab", '.tier-gap[data-gap="1"]', { hold: true });
  await shot(page, "dragging");
  await page.mouse.up();
  await until(page, [["pc"], ["lab"], ["modal"]]);
  await drag(page, "pc", '.tier[data-tier="2"]');
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.deepEqual(puts, [{ "main-pc": 1, lab: 0, modal: -1 }, { lab: 0, "main-pc": 0, modal: -1 }]);
  // The controller isn't a host: it stays under the tiers.
  await page.locator(".row", { hasText: "2,412 of 100,000" }).waitFor();
  assert.equal(await page.locator(".tiers").getByText("2,412 of 100,000").count(), 0);
});

test("box app: dropping a host where it was saves nothing", async (t) => {
  const { answer, puts } = app(saved);
  const page = await open(t, answer);
  await drag(page, "modal", '.tier-gap[data-gap="1"]');
  await page.waitForTimeout(200);
  assert.deepEqual(puts, []);
  assert.equal(await page.locator(".tiers.dragging, .drop-here").count(), 0);
});

test("box app: the arrows do it from a keyboard, without waiting for each save", async (t) => {
  let release;
  const first = new Promise((r) => (release = r));
  let n = 0;
  const { answer, puts } = app(saved, () => (n++ ? null : first));
  const page = await open(t, answer);
  const up = page.locator('[data-key="tier-up-modal"]');
  await up.focus();
  await page.keyboard.press("Enter"); // joins tier 1
  await until(page, [["pc", "lab", "modal"]]);
  await page.keyboard.press("Enter"); // then gets its own, before it, while the first is being saved
  await until(page, [["modal"], ["pc", "lab"]]);
  release();
  await page.waitForTimeout(200);
  await until(page, [["modal"], ["pc", "lab"]]);
  assert.deepEqual(puts, [{ "main-pc": -1, lab: -1, modal: -1 }, { modal: -1, "main-pc": -2, lab: -2 }]);
  assert.equal(await up.getAttribute("aria-disabled"), "true");
  assert.equal(await page.evaluate(() => document.activeElement.dataset.key), "tier-up-modal", "the focus stays at the end of the list");
  assert.equal(await page.locator('[data-key="tier-down-modal"]').getAttribute("aria-label"), "modal: Join tier 2");
});

test("box app: an order saved while the list is being read stays", async (t) => {
  const { answer, puts } = app(saved);
  let release;
  let lists = 0;
  const page = await open(t, async (op, arg) => {
    const got = await answer(op, arg);
    if (op === "list" && lists++) await new Promise((r) => (release = r));
    return got;
  });
  await until(page, [["pc", "lab"], ["modal"]]);
  await page.locator('[data-key="conn-refresh"]').click();
  await page.locator('[data-key="tier-down-lab"]').click();
  await until(page, [["pc"], ["lab"], ["modal"]]);
  release();
  await page.getByRole("button", { name: "Check again" }).waitFor();
  await until(page, [["pc"], ["lab"], ["modal"]]);
  assert.equal(puts.length, 1);
});

test("box app: a list that arrives while a form is typed in keeps the focus and the caret", async (t) => {
  const { answer } = app(saved);
  let release;
  let lists = 0;
  const page = await open(t, async (op, arg) => {
    if (op === "list" && lists++) await new Promise((r) => (release = r));
    return answer(op, arg);
  });
  await until(page, [["pc", "lab"], ["modal"]]);
  // The click draws the list again; wait for that, or it can replace a field as the test takes it.
  await page.locator('[data-key="conn-refresh"]').click();
  await page.getByRole("button", { name: "Checking…" }).waitFor();
  await page.locator(".tier .row", { hasText: "$3.16" }).getByRole("button", { name: "Change" }).click();
  const cap = page.getByLabel("Monthly cap, USD");
  await cap.focus();
  await page.keyboard.type("10");
  await page.keyboard.press("ArrowLeft");
  release();
  await page.getByRole("button", { name: "Check again" }).waitFor();
  await page.keyboard.type("5");
  assert.equal(await cap.inputValue(), "150");
  // A value selected before the redraw is still replaced by what is typed after it.
  await page.locator('[data-key="conn-refresh"]').click();
  await page.getByRole("button", { name: "Checking…" }).waitFor();
  await cap.selectText();
  release();
  await page.getByRole("button", { name: "Check again" }).waitFor();
  await page.keyboard.type("40");
  assert.equal(await cap.inputValue(), "40");
});

test("box app: an order that isn't saved goes back, and says why", async (t) => {
  const { answer } = app(saved, () => {
    throw new Error("the controller didn't answer");
  });
  const page = await open(t, answer);
  await page.locator('[data-key="tier-up-modal"]').click();
  await page.getByRole("alert").filter({ hasText: "The order wasn't saved: " }).waitFor();
  await until(page, [["pc", "lab"], ["modal"]]);
});

test("box app: with no order saved, hosts show by their own priority, and clearing goes back to that", async (t) => {
  const { answer, puts } = app({ hosts: {} });
  const page = await open(t, answer);
  await page.getByText("No order is saved yet").waitFor();
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.equal(await page.locator('[data-key="order-clear"]').count(), 0);
  await page.locator('[data-key="tier-down-main-pc"]').click();
  await until(page, [["lab"], ["pc"], ["modal"]]);
  await page.locator('[data-key="order-clear"]').click();
  await page.getByRole("button", { name: "Clear", exact: true }).click();
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.deepEqual(puts.at(-1), {});
});

test("box app: an order that can't be changed here says why and has no handles; a Change form has no priority where it can", async (t) => {
  const { answer } = app({ ...saved, why: "The order and On/Off can't be changed here: this laptop has no host token." });
  const page = await open(t, answer);
  await page.getByText("this laptop has no host token").waitFor();
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.equal(await page.locator(".tier-grip, .tier-move, .tier-gap").count(), 0);
  const change = (p) => p.locator(".tier .row", { hasText: "Shared" }).getByRole("button", { name: "Change" });
  await change(page).click();
  await page.getByText("Priority", { exact: true }).waitFor();
  const other = await open(t, app(saved).answer);
  await change(other).click();
  await other.getByText("Role", { exact: true }).waitFor();
  assert.equal(await other.getByText("Priority", { exact: true }).count(), 0);
});

test("box app: a listed host this laptop doesn't have can be taken out", async (t) => {
  const { answer, puts } = app({ hosts: { ...saved.hosts, attic: 9 } });
  const page = await open(t, answer);
  await until(page, [["attic"], ["pc", "lab"], ["modal"]]);
  await page.locator('[data-key="order-out-attic"]').click();
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.deepEqual(puts, [saved.hosts]);
});

test("box app: without a list from the controller, Connected is the flat list", async (t) => {
  const page = await open(t, app(undefined).answer);
  await page.locator(".row", { hasText: "2,412 of 100,000" }).waitFor();
  assert.equal(await page.locator(".tiers").count(), 0);
});

const offAt = "2026-12-10T09:30:00Z";
const turn = (page, id, to) => page.locator(`[data-key="host-${to}-${id}"]`).click();
const isOff = async (page, id) => (await page.locator(`[data-key="host-off-${id}"]`).getAttribute("aria-pressed")) === "true";
const offNow = async (page, id, want) => {
  for (let i = 0; i < 50 && (await isOff(page, id)) !== want; i++) await page.waitForTimeout(50);
  assert.equal(await isOff(page, id), want);
};

test("box app: a host is turned off and on, and says who turned it off", async (t) => {
  const { answer, puts } = app(saved, undefined, { modal: { by: "owner", at: offAt } });
  const page = await open(t, answer);
  await until(page, [["pc", "lab"], ["modal"]]);
  assert.equal(await isOff(page, "modal"), true);
  assert.equal(await isOff(page, "lab"), false);
  await page.locator(".tier .row", { hasText: "$3.16" }).getByText(/^Turned off .* by owner\. No laptop's box starts a run here\.$/).waitFor();
  await shot(page, "app-off");
  await turn(page, "lab", "off");
  await offNow(page, "lab", true);
  assert.equal(await page.evaluate(() => document.activeElement.dataset.key), "host-off-lab", "the focus stays on the switch");
  await turn(page, "modal", "on");
  await offNow(page, "modal", false);
  await turn(page, "modal", "on"); // already on: nothing to save
  assert.deepEqual(puts, [{ id: "lab", off: true }, { id: "modal", off: false }]);
  // The order and On/Off don't undo each other.
  await page.locator('[data-key="tier-up-modal"]').click();
  await until(page, [["pc", "lab", "modal"]]);
  assert.equal(await isOff(page, "lab"), true);
});

test("box app: a change the controller refuses leaves the host as it was, and says why", async (t) => {
  const { answer } = app(saved, () => {
    throw new Error("the controller didn't answer");
  });
  const page = await open(t, answer);
  await turn(page, "lab", "off");
  await page.getByRole("alert").filter({ hasText: "lab wasn't turned off: " }).waitFor();
  assert.equal(await isOff(page, "lab"), false);
});

test("box app: a host that is off shows so where it can't be changed, and one this laptop doesn't have can be turned on", async (t) => {
  const off = { "main-pc": { by: "owner", at: offAt }, attic: {} };
  const locked = await open(t, app({ ...saved, why: "this laptop has no host token." }, undefined, off).answer);
  await locked.locator(".tier .row", { hasText: "Shared" }).getByText("No laptop's box starts a run here").waitFor();
  assert.equal(await locked.locator('[data-key^="host-o"]').count(), 0);
  const { answer, puts } = app(saved, undefined, off);
  const page = await open(t, answer);
  await page.locator(".tier-loose").getByText("attic").waitFor();
  assert.equal(await page.locator('[data-key="order-out-attic"], .tier-loose .tier-grip, .tier-loose .tier-move').count(), 0, "it isn't in the order, and where it belongs isn't known");
  await turn(page, "attic", "on");
  await page.locator(".tier-loose").waitFor({ state: "detached" });
  assert.deepEqual(puts, [{ id: "attic", off: false }]);
});

test("box app: a host that is off still says so while a command runs", async (t) => {
  const { answer } = app(saved, undefined, { modal: { by: "owner", at: offAt } });
  let release;
  const page = await open(t, (op, arg) => (op === "remove" ? new Promise((r) => (release = () => r({ ok: true, log: "" }))) : answer(op, arg)));
  await page.locator('[data-key="conn-remove-lab"]').click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Remove" }).click();
  await page.getByText("Removing…").waitFor();
  assert.equal(await page.locator(".host-off").count(), 1);
  release();
});

test("the controller's page: a host turned off stays off over an older poll and a reload", async (t) => {
  const page = await open(t, null);
  const old = await (await page.request.get(fixture + "/api/state")).json();
  await page.route("**/api/state", (r) => r.fulfill({ json: old }));
  await turn(page, "studio", "off");
  await offNow(page, "studio", true);
  await shot(page, "worker-off");
  await page.waitForResponse("**/api/state", { timeout: 15000 });
  await page.waitForTimeout(300);
  assert.equal(await isOff(page, "studio"), true);
  await page.unroute("**/api/state");
  await page.reload();
  await page.getByRole("heading", { name: "Connected" }).waitFor();
  await offNow(page, "studio", true);
  await turn(page, "studio", "on");
  await offNow(page, "studio", false);
  assert.equal(await page.locator(".host-off").count(), 0);
});

test("a PC's own dashboard: the order and On/Off are changed there, and other tabs follow", { skip: !hostPage }, async (t) => {
  const page = await open(t, null, undefined, hostPage);
  const other = await open(t, null, undefined, hostPage);
  await page.getByText("Tier order and host On/Off switches apply across every laptop.").waitFor();
  assert.equal(await isOff(page, "modal-gpu"), true);
  await shot(page, "host");
  await turn(page, "modal", "off");
  await offNow(page, "modal", true);
  await offNow(other, "modal", true);
  const before = await shown(other);
  await page.locator('[data-key="tier-up-modal"]').click();
  await page.waitForTimeout(300);
  assert.notDeepEqual(await shown(page), before);
  assert.deepEqual(await shown(other), await shown(page));
  await turn(page, "modal", "on");
  await offNow(other, "modal", false);

  // Two quick moves: the first one's event doesn't undo the second here, and the other tab gets
  // both, though the controller's times are whole seconds.
  let release;
  const held = new Promise((r) => (release = r));
  let n = 0;
  await page.route("**/api/fleet/priorities", async (route) => {
    const res = await route.fetch(); // the server has saved it, and sends its event
    if (!n++) await held;
    await route.fulfill({ response: res });
  });
  const one = [["Gaming PC", "modal"], ["studio"]];
  const two = [["Gaming PC", "modal", "studio"]];
  await until(page, two);
  await page.locator('[data-key="tier-down-studio"]').click();
  await until(page, one);
  await page.locator('[data-key="tier-up-studio"]').click();
  await until(page, two);
  await until(other, one);
  await page.waitForTimeout(200);
  assert.deepEqual(await shown(page), two);
  release();
  await until(other, two);
  await until(page, two);

  // A save that fails while another tab's lands shows that one's order, not the one before both.
  await page.unroute("**/api/fleet/priorities");
  let fail;
  const failing = new Promise((r) => (fail = r));
  await page.route("**/api/fleet/priorities", async (route) => {
    await failing;
    await route.fulfill({ status: 502, json: { error: "The fleet controller didn't take the change, so nothing changed. Try again.", code: "controller" } });
  });
  await page.locator('[data-key="tier-up-modal"]').click();
  await until(page, [["modal"], ["Gaming PC", "studio"]]);
  await other.locator('[data-key="tier-down-studio"]').click();
  await until(other, one);
  await page.waitForTimeout(200);
  fail();
  await page.getByText("The order wasn't saved").waitFor();
  await until(page, one);
  await page.setViewportSize({ width: 375, height: 800 });
  await page.waitForTimeout(100);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "the page scrolls sideways");
  await shot(page, "host-phone");
});

test("the controller's page: an unplaced host is put in the order, dragged, and fits a phone", async (t) => {
  const page = await open(t, null);
  const loose = page.locator(".tier-loose");
  await loose.getByText("Studio PC").waitFor();
  await shot(page, "worker");
  await page.locator('[data-key="tier-up-studio"]').click();
  await loose.waitFor({ state: "detached" });
  assert.equal((await shown(page)).length, 3);
  await drag(page, "Studio PC", '.tier[data-tier="1"]');
  await page.waitForTimeout(300);
  await page.reload();
  await page.getByRole("heading", { name: "Connected" }).waitFor();
  await page.waitForTimeout(300);
  const tiers = await shown(page);
  assert.equal(tiers.length, 2, JSON.stringify(tiers));
  assert.ok(tiers[0].includes("Studio PC"), JSON.stringify(tiers));
  await page.setViewportSize({ width: 375, height: 800 });
  await page.waitForTimeout(100);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "the page scrolls sideways");
  await shot(page, "phone");
});

test("the controller's page: a poll answered before a save doesn't undo it", async (t) => {
  const page = await open(t, null);
  const before = await shown(page);
  const old = await (await page.request.get(fixture + "/api/state")).json();
  await page.route("**/api/state", (r) => r.fulfill({ json: old }));
  await page.locator('[data-key="tier-up-lab-server"]').click();
  await page.waitForTimeout(300);
  const after = await shown(page);
  assert.notDeepEqual(after, before);
  await page.waitForResponse("**/api/state", { timeout: 15000 });
  await page.waitForTimeout(300);
  assert.deepEqual(await shown(page), after);
});
