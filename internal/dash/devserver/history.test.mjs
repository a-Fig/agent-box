// History's "How long jobs take" box plot. Run as host.test.mjs says:
// the devserver with -scenario week -still, playwright-core on NODE_PATH,
// then node --test internal/dash/devserver/history.test.mjs.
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

async function historyPage(t, { viewport = { width: 1100, height: 800 }, arrange = null } = {}) {
  const page = await browser.newPage({ viewport });
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  if (arrange) {
    const hist = await (await page.request.get(fixture + "/api/history?range=day")).json();
    arrange(hist);
    await page.route("**/api/history*", (route) => route.fulfill({ json: hist }));
  }
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.goto(fixture + "/#history");
  await page.getByRole("heading", { name: "How long jobs take", exact: true }).waitFor();
  return { page, errors };
}

function runCard(page) {
  return page.locator(".chart").filter({ has: page.getByRole("heading", { name: "How long jobs take", exact: true }) });
}

test("renders a log-scale box plot with numeric labels and switches between splits and scales", async (t) => {
  const { page, errors } = await historyPage(t);
  await page.getByRole("radio", { name: "Week" }).click();
  const card = runCard(page);
  const svg = card.locator("svg.bp-plot");
  await svg.waitFor();

  assert.equal(await card.getByRole("button", { name: "Log" }).getAttribute("aria-pressed"), "true");
  assert.equal(await card.getByRole("button", { name: "Linear" }).getAttribute("aria-pressed"), "false");

  // Switch to Size: All jobs + small, medium, large, gpu.
  await card.getByRole("button", { name: "Size" }).click();
  assert.deepEqual(await svg.locator(".bp-name").allTextContents(), ["All jobs", "small", "medium", "large", "gpu"]);
  // Every row has a bold p50 median label.
  assert.equal(await svg.locator(".bp-med-lbl").count(), 5);
  // Log scale starts above 0.
  const logTicks = await svg.locator(".bp-tick").allTextContents();
  assert.ok(logTicks.length >= 3 && logTicks[0] !== "0", "expected positive log ticks, got " + JSON.stringify(logTicks));

  // Hovering a row shows all exact percentiles in the tooltip.
  const mediumHit = svg.locator("rect.hit").nth(2);
  await mediumHit.hover();
  const tipText = await page.locator(".tip").textContent();
  assert.match(tipText, /medium · \d+ jobs/);
  assert.match(tipText, /p50 \(median\):/);
  assert.match(tipText, /p25–p75:/);
  assert.match(tipText, /p10–p90:/);

  // Switch to Linear: axis starts at 0 and keeps every row.
  await card.getByRole("button", { name: "Linear" }).click();
  assert.equal(await card.getByRole("button", { name: "Linear" }).getAttribute("aria-pressed"), "true");
  const linTicks = await svg.locator(".bp-tick").allTextContents();
  assert.equal(linTicks[0], "0");
  assert.equal(await svg.locator(".bp-med-lbl").count(), 5);
  assert.deepEqual(errors, []);
});

test("handles single-job groups, zero-second jobs on log scale, and missing quartiles gracefully", async (t) => {
  const { page, errors } = await historyPage(t, {
    arrange: (hist) => {
      hist.runTimes = {
        all: { jobs: 120, mean: 154, p10: 0, p50: 65, p90: 546, p99: 1092, max: 1529 },
        byResult: {
          pass: { jobs: 119, mean: 155, p10: 25, p50: 65, p90: 546, p99: 1092, max: 1529 },
          fail: { jobs: 1, mean: 42, p10: 42, p50: 42, p90: 42, p99: 42, max: 42 },
        },
        bySize: {},
        byRepo: {},
        byKind: {},
      };
    },
  });
  const card = runCard(page);
  const svg = card.locator("svg.bp-plot");
  await svg.waitFor();
  assert.deepEqual(await svg.locator(".bp-name").allTextContents(), ["All jobs", "Passed", "Failed"]);
  // No NaN coordinates anywhere in the SVG even with p10 = 0 on log scale.
  const html = await svg.evaluate((el) => el.outerHTML);
  assert.equal(html.includes("NaN"), false);
  // Single-job Failed row shows only its single duration in its tooltip.
  await svg.locator("rect.hit").nth(2).hover();
  assert.equal(await page.locator(".tip").textContent(), "Failed · 1 job\n42s");
  // Without p25/p75, the IQR legend entry is omitted.
  assert.equal(await card.locator(".bp-legend").getByText("p25–p75").count(), 0);
  assert.deepEqual(errors, []);
});

test("stacks row labels cleanly on phone viewports without horizontal overflow", async (t) => {
  const { page, errors } = await historyPage(t, { viewport: { width: 390, height: 844 } });
  const card = runCard(page);
  const svg = card.locator("svg.bp-plot");
  await svg.waitFor();
  const box = await svg.boundingBox();
  assert.ok(box.width <= 390, "expected plot width <= 390, got " + box.width);
  assert.equal(await svg.locator(".bp-head").count(), 0);
  assert.deepEqual(errors, []);
});
