// A computer asking to use the host, and the ones that may (#757). Run as host.test.mjs says: the
// devserver with -scenario asking -still. It answers both requests, so it needs a fresh devserver.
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

test("the owner approves one computer, refuses another, and removes one", async (t) => {
  const page = await browser.newPage();
  page.setDefaultTimeout(9000);
  t.after(() => page.close());
  await page.goto(fixture + "/#overview");
  const ask = (name) => page.locator(".ask", { hasText: name });
  await ask("studio-laptop").getByText("4821").waitFor();
  await ask("travel-laptop").getByText("1377").waitFor();

  // The host's page has them too, and the computers that may use it.
  await page.goto(fixture + "/#fleet/pc");
  const row = (name) => page.locator(".section", { hasText: "Computers that may use it" }).locator(".row", { hasText: name });
  await row("dev-laptop").waitFor();
  assert.equal(await ask("studio-laptop").count(), 1);

  await ask("studio-laptop").getByRole("button", { name: "Approve" }).click();
  await page.getByText("studio-laptop may use build-server now.").waitFor();
  assert.equal(await ask("studio-laptop").count(), 0);
  await ask("travel-laptop").getByRole("button", { name: "Refuse" }).click();
  await ask("travel-laptop").waitFor({ state: "detached" });

  // The list is read again on its own once the new one has connected.
  await row("studio-laptop").waitFor();
  assert.equal(await row("travel-laptop").count(), 0);

  await row("dev-laptop").getByRole("button", { name: "Remove dev-laptop" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Keep it" }).click();
  assert.equal(await row("dev-laptop").count(), 1);
  await row("dev-laptop").getByRole("button", { name: "Remove dev-laptop" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Remove" }).click();
  await row("dev-laptop").waitFor({ state: "detached" });
  assert.equal(await row("studio-laptop").count(), 1);
});
