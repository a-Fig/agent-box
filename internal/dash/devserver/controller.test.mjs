// The page as the fleet controller serves it on Cloudflare (docs/dashboard-cloud.md, phase A).
// Start the devserver with -scenario controller -still, make playwright-core available on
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
  page.on("request", (r) => r.url().includes("/api/") && asked.push(new URL(r.url()).pathname));
  await page.goto(fixture + "/" + hash);
  await page.locator(".source-line").waitFor();
  return { page, asked };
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

test("controls are shown disabled, and say why", async (t) => {
  const { page, asked } = await open(t, "#fleet/studio");
  const full = page.locator('[data-key="mode-studio-full"]');
  assert.equal(await full.getAttribute("aria-disabled"), "true");
  assert.equal(await full.getAttribute("aria-description"), "Controls arrive with the next release.");
  await full.click({ force: true });
  await page.waitForTimeout(200);
  assert.equal(await page.locator(".scrim").count(), 0);
  assert.ok(!asked.some((p) => p === "/api/mode"));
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
