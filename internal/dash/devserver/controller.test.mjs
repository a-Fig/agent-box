// The page as the fleet controller serves it on Cloudflare (docs/dashboard-cloud.md).
// Start the devserver afresh with -scenario controller -still (the tests change its state), make
// playwright-core available on
// NODE_PATH, then run node --test internal/dash/devserver/controller.test.mjs.
// DASH_FIXTURE_URL and CHROMIUM_PATH override the fixture URL and Chromium path.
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

async function open(t, hash) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const asked = [];
  const posts = [];
  page.on("request", (r) => {
    if (!r.url().includes("/api/")) return;
    asked.push(new URL(r.url()).pathname);
    if (r.method() === "POST") posts.push({ path: new URL(r.url()).pathname, host: r.headers()["x-agent-box-host"] });
  });
  await page.goto(fixture + "/" + hash);
  await page.locator(".source-line").waitFor();
  return { page, asked, posts };
}

test("it polls the state and opens no stream", async (t) => {
  const { page, asked } = await open(t, "#overview");
  await page.waitForTimeout(10500);
  assert.ok(!asked.includes("/api/events"), asked.join(" "));
  assert.ok(asked.filter((p) => p === "/api/state").length >= 2, asked.join(" "));
  assert.equal(await page.locator(".sidebar-foot .conn").innerText(), "Every 10s");
});

test("a hidden tab stops asking, and asks once when it shows again", async (t) => {
  const { page, asked } = await open(t, "#overview");
  const hide = (hidden) =>
    page.evaluate((hidden) => {
      Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
      document.dispatchEvent(new Event("visibilitychange"));
    }, hidden);
  await hide(true);
  const before = asked.length;
  await page.waitForTimeout(10500);
  assert.equal(asked.length, before);
  await hide(false);
  await page.waitForTimeout(300);
  assert.deepEqual(asked.slice(before), ["/api/state"]);
});

test("a stale host says when it was last heard from and keeps what it reported", async (t) => {
  const { page } = await open(t, "#fleet/studio");
  assert.match(await page.locator(".banner-quiet").innerText(), /^Last heard from Studio PC \d+m ago\. It may be asleep or off\./);
  assert.equal(await page.getByText("Nothing is enforcing modes").count(), 0);
  await page.getByRole("heading", { name: "Running jobs" }).waitFor();
  assert.equal(await page.locator(".segmented button[aria-pressed=true]").innerText(), "Shared");
});

test("a control goes to its host through the controller, and shows the host's reply", async (t) => {
  const { page, asked, posts } = await open(t, "#fleet/pc");
  const full = page.locator('[data-key="mode-pc-shared"]');
  assert.equal(await full.getAttribute("aria-disabled"), null);
  await full.click();
  await page.locator('[data-key="mode-pc-shared"][aria-busy="true"]').waitFor();
  await page.locator('[data-key="mode-pc-shared"].pending').waitFor({ timeout: 4000 });
  assert.equal(await full.getAttribute("aria-busy"), null);
  assert.deepEqual(posts, [{ path: "/api/mode", host: "pc" }]);
  assert.ok(asked.some((p) => p.startsWith("/api/commands/")), asked.join(" "));
  assert.match(await page.locator(".mode-note").first().innerText(), /^Switching to Shared/);
});

test("the host's refusal comes back as boxd's", async (t) => {
  const { page } = await open(t, "#fleet/pc");
  const res = await page.evaluate(async () => {
    const { post } = await import("/assets/store.js");
    try {
      await post("/api/mode", { mode: "turbo" }, "pc");
      return "no error";
    } catch (e) {
      return e.status + " " + e.code;
    }
  });
  assert.equal(res, "400 bad-request");
});

test("a stale host's controls say the click may expire, and an expired one says nothing was done", async (t) => {
  const { page, posts } = await open(t, "#fleet/studio");
  const full = page.locator('[data-key="mode-studio-full"]');
  assert.match(await full.getAttribute("aria-description"), /If it is asleep, the click expires after a minute and nothing is done\.$/);
  await full.click();
  await page.locator(".toast.bad").filter({ hasText: "The host didn't answer, so nothing was done." }).waitFor({ timeout: 6000 });
  assert.deepEqual(posts, [{ path: "/api/mode", host: "studio" }]);
  assert.equal(await page.locator(".segmented button[aria-pressed=true]").innerText(), "Shared");
});

test("Check for updates goes to the host whose page it is on, and says it is working", async (t) => {
  const { page, posts } = await open(t, "#fleet/pc");
  const check = page.locator('[data-key="check-updates-pc"]');
  assert.equal(await check.getAttribute("aria-disabled"), null);
  await check.click();
  await page.locator('[data-key="check-updates-pc"][aria-busy="true"]').waitFor();
  await page.locator('[data-key="check-updates-pc"]:not([aria-busy])').waitFor({ timeout: 4000 });
  assert.deepEqual(posts, [{ path: "/api/updates/check", host: "pc" }]);
});

test("the queue's controls go to the job's host", async (t) => {
  const page = await browser.newPage();
  t.after(() => page.close());
  const posts = [];
  page.on("request", (r) => r.method() === "POST" && posts.push({ path: new URL(r.url()).pathname, host: r.headers()["x-agent-box-host"] }));
  // The scenario has no queue: one of the PC's jobs waits second in line.
  await page.route("**/api/state", async (route) => {
    const st = await (await route.fetch()).json();
    const j = st.jobs.find((j) => j.machine === "pc" && j.state === "running");
    st.jobs.push({ ...j, key: j.box + "/" + "20261124-173000-ab12/" + st.now, id: "20261124-173000-ab12", state: "queued", position: 2, queuedAt: st.now, startedAt: st.now, endedAt: null });
    await route.fulfill({ json: st });
  });
  await page.goto(fixture + "/#fleet/pc");
  const front = page.locator('[data-key^="front-"]');
  await front.waitFor();
  assert.equal(await front.getAttribute("aria-disabled"), null);
  await front.click();
  // The fake host has no such job, so it answers as boxd would, with a toast.
  await page.locator(".toast.bad").waitFor({ timeout: 4000 });
  assert.equal(posts.length, 1);
  assert.match(posts[0].path, /^\/api\/queue\/[a-z0-9-]+\.20261124-173000-ab12\/front$/);
  assert.equal(posts[0].host, "pc");
});

test("the fleet's queue shows each run, and the controller moves and cancels one itself", async (t) => {
  const { page, posts } = await open(t, "#overview");
  const rows = page.locator('.row[data-key^="ticket-"]');
  const text = async (i) => (await rows.nth(i).innerText()).replace(/\s+/g, " ");
  assert.equal(await rows.count(), 5);
  assert.match(await text(0), /lantern starting on .* medium/i);
  assert.match(await text(1), /no host it may use has room .* large/i);
  assert.match(await text(4), /its computer hasn't asked for a minute/i);
  const job = (await rows.nth(3).getAttribute("data-key")).slice("ticket-".length);
  await rows.nth(3).getByRole("button", { name: "Move to front" }).click();
  await page.locator(`.row:first-child[data-key="ticket-${job}"] .badge`).waitFor({ timeout: 4000 });
  await rows.nth(0).getByRole("button", { name: "Cancel" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Cancel job" }).click();
  await page.locator(`[data-key="ticket-${job}"]`).waitFor({ state: "detached", timeout: 4000 });
  assert.equal(await rows.count(), 4);
  assert.deepEqual(posts, ["front", "cancel"].map((what) => ({ path: `/api/fleet/queue/${job}/${what}`, host: undefined })));
});

test("a run that waits on the PC shows once, with what the PC knows of it", async (t) => {
  const { page, posts } = await open(t, "#overview");
  const row = page.locator('.row[data-key^="ticket-sparrow-ml."]');
  assert.match((await row.innerText()).replace(/\s+/g, " "), /the GPU is in use · waits on /i);
  assert.equal(await row.locator(".line-title a").count(), 1);
  assert.equal(await page.locator('[data-key^="front-"]').count(), 0, "no second line for the PC");
  const job = (await row.getAttribute("data-key")).slice("ticket-".length);
  // The PC's own page has it too, and its controls act on the fleet's line.
  await page.goto(fixture + "/#fleet/pc");
  await row.getByRole("button", { name: "Move to front" }).click();
  await row.locator(".badge").waitFor({ timeout: 4000 });
  await row.getByRole("button", { name: "Cancel" }).click();
  await page.getByRole("button", { name: "Cancel job" }).click();
  await row.waitFor({ state: "detached", timeout: 4000 });
  assert.deepEqual(posts.map((p) => p.path), ["front", "cancel"].map((what) => `/api/fleet/queue/${job}/${what}`));
});

test("a control's reply stays until the host reports after it", async (t) => {
  const page = await browser.newPage();
  t.after(() => page.close());
  // The controller's copy of the PC before the control, as it stands until boxd's next push.
  let frozen = null;
  let seenAt = null;
  let stale = false;
  await page.route("**/api/state", async (route) => {
    const st = await (await route.fetch()).json();
    frozen ??= st;
    const out = structuredClone(frozen);
    out.now = st.now;
    const pc = out.machines.find((m) => m.id === "pc");
    if (seenAt) pc.seenAt = seenAt;
    if (stale) pc.stale = true;
    await route.fulfill({ json: out });
  });
  const refresh = () =>
    page.evaluate(async () => {
      Object.defineProperty(document, "hidden", { configurable: true, get: () => false });
      document.dispatchEvent(new Event("visibilitychange"));
      await new Promise((ok) => setTimeout(ok, 300));
    });
  await page.goto(fixture + "/#fleet/pc");
  await page.locator('[data-key="mode-pc-mypc"]').click();
  await page.locator('[data-key="mode-pc-mypc"].pending').waitFor({ timeout: 4000 });
  await refresh();
  assert.equal(await page.locator('[data-key="mode-pc-mypc"].pending').count(), 1, "the old copy didn't undo the reply");
  // What the controller says of the host itself still comes through: here, that it went quiet.
  stale = true;
  await refresh();
  assert.equal(await page.locator('[data-key="mode-pc-mypc"].pending').count(), 1);
  assert.match(await page.locator('[data-key="hint:enforcer-Gaming PC"]').innerText(), /at its last report/);
  // A copy the controller got after the reply replaces it.
  seenAt = new Date(Date.now() + 60000).toISOString();
  await refresh();
  assert.equal(await page.locator('[data-key="mode-pc-mypc"].pending').count(), 0);
});

test("the fleet line leaves out a host not heard from lately", async (t) => {
  const { page } = await open(t, "#overview");
  const st = await (await page.request.get(fixture + "/api/state")).json();
  const pc = st.machines.find((m) => m.id === "pc").host;
  const line = await page.locator(".fleet-line").innerText();
  assert.ok(line.startsWith(pc.cpus + " CPUs and " + pc.memTotal / 2 ** 30 + ".0 GiB in all"), line);
});

test("a box past its expiry reads expired once, with when", async (t) => {
  const page = await browser.newPage();
  t.after(() => page.close());
  await page.route("**/api/state", async (route) => {
    const st = await (await route.fetch()).json();
    const b = st.boxes.find((b) => b.machine === "studio");
    b.expiresAt = new Date(Date.parse(st.now) - 3 * 3600000).toISOString();
    await route.fulfill({ json: st });
  });
  await page.goto(fixture + "/#fleet/studio");
  const expiry = page.locator('[data-key="hint:box-sparrow-ml-expiry"]');
  await expiry.waitFor();
  assert.equal(await expiry.innerText(), "expired 3h ago");
  assert.match(await expiry.getAttribute("data-tip"), /^Due to be deleted /);
});

test("a stale host's card says its tray as at its last report", async (t) => {
  const { page } = await open(t, "#fleet/studio");
  const line = page.locator('[data-key="hint:enforcer-Studio PC"]');
  assert.match(await line.innerText(), /^tray running at its last report, \d+m ago$/i);
  assert.equal(await line.locator(".dot-off").count(), 1);
});

test("a stale host whose tray was down says so in its line and its tip", async (t) => {
  const page = await browser.newPage();
  t.after(() => page.close());
  await page.route("**/api/state", async (route) => {
    const st = await (await route.fetch()).json();
    const m = st.machines.find((m) => m.id === "studio");
    m.trayLastSeen = new Date(Date.parse(m.seenAt) - 10 * 60000).toISOString();
    await route.fulfill({ json: st });
  });
  await page.goto(fixture + "/#overview");
  const row = page.locator('[data-key="host-studio"]');
  await row.waitFor();
  assert.match(await row.innerText(), /Nothing enforcing/);
  assert.match(await row.getAttribute("data-tip"), /At its last report nothing applied the mode/);
});

test("a first load the controller refuses says why, not that the PC is unreachable", async (t) => {
  const page = await browser.newPage();
  t.after(() => page.close());
  await page.route("**/api/state", (route) => route.fulfill({ status: 503, json: { error: "not_configured", message: "Access isn't configured." } }));
  await page.goto(fixture + "/#overview");
  await page.getByText("Sign-in isn't set up").waitFor();
  assert.equal(await page.getByText("PC unreachable").count(), 0);
  await page.route("**/api/state", (route) => route.fulfill({ status: 403, json: { error: "forbidden", message: "Not an owner." } }));
  await page.getByRole("button", { name: "Try now" }).click();
  await page.getByText("Not let in").waitFor();
  assert.match(await page.locator(".empty").innerText(), /Not an owner\./);
});

test("history and logs are on the PC's dashboard", async (t) => {
  const { page, asked } = await open(t, "#history");
  await page.getByText("History is on the PC's dashboard").waitFor();
  const st = await (await page.request.get(fixture + "/api/state")).json();
  const job = st.jobs.find((j) => j.machine === "studio");
  await page.goto(fixture + "/#jobs/" + encodeURIComponent(job.key));
  await page.getByText(/The whole log is on the PC's dashboard/).waitFor();
  assert.ok(!asked.some((p) => p.startsWith("/api/history") || p.endsWith("/log")), asked.join(" "));
});

// A 409 that lists a job with a very long command is over the controller's limit, and comes back as
// the start of its text (boxd's resultBody): no code, no message.
for (const known of [true, false])
  test(`a busy box is deleted once confirmed though boxd's refusal comes cut off, with its job ${known ? "" : "not "}on the page`, async (t) => {
    const page = await browser.newPage();
    page.setDefaultTimeout(8000);
    t.after(() => page.close());
    const state = await (await page.request.get(fixture + "/api/state")).json();
    const box = state.boxes.find((b) => b.machine === "pc" && state.jobs.some((j) => j.state === "running" && j.boxUid === b.uid));
    await page.route("**/api/state", async (route) => {
      const st = await (await route.fetch()).json();
      if (!known) st.jobs = st.jobs.filter((j) => j.boxUid !== box.uid);
      await route.fulfill({ json: st });
    });
    await page.route("**/api/commands/*", async (route) => {
      const c = await (await route.fetch()).json();
      if (c.result?.status === 409) c.result.body = JSON.stringify(c.result.body).slice(0, -1);
      await route.fulfill({ json: c });
    });
    const posts = [];
    page.on("request", (r) => r.url().endsWith("/delete") && posts.push(r.postDataJSON()));
    await page.goto(fixture + "/#boxes");
    const del = page.locator(`[data-key="del-pc/${box.name}"]`);
    await del.click();
    if (!known) {
      await page.locator(".toast.bad").filter({ hasText: "Click Delete again to confirm" }).waitFor();
      await del.click();
    }
    await page.getByRole("alertdialog").getByRole("button", { name: "Delete box" }).click();
    await del.waitFor({ state: "detached" });
    assert.deepEqual(posts.at(-1), { createdAt: box.createdAt, confirmed: true });
  });
