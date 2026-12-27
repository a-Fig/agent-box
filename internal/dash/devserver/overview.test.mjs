// Overview (static/assets/overview.js): each host with its jobs, then what waits and what ended.
// Run as controller.test.mjs says, with the same scenario.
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

// overview opens the page on the fixture's state as arrange leaves it.
async function overview(t, arrange = () => {}) {
  const page = await browser.newPage({ viewport: { width: 1536, height: 864 } });
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  arrange(state);
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.goto(fixture + "/#overview");
  await page.locator(".board").waitFor();
  return { page, state };
}

const lane = (page, name) => page.locator(".lane").filter({ has: page.getByRole("heading", { name, exact: true }) });
const text = async (l) => (await l.innerText()).replace(/\s+/g, " ").trim();

test("every host, cloud ones too, has a line with its own running jobs under it", async (t) => {
  const { page, state } = await overview(t);
  const names = [...state.machines, ...state.cloud].map((m) => m.name);
  assert.deepEqual(await page.locator(".lane h3").allInnerTexts(), names);
  const live = state.jobs.filter((j) => j.state === "running");
  assert.equal(await text(page.locator(".board-head h2")), live.length + " jobs running, " + state.fleetQueue.length + " waiting");
  for (const m of [...state.machines, ...state.cloud]) {
    const mine = live.filter((j) => j.machine === m.id || j.machine === "cloud/" + m.name);
    assert.ok(mine.length, m.name);
    assert.deepEqual((await lane(page, m.name).locator(".line-title").allInnerTexts()).sort(), mine.map((j) => j.reason).sort());
  }
  assert.match(await text(lane(page, "modal")), /^modal Room for 3 jobs 1 of 4 jobs ~\$3\.16 of \$25 this month/);
});

test("a click anywhere on a job's line opens it, and its Cancel asks first and goes to its host", async (t) => {
  const { page } = await overview(t);
  const posts = [];
  // Answered here, so the fixture's job keeps running for the other tests.
  await page.route("**/api/jobs/*/cancel", (route) => {
    posts.push(route.request().headers()["x-agent-box-host"]);
    return route.fulfill({ json: {} });
  });
  const row = lane(page, "Gaming PC").locator(".line").first();
  await row.getByRole("button", { name: "Cancel job" }).click();
  const dialog = page.getByRole("alertdialog");
  await dialog.waitFor();
  assert.deepEqual(posts, []);
  assert.match(page.url(), /#overview$/);
  await dialog.getByRole("button", { name: "Cancel job" }).click();
  await dialog.waitFor({ state: "hidden" });
  await page.waitForTimeout(100);
  assert.deepEqual(posts, ["pc"]);
  // Its title's link covers the line, so Playwright would call the size covered: click the point.
  await row.locator(".line-size").click({ force: true });
  await page.waitForURL(/#jobs\/./);
});

test("a PC's bar has a block for each box, and says which run a job", async (t) => {
  const { page, state } = await overview(t);
  const bar = lane(page, "Gaming PC").locator(".occ > i");
  const boxes = state.boxes.filter((b) => b.machine === "pc");
  assert.equal(await bar.count(), boxes.length);
  const busy = state.jobs.filter((j) => j.machine === "pc" && j.state === "running").length;
  assert.equal(await lane(page, "Gaming PC").locator(".occ-busy").count(), busy);
  assert.equal(await lane(page, "Gaming PC").locator(".occ-idle").count(), boxes.length - busy);
  await lane(page, "Gaming PC").locator(".occ-idle").first().hover();
  await page.locator(".tip").getByText("Idle").waitFor();
});

test("a host's line says why no job starts there", async (t) => {
  const { page } = await overview(t, (st) => {
    const pc = st.machines.find((m) => m.id === "pc");
    pc.mode = "mypc";
    pc.modeRequested = null;
    st.hostsOff = { modal: {} };
  });
  assert.match(await text(lane(page, "Gaming PC")), /^Gaming PC Boxes paused, the PC is yours/);
  assert.match(await text(lane(page, "Studio PC")), /^Studio PC Last heard from \d+m ago/);
  assert.equal(await page.locator(".banner-quiet").count(), 0, "said once, on its line");
  assert.match(await text(lane(page, "modal")), /^modal Turned off/);
});

test("a PC's room counts the idle boxes a run may delete, and is never called Full, a mode's name", async (t) => {
  const pc = (free) => (st) => {
    const m = st.machines.find((m) => m.id === "pc");
    m.room = { mini: 0, small: 0, medium: 0, large: 0, gpu: 0, gpuAny: 0 };
    if (free) m.free = free;
  };
  const says = async (arrange) => lane((await overview(t, arrange)).page, "Gaming PC").locator(".lane-state").innerText();
  assert.equal(await says(pc(null)), "No room", "an older boxd's own count");
  assert.equal(await says(pc({ cpu: 0, memory: 0, disk: -1, instances: 3, gpu: 2 })), "No room");
  assert.match(await says(pc({ cpu: 12, memory: 2 ** 40, disk: -1, instances: 9, gpu: 2 })), /^Room for \d+ large, GPU free$/);
});

test("a PC whose next room a waiting job holds doesn't say a new run has room", async (t) => {
  const held = (holding) => (st) => {
    st.machines.find((m) => m.id === "pc").free = { cpu: 12, memory: 2 ** 40, disk: -1, instances: 9, gpu: 2 };
    st.jobs.push({ ...st.jobs[0], key: "agent-box/w/1", id: "w", machine: "pc", state: "queued", position: 1, why: "full", holding, queuedAt: st.jobs[0].startedAt, exit: null, endedAt: null });
  };
  const { page } = await overview(t, held(true));
  assert.equal(await lane(page, "Gaming PC").locator(".lane-state").innerText(), "Next room is a waiting job's");
  await lane(page, "Gaming PC").getByRole("link", { name: "Gaming PC", exact: true }).click();
  await page.locator(".room").getByText("Next room is a waiting job's", { exact: true }).waitFor();
  assert.equal(await page.locator(".room .badge-on").count(), 0, "nor does its page");
  assert.match(await lane((await overview(t, held(false))).page, "Gaming PC").locator(".lane-state").innerText(), /^Room for /);
});

test("a host's page and Overview give the same room", async (t) => {
  const { page } = await overview(t, (st) => {
    const m = st.machines.find((m) => m.id === "pc");
    m.room = { mini: 0, small: 0, medium: 0, large: 0, gpu: 0, gpuAny: 0 };
    m.free = { cpu: 12, memory: 2 ** 40, disk: -1, instances: 9, gpu: 2 };
  });
  const says = await lane(page, "Gaming PC").locator(".lane-state").innerText();
  await lane(page, "Gaming PC").getByRole("link", { name: "Gaming PC", exact: true }).click();
  await page.locator(".room .badge").getByText(/^Room for (\d+ large)/.exec(says)[1], { exact: true }).waitFor();
});

test("a cloud host counts a job that started after its runner was last asked, and none it had stopped counting", async (t) => {
  const at = (running, minutes) => (st) => {
    const j = st.jobs.find((j) => j.machine === "cloud/modal" && j.state === "running");
    Object.assign(st.cloud[0], { running, maxConcurrent: 1, reportedAt: new Date(Date.parse(j.startedAt) + minutes * 60e3).toISOString() });
  };
  const since = await overview(t, at(0, -5));
  assert.match(await text(lane(since.page, "modal")), /^modal No room 1 of 1 job /);
  assert.match(await since.page.locator('[data-key="host-cloud-modal"]').innerText(), /Busy/, "the sidebar agrees");
  const before = await overview(t, at(0, 5));
  assert.match(await text(lane(before.page, "modal")), /^modal Room for 1 job 0 of 1 job /);
});

test("a cloud host goes by the controller's count for every laptop, and a job from the minute since", async (t) => {
  const counts = (running, ago) => (st) => {
    st.jobs.find((j) => j.machine === "cloud/modal" && j.state === "running").startedAt = new Date(Date.parse(st.now) - ago * 1000).toISOString();
    st.cloudSpend = { modal: { month: "2026-12", spentUSD: 3, runningUSD: 0, capUSD: 25, running, maxConcurrent: 4 } };
  };
  const says = async (running, ago) => text(lane((await overview(t, counts(running, ago))).page, "modal"));
  assert.match(await says(3, 600), /^modal Room for 1 job 3 of 4 jobs /, "other laptops' jobs too");
  assert.match(await says(0, 10), /^modal Room for 3 jobs 1 of 4 jobs /, "one it hasn't counted yet");
  assert.match(await says(1, 10), /^modal Room for 3 jobs 1 of 4 jobs /, "one it has counted already");
  assert.match(await says(0, 600), /^modal Room for 4 jobs 0 of 4 jobs /, "one whose end nobody saw");
});

test("a host with a queue wait says so beside its room", async (t) => {
  const { page } = await overview(t, (st) => {
    const pc = st.machines.find((m) => m.id === "pc");
    st.hostLimits = { [pc.controllerId || "pc"]: { queueWaitSec: 120 }, modal: { queueWaitSec: 300 }, "modal-spare": { queueWaitSec: 300 } };
  });
  assert.match(await lane(page, "Gaming PC").locator(".lane-state").innerText(), /^Room for .*, after up to 2 min in the queue$/);
  assert.equal(await lane(page, "modal").locator(".lane-state").innerText(), "Room for 3 jobs, after up to 5 min in the queue");
  const full = await overview(t, (st) => {
    st.hostLimits = { modal: { queueWaitSec: 300 } };
    Object.assign(st.cloud[0], { running: 4, maxConcurrent: 4 });
  });
  assert.equal(await lane(full.page, "modal").locator(".lane-state").innerText(), "No room");
});

test("a progress bar shows where it is now", async (t) => {
  const { page } = await overview(t, (st) => (st.jobs.find((j) => j.machine === "pc" && j.state === "running").tail = "start\n10%\r20%\r100% done\r\n"));
  await page.locator(".line-sub").getByText("100% done", { exact: true }).waitFor();
});

test("only a page with no job at all says there are none yet", async (t) => {
  const none = await overview(t, (st) => Object.assign(st, { jobs: [], fleetQueue: [] }));
  await none.page.getByText("No jobs yet.").waitFor();
  const waits = await overview(t, (st) => (st.jobs = []));
  assert.equal(await waits.page.getByText("No jobs yet.").count(), 0);
});

test("a cloud host boxd forgot keeps a line while its job runs", async (t) => {
  const { page } = await overview(t, (st) => (st.cloud = []));
  assert.equal(await lane(page, "modal").locator(".line").count(), 1);
});

test("the last jobs to end come first under Finished, and only a failure has a colour", async (t) => {
  const { page, state } = await overview(t);
  const ended = state.jobs.filter((j) => j.state === "done" || j.state === "lost").sort((a, b) => Date.parse(b.endedAt) - Date.parse(a.endedAt)).slice(0, 8);
  const rows = page.locator(".line-short");
  assert.deepEqual(await rows.locator(".line-title").allInnerTexts(), ended.map((j) => j.reason || j.command));
  assert.equal(await rows.locator(".line-end .bad").count(), ended.filter((j) => j.state === "lost" || (j.exit && j.exit !== 130)).length);
});

test("no width of window cuts away a job's title or what a host's line says", async (t) => {
  const { page } = await overview(t, (st) => {
    st.machines[0].name = "a host name of the 40 letters it can have";
    st.hostLimits = Object.fromEntries([...st.machines.map((m) => m.controllerId || m.id), ...st.cloud.map((c) => c.id || c.name)].map((id) => [id, { queueWaitSec: 86400 }]));
  });
  for (const width of [1536, 1200, 1199, 800, 390]) {
    await page.setViewportSize({ width, height: 864 });
    const got = await page.evaluate(() => ({
      over: document.documentElement.scrollWidth - innerWidth,
      cut: [...document.querySelectorAll(".lane-state")].filter((e) => e.scrollWidth > e.clientWidth).map((e) => e.innerText),
      least: Math.min(...[...document.querySelectorAll(".lane h3, .line-main")].map((e) => e.getBoundingClientRect().width)),
    }));
    assert.ok(got.over <= 0 && !got.cut.length && got.least > 40, width + ": " + JSON.stringify(got));
  }
});
