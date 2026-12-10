// Publishing and closing a box's port from its row on Boxes (#460). Run as host.test.mjs says: the
// devserver with -scenario headless -still, whose lantern box publishes nothing at the start. The
// test closes what it publishes, so it can run again against the same devserver.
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

test("a box's row publishes a port after asking which, and closes it", async (t) => {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const posts = [];
  page.on("request", (r) => r.method() === "POST" && r.url().endsWith("/api/boxes/lantern/port") && posts.push(r.postDataJSON().port));
  await page.goto(fixture + "/#boxes");
  await page.locator(".box-toggle").first().click();
  const detail = page.locator("#box-detail-lantern");
  await detail.getByText("None. A port of this box", { exact: false }).waitFor();

  await detail.getByRole("button", { name: "Publish a port" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("heading", { name: "Publish a port of lantern" }).waitFor();
  // Escape leaves it as it was.
  await page.keyboard.press("Escape");
  assert.equal(await dialog.count(), 0);

  await detail.getByRole("button", { name: "Publish a port" }).click();
  const input = dialog.getByRole("textbox", { name: "Port in the box" });
  for (const bad of ["80000", "abc", "0"]) {
    await input.fill(bad);
    await dialog.getByRole("button", { name: "Publish" }).click();
    await dialog.getByRole("alert").getByText("A port is a number from 1 to 65535.").waitFor();
  }
  assert.deepEqual(posts, []);
  await input.fill("5173");
  await input.press("Enter");

  await detail.getByText("Port 5173 answers at", { exact: false }).waitFor();
  const link = detail.getByRole("link", { name: /^https:\/\/127\.0\.0\.1:78\d\d\/$/ });
  assert.equal(await link.getAttribute("target"), "_blank");
  await page.locator('[data-key="hint:box-lantern-port"]', { hasText: "port 5173 published" }).waitFor();

  await detail.getByRole("button", { name: "Close" }).click();
  await detail.getByText("None. A port of this box", { exact: false }).waitFor();
  assert.equal(await page.locator('[data-key="hint:box-lantern-port"]').count(), 0);
  assert.deepEqual(posts, [5173, 0]);
});
