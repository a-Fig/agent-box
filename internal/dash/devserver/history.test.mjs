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
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  if (arrange) {
    const hist = await (await page.request.get(fixture + "/api/history?range=day")).json();
    arrange(hist);
    await page.route("**/api/history*", (route) => route.fulfill({ json: hist }));
  }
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

  await card.locator('[data-key="run-scale-log"][aria-pressed="true"]').waitFor();
  assert.equal(await card.getByRole("button", { name: "Linear" }).getAttribute("aria-pressed"), "false");

  // Switch to Size: All jobs + small, medium, large, gpu.
  await card.getByRole("button", { name: "Size" }).click();
  await card.locator('[data-key="run-by-bySize"][aria-pressed="true"]').waitFor();
  assert.deepEqual(await svg.locator(".bp-name").allTextContents(), ["All jobs", "small", "medium", "large", "gpu"]);
  assert.equal(await svg.locator(".bp-med-lbl").count(), 5);
  const logTicks = await svg.locator(".bp-tick").allTextContents();
  assert.ok(logTicks.length >= 3 && logTicks[0] !== "0", "expected positive log ticks, got " + JSON.stringify(logTicks));

  // Hovering a row shows all exact percentiles in the tooltip.
  await svg.locator('[data-key="run-row-bySize-medium"]').hover({ position: { x: 20, y: 20 } });
  const tipText = await page.locator(".tip").textContent();
  assert.match(tipText, /medium · \d+ jobs/);
  assert.match(tipText, /p50 \(median\):/);
  assert.match(tipText, /p25–p75:/);
  assert.match(tipText, /p10–p90:/);

  // Switch to Linear and wait for the animation-frame redraw.
  await card.getByRole("button", { name: "Linear" }).click();
  await card.locator('[data-key="run-scale-linear"][aria-pressed="true"]').waitFor();
  const linTicks = await svg.locator(".bp-tick").allTextContents();
  assert.equal(linTicks[0], "0");
  assert.equal(await svg.locator(".bp-med-lbl").count(), 5);

  // Switch to Table view: shows the original columns, hides the scale toggle, and preserves scroll-region focus on resize.
  await card.getByRole("button", { name: "Table" }).click();
  await card.locator('[data-key="run-view-table"][aria-pressed="true"]').waitFor();
  assert.equal(await card.locator(".figures table").count(), 1);
  assert.equal(await card.locator('[data-key="run-scale-log"]').count(), 0);
  assert.deepEqual(await card.locator(".figures tbody th").allTextContents(), ["All jobs", "small", "medium", "large", "gpu"]);
  await card.locator('[data-key="figures-Run times"]').focus();
  await page.setViewportSize({ width: 900, height: 800 });
  await page.waitForTimeout(100);
  assert.equal(await page.evaluate(() => document.activeElement?.dataset?.key), "figures-Run times");

  // Switch back to Box plot: restores the SVG and scale toggle, with a visible gap between median bar and mean pointer.
  await card.getByRole("button", { name: "Box plot" }).click();
  await card.locator('[data-key="run-view-plot"][aria-pressed="true"]').waitFor();
  await svg.waitFor();
  assert.equal(await card.locator('[data-key="run-scale-linear"][aria-pressed="true"]').count(), 1);
  const meanClear = await svg.evaluate((el) => {
    const med = el.querySelector("line.bp-med");
    const mean = el.querySelector("polygon.bp-mean");
    return mean.getBoundingClientRect().top > med.getBoundingClientRect().bottom;
  });
  assert.equal(meanClear, true, "expected visible vertical gap between median bar and average pointer");
  assert.deepEqual(errors, []);
});

test("places 0s on its own tick on log scale, and keeps tied-percentile means and p99 dots visible", async (t) => {
  const { page, errors } = await historyPage(t, {
    arrange: (hist) => {
      hist.runTimes = {
        all: { jobs: 201, mean: 110, min: 0, p1: 0, p10: 0, p25: 30, p50: 65, p75: 120, p90: 546, p99: 546, max: 1529 },
        byResult: {
          pass: { jobs: 100, mean: 110, min: 10, p1: 10, p10: 10, p25: 10, p50: 10, p75: 10, p90: 10, p99: 10, max: 10000 },
          fail: { jobs: 100, mean: 300, min: 20, p1: 20, p10: 20, p25: 50, p50: 100, p75: 400, p90: 546, p99: 546, max: 546 },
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

  // No NaN coordinates anywhere in the SVG.
  assert.equal(await svg.evaluate((el) => el.outerHTML.includes("NaN")), false);

  // Zero gets its own leftmost "0" tick, strictly left of the first positive tick, and the 0s whisker lands on it.
  const tickInfo = await svg.locator(".bp-tick").evaluateAll((els) => els.map((e) => ({ text: e.textContent, x: Number(e.getAttribute("x")) })));
  assert.equal(tickInfo[0].text, "0");
  assert.ok(tickInfo[1].x > tickInfo[0].x + 20, "first positive tick should sit strictly right of 0");
  const zeroCapX = await svg.evaluate(() => {
    // The first row's (All jobs) first non-axis/non-rail line is the p10..p25 whisker, starting at x(0).
    const lines = [...document.querySelectorAll("svg.bp-plot line:not(.axis):not(.bp-sep):not(.bp-rail):not(.bp-med)")];
    return Number(lines[0].getAttribute("x1"));
  });
  assert.ok(Math.abs(zeroCapX - tickInfo[0].x) < 0.5, `expected 0s whisker at ${tickInfo[0].x}, got ${zeroCapX}`);

  // Tied percentiles (pass: p10..p99 == 10s) with mean == 110s still show the average diamond strictly right of p50.
  const passMean = await svg.evaluate(() => {
    const diamonds = [...document.querySelectorAll("svg.bp-plot polygon.bp-mean")];
    // 3 rows: All jobs, Passed (tied with mean 110), Failed -> all 3 should render a mean diamond.
    const passPts = diamonds[1].getAttribute("points").split(" ")[0].split(",");
    return { count: diamonds.length, x: Number(passPts[0]) };
  });
  assert.equal(passMean.count, 3);
  assert.ok(passMean.x > tickInfo[1].x, "mean diamond at 110s should sit right of 10s");

  // p99 == p90 on Failed (100 jobs) still renders its filled p99 dot.
  assert.equal(await svg.locator("circle.bp-p99").count(), 2);
  // A row whose percentiles all tie still gives its average on hover.
  await svg.locator('[data-key="run-row-byResult-pass:avg"]').hover();
  assert.match(await page.locator(".tip").textContent(), /Average: 1m 50s$/);
  assert.deepEqual(errors, []);
});

test("marks the low end with p1, or min under 100 jobs, and explains both in the key", async (t) => {
  const { page, errors } = await historyPage(t, {
    arrange: (hist) => {
      hist.runTimes = {
        all: { jobs: 150, mean: 480, min: 20, p1: 30, p10: 140, p25: 250, p50: 390, p75: 660, p90: 840, p99: 1840, max: 2100 },
        byResult: {
          pass: { jobs: 130, mean: 420, min: 20, p1: 30, p10: 150, p25: 260, p50: 380, p75: 600, p90: 800, p99: 1700, max: 2100 },
          fail: { jobs: 20, mean: 600, min: 60, p1: 60, p10: 90, p25: 200, p50: 500, p75: 800, p90: 1000, p99: 1200, max: 1200 },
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

  assert.equal(await svg.locator("circle.bp-p1").count(), 2);
  assert.equal(await svg.locator("circle.bp-min").count(), 1);
  // Only the ends and the median carry a figure on the plot, without a p1/min/p99/max prefix.
  assert.deepEqual(await svg.locator(".bp-head-lbl").allTextContents(), ["30s", "30s", "1m 00s"]);
  assert.deepEqual(await svg.locator(".bp-tail-lbl").allTextContents(), ["30m 40s", "28m 20s", "20m 00s"]);
  assert.equal(await svg.locator(".bp-lbl:not(.bp-head-lbl):not(.bp-tail-lbl)").count(), 0);
  // The low-end dot sits left of the p10 whisker cap.
  const order = await svg.evaluate((el) => {
    const dot = el.querySelector("circle.bp-p1");
    const lbl = el.querySelector(".bp-head-lbl");
    return { dot: Number(dot.getAttribute("cx")), lbl: lbl.getBBox().x + lbl.getBBox().width };
  });
  assert.ok(order.lbl < order.dot, "the p1 label should sit left of its dot");
  // p10 moves above the row when p1/min takes the left, and never overlaps the median label.
  const overlap = await svg.evaluate((el) => {
    const boxes = [...el.querySelectorAll(".bp-lbl, .bp-med-lbl")].map((t) => t.getBBox());
    return boxes.some((a, i) => boxes.some((b, j) => i < j && a.x < b.x + b.width && b.x < a.x + a.width && a.y < b.y + b.height && b.y < a.y + a.height));
  });
  assert.equal(overlap, false);
  const key = await card.locator(".bp-legend > span").allTextContents();
  assert.ok(key.includes("p1") && key.includes("min (<100)"), "key: " + JSON.stringify(key));
  assert.ok(key.indexOf("p1") < key.indexOf("p99"), "p1 should come before p99 in the key");

  await svg.locator('[data-key="run-row-byResult-pass"]').hover({ position: { x: 20, y: 20 } });
  assert.match(await page.locator(".tip").textContent(), /p1: 30s · min: 20s/);
  await svg.locator('[data-key="run-row-byResult-fail"]').hover({ position: { x: 20, y: 20 } });
  assert.match(await page.locator(".tip").textContent(), /min: 1m 00s \(under 100 jobs for p1\)/);

  // Each part of the plot shows its own figures on hover.
  const partTip = async (k) => {
    await svg.locator(`[data-key="run-row-byResult-pass:${k}"]`).hover();
    return page.locator(".tip").textContent();
  };
  assert.match(await partTip("box"), /Passed · 130 jobs\s*p25: 4m 20s · p75: 10m 00s\s*p50 \(median\): 6m 20s/);
  assert.match(await partTip("p10"), /p10: 2m 30s$/);
  assert.match(await partTip("p90"), /p90: 13m 20s$/);
  assert.match(await partTip("low"), /p1: 30s · min: 20s$/);
  assert.match(await partTip("high"), /p99: 28m 20s · max: 35m 00s$/);
  assert.match(await partTip("avg"), /Average: 7m 00s$/);
  // The arrow keys move along a row's parts.
  // The arrow keys move along a row's parts left to right (the average sits under the box), and
  // up and down to the part below or above, not to the whole row.
  await svg.locator('[data-key="run-row-byResult-pass:box"]').focus();
  const focused = () => page.evaluate(() => document.activeElement?.dataset?.key);
  await page.keyboard.press("ArrowRight");
  assert.equal(await focused(), "run-row-byResult-pass:avg");
  await page.keyboard.press("ArrowRight");
  assert.equal(await focused(), "run-row-byResult-pass:p90");
  await page.keyboard.press("ArrowLeft");
  await page.keyboard.press("ArrowLeft");
  await page.keyboard.press("ArrowUp");
  assert.match(await focused(), /^run-row-all:/);
  assert.deepEqual(errors, []);
});

test("redraws on narrow resize while keeping keyboard focus and prevents label overlap", async (t) => {
  const wideName = "W".repeat(24);
  const onesName = "1".repeat(48);
  const { page, errors } = await historyPage(t, {
    viewport: { width: 550, height: 844 },
    arrange: (hist) => {
      hist.runTimes = {
        all: { jobs: 255, mean: 43200, min: 30, p1: 45, p10: 60, p25: 600, p50: 3600, p75: 28800, p90: 86429, p99: 86459, max: 86459 },
        byResult: {},
        bySize: {},
        byRepo: {
          [wideName]: { jobs: 111, mean: 43200, min: 30, p1: 45, p10: 60, p25: 600, p50: 3600, p75: 28800, p90: 86429, p99: 86459, max: 86459 },
          [onesName]: { jobs: 111, mean: 300, min: 30, p1: 45, p10: 60, p25: 120, p50: 240, p75: 400, p90: 600, p99: 900, max: 900 },
          constructor: { jobs: 15, mean: 120, min: 10, p1: 10, p10: 30, p25: 60, p50: 100, p75: 180, p90: 240, p99: 300, max: 300 },
          all: { jobs: 10, mean: 90, min: 10, p1: 10, p10: 20, p25: 40, p50: 80, p75: 120, p90: 180, p99: 210, max: 210 },
        },
        byKind: {},
      };
    },
  });
  const card = runCard(page);
  await card.getByRole("button", { name: "Repo" }).click();
  await card.locator('[data-key="run-by-byRepo"][aria-pressed="true"]').waitFor();
  const svg = card.locator("svg.bp-plot");
  const initialW = await svg.evaluate((el) => Number(el.getAttribute("viewBox").split(" ")[2]));
  assert.ok((await svg.locator(".bp-name").allTextContents()).includes("constructor"));

  // Focus the repo named "all" (not the aggregate "All jobs" row), then resize from 550px to 320px.
  const targetKey = "run-row-byRepo-all";
  await svg.locator(`[data-key="${targetKey}"]`).focus();
  await page.setViewportSize({ width: 320, height: 844 });
  await page.waitForFunction(
    (prevW) => {
      const vb = document.querySelector("svg.bp-plot")?.getAttribute("viewBox");
      return vb && Number(vb.split(" ")[2]) < prevW;
    },
    initialW,
  );
  // Keyboard focus stays on the repo row "all", not the aggregate "All jobs" row.
  assert.equal(await page.evaluate(() => document.activeElement?.dataset?.key), targetKey);

  // Every text element in the SVG stays inside the SVG's horizontal bounds, and row names don't overlap job counts.
  const bounds = await svg.evaluate((el) => {
    const sr = el.getBoundingClientRect();
    const out = [];
    for (const txt of el.querySelectorAll("text")) {
      const r = txt.getBoundingClientRect();
      if (r.left < sr.left - 1 || r.right > sr.right + 1) out.push({ text: txt.textContent, left: r.left - sr.left, right: r.right - sr.right });
    }
    const overlaps = [];
    const names = [...el.querySelectorAll("text.bp-name")];
    const jobs = [...el.querySelectorAll("text.bp-jobs")];
    for (let i = 0; i < names.length; i++) {
      const nr = names[i].getBoundingClientRect();
      const jr = jobs[i].getBoundingClientRect();
      if (nr.right > jr.left - 2) overlaps.push({ name: names[i].textContent, gap: jr.left - nr.right });
    }
    return { out, overlaps };
  });
  assert.deepEqual(bounds.out, [], "labels overflowed SVG bounds: " + JSON.stringify(bounds.out));
  assert.deepEqual(bounds.overlaps, [], "row names overlapped job counts: " + JSON.stringify(bounds.overlaps));

  // Tooltip wraps long unbroken repo names.
  await svg.locator(`[data-key="run-row-byRepo-${wideName}"]`).hover({ position: { x: 20, y: 20 } });
  assert.equal(await page.locator(".tip").evaluate((el) => el.scrollWidth > el.clientWidth + 1), false);
  assert.deepEqual(errors, []);
});

test("a chart's jobs open as the PC's own, which are the ones it counts", async (t) => {
  const { page } = await historyPage(t);
  const { machines } = await (await page.request.get(fixture + "/api/state")).json();
  const busiest = page.locator(".chart").filter({ has: page.getByRole("heading", { name: "Busiest repos", exact: true }) });
  const href = await busiest.locator("a.hbar").first().getAttribute("href");
  assert.equal(new URLSearchParams(href.split("?")[1]).get("machine"), machines[0].id);
});

test("shows where the time goes by phase", async (t) => {
  const { page, errors } = await historyPage(t);
  await page.getByRole("radio", { name: "Week" }).click();
  const card = page.locator(".chart").filter({ has: page.getByRole("heading", { name: "Where the time goes", exact: true }) });
  await card.getByRole("rowheader", { name: "Command" }).waitFor();
  assert.deepEqual(await card.locator("tbody th").allTextContents(), ["Queue", "New box", "Stopped box", "Reused box", "Running box", "Send", "Wait for checkout", "Check out", "Command"]);
  assert.deepEqual(errors, []);
});
