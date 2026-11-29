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

test("a control the controller doesn't carry is disabled, and says why", async (t) => {
  const { page, posts } = await open(t, "#fleet/pc");
  const check = page.locator('[data-key="check-updates-pc"]');
  assert.equal(await check.getAttribute("aria-disabled"), "true");
  assert.match(await check.getAttribute("aria-description"), /on the PC's own dashboard/);
  await check.click({ force: true });
  await page.waitForTimeout(200);
  assert.deepEqual(posts, []);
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
