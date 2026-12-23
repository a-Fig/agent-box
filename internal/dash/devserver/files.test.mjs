// A job's files on its page (#461). Run as host.test.mjs says: the devserver with -scenario
// headless -still, whose job on lantern has the devserver's stand-in checkout.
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

async function jobPage(t, arrange = () => {}) {
  const page = await browser.newPage({ acceptDownloads: true });
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  const job = state.jobs.find((j) => j.box === "lantern");
  arrange(state, page);
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.goto(fixture + "/#jobs/" + encodeURIComponent(job.key));
  await page.getByRole("heading", { name: "Files" }).waitFor();
  return { page, job };
}

test("Files stays folded until asked, then walks the checkout and downloads a file", async (t) => {
  const asked = [];
  const { page } = await jobPage(t, (state, page) => page.on("request", (r) => r.url().includes("/files?") && asked.push(new URL(r.url()).searchParams.get("path"))));
  assert.deepEqual(asked, []);
  await page.getByRole("button", { name: "Browse files" }).click();
  const list = page.locator(".file-list");
  // Folders first, then files by name; a link can't be downloaded.
  await list.getByRole("button", { name: "cmd" }).waitFor();
  const names = await list.locator(".file-name").allTextContents();
  assert.deepEqual(names, ["cmd", "coverage", ".keep", "go.mod", "latest", "README.md"]);
  await list.getByRole("link", { name: /\.keep/ }).getByText("0 B").waitFor();
  assert.equal(await list.getByRole("link", { name: /latest/ }).count(), 0);

  await list.getByRole("button", { name: "coverage" }).click();
  await list.getByRole("button", { name: "html" }).click();
  await list.getByRole("link", { name: /index\.html/ }).getByText("1.1 MB").waitFor();
  await page.getByRole("navigation", { name: "Folder" }).getByText("html", { exact: true }).waitFor();
  assert.deepEqual(asked, ["", "coverage", "coverage/html"]);

  const [download] = await Promise.all([page.waitForEvent("download"), list.getByRole("link", { name: /index\.html/ }).click()]);
  assert.equal(download.suggestedFilename(), "index.html");

  // The crumb goes back up.
  await page.getByRole("navigation", { name: "Folder" }).getByRole("button", { name: "coverage" }).click();
  await list.getByRole("link", { name: /coverage\.out/ }).waitFor();
  await page.getByRole("button", { name: "Hide" }).click();
  await page.getByRole("button", { name: "Browse files" }).waitFor();
});

test("a box that can't be read says why, and Try again asks again", async (t) => {
  const { page } = await jobPage(t);
  let fail = true;
  await page.route("**/files?*", (route) => (fail ? route.fulfill({ status: 409, json: { error: "a later job, lantern.2, replaced this job's checkout, so its files are gone", code: "replaced" } }) : route.continue()));
  await page.getByRole("button", { name: "Browse files" }).click();
  await page.getByRole("alert").getByText("replaced this job's checkout", { exact: false }).waitFor();
  fail = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await page.locator(".file-list").getByRole("button", { name: "cmd" }).waitFor();
});

// goneJob opens a finished job whose box is gone, with log answering its log requests.
async function goneJob(t, log) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  const job = state.jobs.find((j) => j.box === "lantern");
  Object.assign(job, { state: "done", exit: 0, endedAt: state.now, tail: "the last line\n" });
  state.boxes = state.boxes.filter((b) => b.name !== "lantern");
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.route("**/log?offset=*", (route) => log(route, Number(new URL(route.request().url()).searchParams.get("offset"))));
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.goto(fixture + "/#jobs/" + encodeURIComponent(job.key));
  return page;
}

test("a job whose box is gone shows the whole log boxd kept", async (t) => {
  const page = await goneJob(t, (route, offset) => route.fulfill({ json: offset === 0 ? { offset: 11, data: "first line\n", eof: false, stopped: true, logBytes: 25 } : { offset: 25, data: "the last line\n", eof: true, stopped: true, logBytes: 25 } }));
  await page.getByText("The whole log", { exact: true }).waitFor();
  assert.equal(await page.getByLabel("Log", { exact: true }).textContent(), "first line\nthe last line\n");
});

test("a kept log that lost its start says so", async (t) => {
  const page = await goneJob(t, (route) => route.fulfill({ json: { offset: 17 << 20, data: "the last line\n", eof: true, stopped: true, logBytes: 17 << 20 } }));
  await page.getByText("The end of the log", { exact: false }).waitFor();
});

test("a job whose log boxd no longer has shows its tail", async (t) => {
  const page = await goneJob(t, (route) => route.fulfill({ status: 404, json: { error: "the job's box is gone", code: "not-found" } }));
  await page.getByText("boxd has no copy of the log", { exact: false }).waitFor();
  assert.equal(await page.getByLabel("Log", { exact: true }).textContent(), "the last line\n");
});

test("a job whose box is gone has no Files section", async (t) => {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  const job = state.jobs.find((j) => j.box === "lantern");
  state.boxes = state.boxes.filter((b) => b.name !== "lantern");
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  // The stream would send the box again: keep to this state.
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.goto(fixture + "/#jobs/" + encodeURIComponent(job.key));
  await page.getByRole("heading", { name: "Details" }).waitFor();
  assert.equal(await page.getByRole("heading", { name: "Files" }).count(), 0);
});
