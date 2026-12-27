// The cloud host's page and its rows in the sidebar's Fleet (#280). Run as host.test.mjs says:
// the devserver with -scenario headless -still; each test puts its own cloud hosts in the state.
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

const budget = (spentUSD, capUSD, more = {}) => ({ month: "2026-11", spentUSD, runningUSD: 0, capUSD, creditUSD: 0, warnAt: 0.75, ...more });
const host = (name, more = {}) => ({ name, kind: "modal", mode: "function", paused: false, running: 1, maxConcurrent: 4, budget: budget(3, 25), reportedAt: "2026-11-24T17:29:00Z", reportedBy: "laptop", ...more });

async function cloudPage(t, cloud, hash, arrange = () => {}, app = null) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  state.cloud = cloud;
  state.now = "2026-11-24T17:30:00Z";
  state.controller = { day: "2026-11-24", requests: 2412, limit: 100000 };
  arrange(state);
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      constructor() {
        super();
        window.fixtureEvents = this;
      }
      close() {}
    };
  });
  // box app's window binds window.boxConnections; app answers its calls here, as box would.
  if (app) {
    await page.exposeFunction("fixtureConnections", app);
    await page.addInitScript(() => {
      // A box from before op hosts: loading.test.mjs has one that knows it.
      window.boxConnections = (op, arg) => (op === "hosts" ? Promise.reject(new Error('unknown op "hosts"')) : window.fixtureConnections(op, arg));
    });
  }
  await page.goto(fixture + "/" + hash);
  return { page, state };
}

function event(page, type, payload) {
  return page.evaluate(async ({ type, payload }) => {
    window.fixtureEvents.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(payload) }));
    await new Promise(requestAnimationFrame);
  }, { type, payload });
}

const sideRow = (page, name) => page.locator(`[data-key="host-cloud-${name}"]`);

test("the sidebar's Fleet shows each cloud host's state and spend", async (t) => {
  const { page } = await cloudPage(t, [host("ok"), host("warm", { budget: budget(19.5, 25) }), host("capped", { budget: budget(25, 25) }), host("held", { paused: true })], "#overview");
  const cases = [
    ["ok", "dot-on", "Ready · ~$3 of $25"],
    ["warm", "dot-warn", "Near cap · ~$19.50 of $25"],
    ["capped", "dot-bad", "Cap reached · ~$25 of $25"],
    ["held", "dot-off", "Paused · ~$3 of $25"],
  ];
  for (const [name, dot, line] of cases) {
    const row = sideRow(page, name);
    await row.waitFor();
    assert.equal(await row.getAttribute("href"), "#fleet/cloud/" + name);
    assert.equal((await row.locator(".side-host-line").textContent()).trim(), line);
    assert.equal(await row.locator(".dot").getAttribute("class"), "dot " + dot);
  }
});

test("the estimated spend says so on hover, in the sidebar and on the host's page", async (t) => {
  const { page } = await cloudPage(t, [host("modal")], "#fleet/cloud/modal");
  const tip = page.locator(".tip");
  const says = "box's estimate, from the provider's list prices. The real bill can differ.";
  await sideRow(page, "modal").getByText("~$3", { exact: true }).hover();
  assert.equal(await tip.textContent(), says);
  // The rest of the row keeps the host's own hint.
  await sideRow(page, "modal").locator(".side-host-name").hover();
  assert.match(await tip.textContent(), /Takes cloud jobs/);
  await page.locator(".cloud-spend .meter-label strong .hint").hover();
  assert.equal(await tip.textContent(), says);
});

test("the spend meter warns at warnAt and turns red at the cap", async (t) => {
  const { page, state } = await cloudPage(t, [host("modal", { running: 2, budget: budget(3.12, 25, { runningUSD: 0.04, creditUSD: 30 }) })], "#fleet/cloud/modal");
  await page.getByRole("heading", { name: "modal", exact: true }).waitFor();
  const spend = page.getByRole("meter", { name: "Spend this month" });
  assert.equal(await spend.getAttribute("class"), "bar");
  await page.getByText("~$3.16 of $25.00", { exact: true }).waitFor();
  await page.getByText("~$0.04 of it is jobs still running · $30.00 of free credit covers it so far", { exact: true }).waitFor();
  await page.getByText("2 of 4", { exact: true }).waitFor();
  await page.getByText("Controller: 2,412 of 100,000 requests today", { exact: true }).waitFor();
  assert.equal(await page.title(), "modal · agent-box");

  const c = state.cloud[0];
  c.budget = budget(18.75, 25);
  await event(page, "cloud", { cloud: [c], cloudPaused: false });
  assert.equal(await spend.getAttribute("class"), "bar hot");
  c.budget = budget(25.4, 25);
  await event(page, "cloud", { cloud: [c], cloudPaused: false });
  assert.equal(await spend.getAttribute("class"), "bar full");
  await page.locator(".badge-bad").getByText("Cap reached").waitFor();
  // An event without the controller takes its requests away.
  assert.equal(await page.getByText("requests today", { exact: false }).count(), 0);
});

test("Pause and Resume post the page's cloud pause and show it", async (t) => {
  const { page, state } = await cloudPage(t, [host("modal")], "#fleet/cloud/modal");
  const posts = [];
  await page.route("**/api/cloud/pause", async (route) => {
    const body = route.request().postDataJSON();
    posts.push(body.paused);
    assert.equal(route.request().headers()["x-agent-box"], "1");
    await route.fulfill({ json: { cloud: state.cloud, cloudPaused: body.paused, controller: state.controller } });
  });
  await page.getByRole("button", { name: "Pause cloud launches" }).click();
  await page.getByRole("button", { name: "Resume cloud launches" }).waitFor();
  await page.getByText("Cloud launches are paused from this page.").waitFor();
  assert.equal((await sideRow(page, "modal").locator(".side-host-line").textContent()).trim(), "Paused · ~$3 of $25");
  await page.getByRole("button", { name: "Resume cloud launches" }).click();
  await page.getByRole("button", { name: "Pause cloud launches" }).waitFor();
  assert.deepEqual(posts, [true, false]);
  assert.equal(await page.locator(".banner").count(), 0);
});

test("a failed pause says why and keeps the button", async (t) => {
  const { page } = await cloudPage(t, [host("modal")], "#fleet/cloud/modal");
  await page.route("**/api/cloud/pause", (route) => route.fulfill({ status: 502, json: { error: "boxd is restarting", code: "incus" } }));
  await page.getByRole("button", { name: "Pause cloud launches" }).click();
  await page.getByRole("alert").getByText("boxd is restarting").waitFor();
  await page.getByRole("button", { name: "Pause cloud launches" }).waitFor();
});

test("a cloud host nobody reported has a page that says so", async (t) => {
  const { page } = await cloudPage(t, [], "#fleet/cloud/ghost");
  await page.getByText("No such cloud host", { exact: true }).waitFor();
  assert.equal(await page.locator('[data-key^="host-cloud-"]').count(), 0);
});

test("in a narrow window the name keeps its line, with the buttons under it", async (t) => {
  const { page } = await cloudPage(t, [host("modal-gpu", { running: 2, paused: true })], "#fleet/cloud/modal-gpu", () => {}, () => ({ ok: true }));
  await page.getByRole("heading", { name: "modal-gpu", exact: true }).waitFor();
  for (const width of [360, 390, 768]) {
    await page.setViewportSize({ width, height: 844 });
    // Found and measured in one step in the page. A locator does it in two, and the redraw that
    // crossing 767px brings can replace the elements in between.
    const [name, pause] = await page.evaluate(() => [".cloud-head h2", '[data-key="cloud-pause"]'].map((s) => document.querySelector(s).getBoundingClientRect().toJSON()));
    assert.ok(name.height > 0 && name.height < 40, "the name is hidden or wraps: " + name.height);
    assert.ok(pause.y > name.y + name.height, "the button is beside the name");
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "the page scrolls sideways");
  }
});

test("in a browser tab the runner's buttons are left out and the page says where they are", async (t) => {
  const { page } = await cloudPage(t, [host("modal", { running: 2, paused: true })], "#fleet/cloud/modal");
  await page.getByRole("heading", { name: "modal", exact: true }).waitFor();
  await page.getByText("box cloud stop --host modal ends running jobs and pauses the runner", { exact: true }).waitFor();
  assert.equal(await page.getByRole("button", { name: "Stop jobs" }).count(), 0);
  assert.equal(await page.getByRole("button", { name: "Resume runner" }).count(), 0);
});

test("in box app, Stop jobs asks first, then runs box cloud stop on the laptop", async (t) => {
  const calls = [];
  let answer = { ok: true, log: "paused modal and stopped 2 jobs" };
  const { page } = await cloudPage(t, [host("modal", { running: 2 })], "#fleet/cloud/modal", () => {}, (op, arg) => {
    calls.push([op, JSON.parse(arg)]);
    return answer;
  });
  await page.getByRole("button", { name: "Stop jobs" }).click();
  const dialog = page.getByRole("alertdialog");
  await dialog.getByText("Stop jobs on modal?").waitFor();
  await dialog.getByRole("button", { name: "Keep it" }).click();
  assert.deepEqual(calls, []);

  await page.getByRole("button", { name: "Stop jobs" }).click();
  await dialog.getByRole("button", { name: "Stop jobs" }).click();
  await page.getByText("paused modal and stopped 2 jobs").waitFor();
  assert.deepEqual(calls, [["stop", { name: "modal" }]]);

  answer = { ok: false, error: "multiple cloud hosts configured", log: "" };
  await page.getByRole("button", { name: "Stop jobs" }).click();
  await dialog.getByRole("button", { name: "Stop jobs" }).click();
  await page.getByRole("alert").getByText("multiple cloud hosts configured").waitFor();
});

test("in box app, a runner paused on itself offers Resume runner, and no Stop with nothing running", async (t) => {
  const calls = [];
  const { page } = await cloudPage(t, [host("modal", { running: 0, paused: true })], "#fleet/cloud/modal", () => {}, (op, arg) => {
    calls.push([op, JSON.parse(arg)]);
    return { ok: true, log: "resumed modal" };
  });
  await page.getByRole("button", { name: "Resume runner" }).click();
  await page.getByText("resumed modal").waitFor();
  assert.deepEqual(calls, [["resume", { name: "modal" }]]);
  assert.equal(await page.getByRole("button", { name: "Stop jobs" }).count(), 0);
});

test("in box app, a stop says it is stopping until box answers, and a failed resume says why", async (t) => {
  let release;
  const pending = new Promise((ok) => (release = ok));
  const { page } = await cloudPage(t, [host("modal", { running: 1, paused: true })], "#fleet/cloud/modal", () => {}, async (op) => {
    if (op === "stop") {
      await pending;
      return { ok: true, log: "paused modal and stopped 1 job" };
    }
    return { ok: false, error: "the runner didn't answer", log: "" };
  });
  await page.getByRole("button", { name: "Stop jobs" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Stop jobs" }).click();
  await page.getByRole("button", { name: "Stopping…" }).waitFor();
  release();
  await page.getByText("paused modal and stopped 1 job").waitFor();
  await page.getByRole("button", { name: "Resume runner" }).click();
  await page.getByRole("alert").getByText("the runner didn't answer").waitFor();
});

// Limits (#564).
const daytona = (more = {}) => host("Day Tona", { id: "tona", kind: "daytona", mode: "sandbox", running: 0, maxTimeoutSec: 3600, keepSec: 300, ...more });
const managed = (more = {}) => (state) => Object.assign(state, { priorities: { hosts: {} }, hostLimits: {} }, more);

test("a cloud host's page changes its limits from a browser tab, and says when the runner has them", async (t) => {
  const { page, state } = await cloudPage(t, [daytona()], "#fleet/cloud/Day%20Tona", managed());
  const sent = [];
  await page.route("**/api/hosts/*/limits", async (route) => {
    sent.push([new URL(route.request().url()).pathname, route.request().postDataJSON()]);
    await route.fulfill({ json: { ...sent.at(-1)[1], by: "owner@example.com", at: "2026-11-24T17:30:00Z" } });
  });
  const cap = page.getByLabel("Monthly cap (USD)");
  const save = page.getByRole("button", { name: "Save", exact: true });
  assert.equal(await cap.inputValue(), "25");
  assert.equal(await page.getByLabel("Longest run (minutes)").inputValue(), "60");
  assert.equal(await page.getByLabel("Kept after a job (minutes)").inputValue(), "5");
  assert.equal(await save.count(), 0);

  await cap.fill("-4");
  await save.click();
  await page.getByRole("alert").getByText("Monthly cap must be a number from 0 to 1,000,000 dollars.").waitFor();
  assert.deepEqual(sent, []);
  await page.getByRole("button", { name: "Discard" }).click();
  await save.waitFor({ state: "hidden" });
  assert.equal(await page.evaluate(() => document.activeElement.dataset.key), "limits");
  assert.equal(await cap.inputValue(), "25");
  assert.equal(await page.getByRole("alert").count(), 0);
  assert.equal(await save.count(), 0);

  // An error goes once what it was about is typed over.
  await cap.fill("-4");
  await save.click();
  await page.getByRole("alert").waitFor();
  await cap.fill("25");
  assert.equal(await page.getByRole("alert").count(), 0);
  assert.equal(await save.count(), 0);

  // What is typed outlives an event's redraw, and only what changed is sent.
  await cap.fill("40");
  await page.getByLabel("Longest run (minutes)").fill("1.5");
  await event(page, "cloud", { cloud: state.cloud, cloudPaused: false, controller: state.controller });
  assert.equal(await cap.inputValue(), "40");
  await save.click();
  await page.getByText("The runner still has $25.00 a month, runs up to 60 min.", { exact: false }).waitFor();
  assert.deepEqual(sent, [["/api/hosts/tona/limits", { capUSD: 40, maxTimeoutSec: 90 }]]);
  assert.equal(await cap.inputValue(), "40");
  assert.equal(await save.count(), 0);

  // box gave them to the runner: no longer waiting. One it refuses says why.
  const has = daytona({ budget: budget(3, 40), maxTimeoutSec: 90, reportedAt: "2026-11-24T17:31:00Z" });
  await event(page, "cloud", { cloud: [has], cloudPaused: false, controller: state.controller });
  await page.getByText("by owner@example.com").waitFor();
  assert.equal(await page.getByText("The runner still has").count(), 0);
  await event(page, "cloud", { cloud: [{ ...has, maxTimeoutSec: 3600, limitsError: "too short" }], cloudPaused: false, controller: state.controller });
  await page.getByRole("alert").getByText("too short", { exact: false }).waitFor();
});

test("a cloud host's queue wait is saved with the controller, which no runner has to take", async (t) => {
  const { page } = await cloudPage(t, [daytona()], "#fleet/cloud/Day%20Tona", managed({ hostLimits: { tona: { queueWaitSec: 120 } } }));
  let sent;
  await page.route("**/api/hosts/*/limits", async (route) => {
    sent = route.request().postDataJSON();
    await route.fulfill({ json: { ...sent, by: "owner@example.com", at: "2026-11-24T17:30:00Z" } });
  });
  const wait = page.getByLabel("Queue wait (minutes)");
  assert.equal(await wait.inputValue(), "2");
  await wait.fill("5");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText("by owner@example.com").waitFor();
  assert.deepEqual(sent, { queueWaitSec: 300 });
  assert.equal(await wait.inputValue(), "5");
  assert.equal(await page.getByText("The runner still has").count(), 0);
});

test("the month's spend is corrected to a typed total, and later jobs add to it", async (t) => {
  const had = daytona({ budget: budget(3, 25, { runningUSD: 0.5 }), spentAdjust: { month: "2026-10", usd: 9 } });
  const { page, state } = await cloudPage(t, [had], "#fleet/cloud/Day%20Tona", managed());
  const sent = [];
  await page.route("**/api/hosts/*/limits", async (route) => {
    sent.push(route.request().postDataJSON());
    await route.fulfill({ json: { ...sent.at(-1), by: "owner@example.com", at: "2026-11-24T17:30:00Z" } });
  });
  const spent = page.getByLabel("Spent this month (USD)");
  const report = (more) => event(page, "cloud", { cloud: [{ ...had, ...more }], cloudPaused: false, controller: state.controller });
  assert.equal(await spent.inputValue(), "3.50");
  assert.equal(await page.getByText("corrected by hand", { exact: false }).count(), 0);
  await spent.fill("18.2");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText("The runner still has ~$3.50 spent.", { exact: false }).waitFor();
  assert.deepEqual(sent, [{ spentAdjust: { month: "2026-11", usd: 14.7 } }]);
  assert.equal(await spent.inputValue(), "18.20");

  // The runner has it, and a job then costs a dollar.
  await report({ budget: budget(18.7, 25, { runningUSD: 0.5 }), spentAdjust: sent[0].spentAdjust });
  await page.getByText("~$19.20 of $25.00", { exact: true }).waitFor();
  await page.getByText("corrected by hand, box had counted ~$4.50", { exact: false }).waitFor();
  assert.equal(await page.getByText("The runner still has").count(), 0);
  assert.equal(await spent.inputValue(), "19.20");
  // A second correction replaces the first.
  await spent.fill("10");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText("The runner still has ~$19.20 spent.", { exact: false }).waitFor();
  assert.deepEqual(sent[1], { spentAdjust: { month: "2026-11", usd: 5.5 } });
  // Next month it is over.
  await report({ budget: { ...budget(1, 25), month: "2026-12" }, spentAdjust: sent[1].spentAdjust });
  await page.getByText("~$1.00 of $25.00", { exact: true }).waitFor();
  assert.equal(await spent.inputValue(), "1");
  assert.equal(await page.getByText("The runner still has").count(), 0);
  // With only last month's report there is nothing to correct yet.
  await report({ budget: { ...budget(20, 25), month: "2026-10" } });
  await page.getByText("~$20.00 of $25.00", { exact: true }).waitFor();
  assert.equal(await spent.count(), 0);
});

test("a refused save keeps what was typed, and a host that reports no keep has no field for it", async (t) => {
  const { page } = await cloudPage(t, [host("modal", { maxTimeoutSec: 3600 })], "#fleet/cloud/modal", managed());
  await page.route("**/api/hosts/*/limits", (route) => route.fulfill({ status: 502, json: { error: "controller", message: "The controller didn't answer." } }));
  const cap = page.getByLabel("Monthly cap (USD)");
  await cap.fill("30");
  await cap.press("Enter");
  await page.getByRole("alert").getByText("Not saved: The controller didn't answer.").waitFor();
  assert.equal(await cap.inputValue(), "30");
  assert.equal(await page.getByLabel("Kept after a job (minutes)").count(), 0);
  assert.equal(await page.getByLabel("Spent this month (USD)").count(), 0);
});

test("a save shows at once, and is taken back if it fails", async (t) => {
  const { page, state } = await cloudPage(t, [daytona()], "#fleet/cloud/Day%20Tona", managed());
  const asked = [];
  await page.route("**/api/hosts/*/limits", (route) => void asked.push(route));
  const answer = async (reply) => {
    while (!asked.length) await page.waitForTimeout(10);
    await asked.shift().fulfill(reply);
  };
  const cap = page.getByLabel("Monthly cap (USD)");
  const jobs = page.getByLabel("Jobs at once");
  const save = page.getByRole("button", { name: "Save", exact: true });
  await cap.fill("40.5");
  await save.click();
  await page.getByText("Saving…").waitFor();
  assert.equal(await cap.inputValue(), "40.50");
  assert.equal(await save.count(), 0);
  // An event from before the save doesn't bring the old value back.
  await event(page, "cloud", { cloud: state.cloud, cloudPaused: false, controller: state.controller });
  assert.equal(await cap.inputValue(), "40.50");
  // Something typed meanwhile is kept, and can be saved once this save ends.
  await jobs.fill("7");
  assert.equal(await save.isDisabled(), true);
  await answer({ status: 502, json: { error: "controller", message: "No answer." } });
  await page.getByRole("alert").getByText("Not saved: No answer.").waitFor();
  assert.equal(await cap.inputValue(), "40.5");
  assert.equal(await jobs.inputValue(), "7");

  // A page left before the save failed says so where the person is now.
  await save.click();
  await page.getByText("Saving…").waitFor();
  await page.evaluate(() => (location.hash = "#overview"));
  await cap.waitFor({ state: "detached" });
  await answer({ status: 502, json: { error: "controller", message: "No answer." } });
  await page.getByText("Day Tona: Not saved: No answer.").waitFor();
});

test("limits go through box in box app, and with no controller a tab says where they change", async (t) => {
  const calls = [];
  const box = (op, arg) => {
    if (op === "limits" || op === "set") calls.push([op, JSON.parse(arg)]);
    if (op === "limits") return { capUSD: 40, by: "you", at: "2026-11-24T17:30:00Z" };
    return op === "set" ? { ok: true, log: "" } : { connections: [], kinds: [] };
  };
  const change = async (page) => {
    await page.getByLabel("Monthly cap (USD)").fill("40");
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await page.getByText("Saved modal.").waitFor();
  };
  const kept = (await cloudPage(t, [host("modal")], "#fleet/cloud/modal", managed(), box)).page;
  await change(kept);
  await kept.getByText("box gives it the change now, or before it next sends a run there.", { exact: false }).waitFor();
  await change((await cloudPage(t, [host("modal")], "#fleet/cloud/modal", (s) => delete s.priorities, box)).page);
  assert.deepEqual(calls, [["limits", { id: "modal", limits: { capUSD: 40 } }], ["set", { kind: "modal", name: "modal", values: { cap: "40" } }]]);
  const app = await cloudPage(t, [host("modal", { spentAdjust: { month: "", usd: 0 } })], "#fleet/cloud/modal", (s) => delete s.priorities, box);
  await app.page.getByLabel("Spent this month (USD)").fill("7.25");
  await app.page.getByRole("button", { name: "Save", exact: true }).click();
  await app.page.getByText("Saved modal.").waitFor();
  assert.deepEqual(calls.at(-1), ["set", { kind: "modal", name: "modal", values: { spent: "7.25" } }]);
  const { page } = await cloudPage(t, [host("modal")], "#fleet/cloud/modal", (s) => delete s.priorities);
  await page.getByText("With no fleet controller to keep them", { exact: false }).waitFor();
  assert.equal(await page.getByLabel("Monthly cap (USD)").count(), 0);
});

// Where each job runs (#753).
const cloudJob = (id, more = {}) => ({ key: "lantern/" + id + "/2026-11-24T17:20:00Z", id, box: "lantern", machine: "cloud/modal", state: "running", exit: null, startedAt: "2026-11-24T17:20:00Z", endedAt: null, reason: "Run " + id, command: "go test ./...", kind: "go-test", repo: "https://github.com/acme/lantern", branch: "main", commit: "", agent: { client: "codex", session: "brisk-heron", host: "laptop", worktree: "" }, size: "medium", gpu: false, tail: "", ...more });
const withJobs = (...jobs) => (state) => (state.jobs = [...jobs, ...state.jobs]);
const row = (page, j) => page.locator(`[data-key="job-${j.key}"]`);

test("each job and box names its host, and Jobs filters by it", async (t) => {
  const j = cloudJob("20261124-172000-aaaa");
  const { page, state } = await cloudPage(t, [host("modal")], "#jobs", withJobs(j));
  const pc = state.machines[0];
  assert.equal((await row(page, j).locator(".meta-host").textContent()).trim(), "modal");
  assert.match(await row(page, j).locator(".meta-host").getAttribute("data-tip"), /in the cloud/);
  const hosts = async () => new Set((await page.locator(".content a.row .meta-host").allTextContents()).map((s) => s.trim()));
  assert.deepEqual(await hosts(), new Set(["modal", pc.name]));

  const filter = page.getByLabel("Host", { exact: true });
  assert.deepEqual(await filter.locator("option").allTextContents(), ["Host", pc.name, "modal"]);
  await filter.selectOption({ label: "modal" });
  await page.waitForFunction(() => document.querySelectorAll(".content a.row .meta-host").length === 1);
  assert.deepEqual(await hosts(), new Set(["modal"]));

  await page.goto(fixture + "/#boxes");
  const box = state.boxes[0];
  const label = page.locator(".content .meta-host").first();
  await label.filter({ hasText: pc.name }).waitFor(); // not the Jobs page's row, still there at first
  assert.equal(await page.locator(".content .meta-host").count(), state.boxes.length);
  assert.equal((await label.textContent()).trim(), state.machines.find((m) => m.id === box.machine).name);
});

test("a cloud job's page links its host, and has no Cancel and no log to fetch", async (t) => {
  const j = cloudJob("20261124-172000-bbbb");
  const { page } = await cloudPage(t, [host("modal")], "#jobs", withJobs(j));
  const logs = [];
  page.on("request", (r) => /\/log/.test(r.url()) && logs.push(r.url()));
  await row(page, j).click();
  const dl = (name) => page.locator("dl.kv").filter({ has: page.locator("dt", { hasText: new RegExp("^" + name + "$") }) }).locator("dd");
  assert.equal(await dl("Runs on").locator("a").getAttribute("href"), "#fleet/cloud/modal");
  assert.equal(await dl("Size").textContent(), "medium");
  assert.equal(await dl("Box").count(), 0);
  assert.equal(await page.getByRole("button", { name: "Cancel job" }).count(), 0);
  await page.getByText("The log is on the cloud host while the job runs.", { exact: false }).waitFor();

  await event(page, "job", { ...j, state: "done", exit: 1, endedAt: "2026-11-24T17:28:00Z", tail: "FAIL lantern/store" });
  await page.getByText("FAIL lantern/store").waitFor();
  assert.equal(await dl("Ran on").textContent(), "modal");
  assert.deepEqual(logs, []);
});
