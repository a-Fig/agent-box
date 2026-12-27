// The Jobs page's redraws (#667). Run as host.test.mjs says, but with -scenario busy -still. The
// test hands the page its stream events.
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

// A cloud host, which busy has none of: with one, Jobs shows its Host select.
const modal = { name: "modal", kind: "modal", mode: "function", paused: false, running: 0, maxConcurrent: 4, budget: null, reportedAt: new Date().toISOString(), reportedBy: "laptop" };

// hide leaves a job out of the state the page gets, though boxd has it. more is added to that state.
async function jobsPage(t, hide = () => false, more = () => ({})) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  Object.assign(state, more(state));
  const shown = { ...state, jobs: state.jobs.filter((j) => !hide(j, state)) };
  await page.route("**/api/state", (route) => route.fulfill({ json: shown }));
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      constructor() {
        super();
        window.fixtureEvents = this;
      }
      close() {}
    };
  });
  const loaded = page.waitForResponse("**/api/jobs?*");
  await page.goto(fixture + "/#jobs");
  await loaded;
  await finished(page).locator("a.row").first().waitFor();
  await frame(page);
  return { page, state };
}

const frame = (page) => page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
const finished = (page) => section(page, "Finished");
const section = (page, title) => page.locator(".content section").filter({ has: page.getByRole("heading", { name: title, exact: true }) });

async function event(page, type, payload) {
  await page.evaluate(({ type, payload }) => window.fixtureEvents.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(payload) })), { type, payload });
  await frame(page);
}

test("a box's event leaves the finished jobs in place, and a job that ends joins them", async (t) => {
  const { page, state } = await jobsPage(t);
  const rows = finished(page).locator("a.row");
  const count = await rows.count();
  await page.evaluate(() => {
    window.changes = 0;
    const group = [...document.querySelectorAll(".content section")].at(-1);
    window.group = group;
    new MutationObserver((l) => l.forEach((r) => [...r.addedNodes, ...r.removedNodes].forEach((n) => (window.changes += n.nodeType === 1 && (n === group || group.contains(n)) ? 1 : 0)))).observe(document.querySelector(".content"), { childList: true, subtree: true });
  });
  await event(page, "box", { ...state.boxes[0], cpuPct: 42 });
  assert.equal(await page.evaluate(() => window.changes), 0, "the finished section was taken out or redrawn");
  assert.equal(await page.evaluate(() => window.group.isConnected), true);

  const job = state.jobs.find((j) => j.state === "running");
  const running = await section(page, "Running").locator("a.row").count();
  await event(page, "job", { ...job, state: "done", exit: 3, endedAt: state.now });
  assert.equal(await rows.count(), count + 1);
  assert.equal(await finished(page).locator(`[data-key="job-${job.key}"]`).getByText("exit 3").count(), 1);
  assert.equal(await section(page, "Running").locator("a.row").count(), running - 1);
});

test("the tooltip of a finished job stays by its badge when a job starts above it", async (t) => {
  const { page, state } = await jobsPage(t);
  const badge = finished(page).locator("a.row [data-tip]").first();
  const gap = async () => (await badge.boundingBox()).y - (await page.locator(".tip").boundingBox()).y;
  await page.keyboard.press("Tab");
  await finished(page).locator("a.row").first().focus();
  await page.locator(".tip").waitFor();
  const top = (await badge.boundingBox()).y, before = await gap();
  const job = state.jobs.find((j) => j.state === "running");
  await event(page, "job", { ...job, key: job.key + "-new", id: job.id + "-new" });
  assert.notEqual((await badge.boundingBox()).y, top, "the list didn't move");
  assert.equal(await gap(), before);
});

test("a search that matches nothing empties the list, and clearing it brings the jobs back", async (t) => {
  const { page } = await jobsPage(t);
  const count = await finished(page).locator("a.row").count();
  await page.getByLabel("Search jobs").fill("no job says this");
  await page.getByText("No jobs match").waitFor();
  assert.equal(await finished(page).count(), 0);
  await page.getByRole("button", { name: "Clear filters" }).click();
  await finished(page).locator("a.row").first().waitFor();
  assert.equal(await finished(page).locator("a.row").count(), count);
});

test("the filters share one row, and under a narrow window's search the selects do", async (t) => {
  const { page } = await jobsPage(t, undefined, () => ({ cloud: [modal] }));
  await page.getByLabel("Result", { exact: true }).selectOption("pass"); // Clear joins the row
  await frame(page);
  const rows = () => page.locator(".filters > *").evaluateAll((els) => {
    const by = new Map();
    for (const el of els) {
      const { top, height } = el.getBoundingClientRect();
      const middle = Math.round(top + height / 2);
      by.set(middle, [...(by.get(middle) || []), el.querySelector("input, select")?.getAttribute("aria-label") || el.textContent]);
    }
    return [...by.values()];
  });
  const selects = ["Repo", "Kind", "Host", "Result"];
  for (const width of [1600, 1264, 1040]) {
    await page.setViewportSize({ width, height: 800 });
    assert.deepEqual(await rows(), [["Search jobs", ...selects, "Clear"]], width + "px");
  }
  for (const width of [1039, 768]) {
    await page.setViewportSize({ width, height: 800 });
    assert.deepEqual(await rows(), [["Search jobs"], [...selects, "Clear"]], width + "px");
  }
});

test("each filter keeps only its jobs", async (t) => {
  const { page, state } = await jobsPage(t, undefined, ({ jobs }) => {
    const j = jobs.find((x) => x.state === "done");
    return { cloud: [modal], jobs: [...jobs, { ...j, key: j.key + "-cloud", machine: "cloud/modal" }] };
  });
  const all = [...state.jobs, ...(await (await page.request.get(fixture + "/api/jobs?limit=200")).json()).jobs];
  const byKey = new Map(all.map((j) => ["job-" + j.key, j]));
  const result = (j) => (j.state === "lost" ? "lost" : j.exit == null ? "" : j.exit === 0 ? "pass" : j.exit === 130 ? "cancelled" : "fail");
  const of = {
    Repo: (j) => j.repo.replace(/\.git$/, "").split("/").pop(),
    Kind: (j) => j.kind,
    Host: (j) => j.machine,
    Result: result,
  };
  for (const [label, field] of Object.entries(of)) {
    const value = field(state.jobs.find((j) => j.state === "done"));
    const loaded = page.waitForResponse("**/api/jobs?*");
    await page.getByLabel(label, { exact: true }).selectOption(value);
    await loaded;
    await frame(page);
    const keys = await page.locator(".content a.row").evaluateAll((els) => els.map((el) => el.dataset.key));
    assert.ok(keys.length, label);
    assert.deepEqual([...new Set(keys.map((k) => field(byKey.get(k))))], [value], label);
    assert.ok(await page.locator(".filters .field.on").getByLabel(label, { exact: true }).count(), label + " isn't marked");
    await page.getByLabel(label, { exact: true }).selectOption("");
  }
  await frame(page);
  assert.equal(await page.locator(".filters .on").count(), 0);
});

test("Repo lists a repo whose jobs aren't loaded", async (t) => {
  const { page } = await jobsPage(t);
  await page.route("**/api/jobs?*", async (route) => {
    const body = await (await route.fetch()).json();
    await route.fulfill({ json: { ...body, repos: [...body.repos, "zz-long-ago"] } });
  });
  await page.reload();
  await page.getByLabel("Repo", { exact: true }).locator("option", { hasText: "zz-long-ago" }).waitFor({ state: "attached" });
});

test("the address keeps the filters: a reload, a job and back, the sidebar's Jobs, and Clear", async (t) => {
  const { page, state } = await jobsPage(t);
  // What ran depends on the time of day, so the search is one a passed job has.
  const passed = state.jobs.find((j) => j.state === "done" && j.exit === 0);
  const words = passed.command.split(" ").slice(0, 2).join(" ");
  const address = "#jobs?" + new URLSearchParams({ q: words, result: "pass" });
  const hash = () => page.evaluate(() => location.hash);
  const count = await finished(page).locator("a.row").count();
  const result = page.getByLabel("Result", { exact: true });
  const search = page.getByLabel("Search jobs");
  const clear = page.getByRole("button", { name: "Clear", exact: true });
  assert.equal(await clear.count(), 0);
  await result.selectOption("pass");
  await search.fill(words);
  await page.waitForFunction((a) => location.hash === a, address);
  await page.reload();
  await finished(page).locator("a.row").first().waitFor();
  assert.equal(await search.inputValue(), words);
  assert.equal(await result.inputValue(), "pass");
  await finished(page).locator("a.row").first().click();
  await page.getByRole("link", { name: "Jobs", exact: true }).and(page.locator(".back")).click();
  await finished(page).locator("a.row").first().waitFor();
  assert.equal(await hash(), address);
  // A search left within its pause doesn't write over the next page's address.
  await search.fill(words.slice(0, 2));
  await page.locator('[data-key="nav-history"]').click();
  await page.waitForTimeout(400);
  assert.equal(await hash(), "#history");
  await page.goBack();
  await result.waitFor();
  assert.equal(await result.inputValue(), "pass");
  assert.equal(await search.inputValue(), words);
  await page.locator('[data-key="nav-jobs"]').click();
  await page.waitForFunction(() => location.hash === "#jobs" && !document.querySelector(".filters .on"));
  assert.equal(await search.inputValue(), "");
  await search.click();
  await page.keyboard.type("no job says this"); // Clear comes with the first letter, and typing goes on
  assert.equal(await search.inputValue(), "no job says this");
  await page.getByText("No jobs match").waitFor();
  await clear.click();
  await finished(page).locator("a.row").first().waitFor();
  assert.equal(await finished(page).locator("a.row").count(), count);
  assert.equal(await search.inputValue(), "");
  assert.equal(await search.evaluate((el) => el === document.activeElement), true);
  await page.waitForFunction(() => location.hash === "#jobs");
});

test("a job's page links its agent to that agent's jobs, and the search finds an agent", async (t) => {
  const { page, state } = await jobsPage(t);
  const job = state.jobs.find((j) => j.state === "done");
  const agent = job.agent.session;
  const agents = () => page.locator(".content a.row .meta > span:first-child").evaluateAll((els) => [...new Set(els.map((el) => el.textContent.split("·")[0].trim()))]);
  await page.locator(`[data-key="job-${job.key}"]`).click();
  const link = page.locator(".content .meta").getByRole("link", { name: agent });
  await link.focus();
  await event(page, "job", job); // redraws the page
  assert.equal(await link.evaluate((el) => el === document.activeElement), true);
  await link.click();
  await page.locator(".chip").getByText(agent).waitFor();
  await finished(page).locator("a.row").first().waitFor();
  assert.deepEqual(await agents(), [agent]);
  await page.getByRole("button", { name: "Clear the agent filter" }).click();
  await page.locator(".chip").waitFor({ state: "detached" });
  assert.ok((await agents()).length > 1);
  await page.getByLabel("Search jobs").fill(agent);
  await page.waitForFunction((a) => location.hash === "#jobs?q=" + a, agent);
  await frame(page);
  assert.deepEqual(await agents(), [agent]);
});

test("a cloud host that hasn't reported since boxd restarted can still be filtered to by its jobs", async (t) => {
  const { page } = await jobsPage(t, undefined, ({ jobs }) => {
    const j = jobs.find((x) => x.state === "done");
    return { cloud: [], jobs: [...jobs, { ...j, key: j.key + "-cloud", machine: "cloud/modal" }] };
  });
  await page.getByLabel("Host", { exact: true }).selectOption("cloud/modal");
  await frame(page);
  assert.equal(await finished(page).locator("a.row").count(), 1);
});

test("a cloud job older than the jobs loaded waits for Show older, as the jobs before it do", async (t) => {
  let old;
  const { page } = await jobsPage(t, undefined, ({ jobs }) => {
    const j = jobs.find((x) => x.state === "done");
    old = { ...j, key: j.key + "-cloud", machine: "cloud/modal", startedAt: "2020-01-01T00:00:00Z", endedAt: "2020-01-01T00:01:00Z" };
    return { jobs: [...jobs, old] };
  });
  await page.route("**/api/jobs?*", async (route) => {
    const body = await (await route.fetch()).json();
    await route.fulfill({ json: { ...body, more: !route.request().url().includes("before=") } });
  });
  await page.reload();
  const row = finished(page).locator(`[data-key="job-${old.key}"]`);
  const older = page.getByRole("button", { name: "Show older" });
  await older.waitFor();
  assert.equal(await row.count(), 0);
  await older.click();
  await row.waitFor();
});

test("a running job's badge has no animation: one costs a tenth of a core for as long as a job runs", async (t) => {
  const { page } = await jobsPage(t);
  assert.ok(await section(page, "Running").locator("a.row").count());
  assert.deepEqual(await page.evaluate(() => document.getAnimations().map((a) => a.animationName)), []);
});

// The deletes the page asked for, as it posted them.
function deletes(page) {
  const posts = [];
  page.on("request", (r) => r.url().endsWith("/delete") && posts.push(r.postDataJSON()));
  return posts;
}
const runningOnBox = (state) => state.jobs.filter((j) => j.state === "running" && state.boxes.some((b) => b.uid === j.boxUid && b.machine === j.machine));

test("a delete refused late, for a job the page didn't know of, leaves the open dialog alone", async (t) => {
  const { page, state } = await jobsPage(t, (j, st) => j.boxUid && j.boxUid === runningOnBox(st)[0].boxUid);
  const posts = deletes(page);
  const [hidden, ...rest] = runningOnBox(state);
  const other = rest.find((j) => j.boxUid !== hidden.boxUid);
  let answer;
  const held = new Promise((ok) => (answer = ok));
  await page.route("**/delete", async (route) => {
    await held;
    await route.continue();
  });
  await page.route("**/cancel", (route) => route.fulfill({ json: {} })); // the job stays for the next test
  await page.goto(fixture + "/#boxes");
  const del = page.locator(`[data-key="del-${hidden.machine}/${hidden.box}"]`);
  await del.click();
  await page.goto(fixture + "/#jobs/" + encodeURIComponent(other.key));
  await page.locator(`[data-key="cancel-${other.key}"]`).first().click();
  const dialog = page.getByRole("alertdialog");
  await dialog.getByText("Cancel this job?").waitFor();
  const refused = page.waitForResponse("**/delete");
  answer();
  assert.equal((await refused).status(), 409);
  await page.locator(".toast.bad").filter({ hasText: "nothing was deleted" }).waitFor();
  assert.match(await dialog.textContent(), /Cancel this job\?/);
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "detached" });
  assert.deepEqual(posts.map((p) => p.confirmed), [false]);

  await page.goto(fixture + "/#boxes");
  await del.click();
  await dialog.getByText(`Delete ${hidden.box}?`).waitFor();
  assert.equal(posts.length, 1);
  await dialog.getByRole("button", { name: "Delete box" }).click();
  await del.waitFor({ state: "detached" });
  assert.deepEqual(posts[1], { ...posts[0], confirmed: true });
});

test("deleting a box a job is just starting in asks on the click, though the job has no box uid yet", async (t) => {
  const { page, state } = await jobsPage(t, (j, st) => j.boxUid && j.boxUid === runningOnBox(st)[0].boxUid);
  const posts = deletes(page);
  const [job] = runningOnBox(state);
  await event(page, "job", { ...job, state: "queued", boxUid: "", queuedAt: job.startedAt, position: 1, why: "" });
  await page.goto(fixture + "/#boxes");
  await page.locator(`[data-key="del-${job.machine}/${job.box}"]`).click();
  await page.getByRole("alertdialog").getByText("would be interrupted and lost").waitFor();
  assert.deepEqual(posts, []);
});

test("deleting a box with a running job asks on the click, before any request, and deletes only once confirmed", async (t) => {
  const { page, state } = await jobsPage(t);
  const posts = deletes(page);
  const [job] = runningOnBox(state);
  const key = `del-${job.machine}/${job.box}`;
  await page.goto(fixture + "/#boxes");
  const del = page.locator(`[data-key="${key}"]`);
  await del.focus();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("alertdialog");
  await dialog.getByText("Boxes are compute, not storage").waitFor();
  assert.match(await dialog.textContent(), new RegExp(`Delete ${job.box}\\?.* would be interrupted and lost`));
  assert.deepEqual(posts, []);
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });
  assert.equal(await page.evaluate(() => document.activeElement.dataset.key), key);
  await del.click();
  await dialog.getByRole("button", { name: "Delete box" }).click();
  await del.waitFor({ state: "detached" });
  assert.deepEqual(posts, [{ createdAt: state.boxes.find((b) => b.uid === job.boxUid).createdAt, confirmed: true }]);
});
