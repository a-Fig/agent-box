// Connections and the sidebar while box app asks each host how it is: every host is there at once,
// and each fills in as it answers, so a slow one holds up no other. Run as host.test.mjs says: the
// devserver with -scenario headless -still.
import assert from "node:assert/strict";
import path from "node:path";
import { createRequire } from "node:module";
import { after, before, test } from "node:test";

const { chromium } = createRequire(import.meta.url)("playwright-core");
const fixture = process.env.DASH_FIXTURE_URL || "http://127.0.0.1:7767";
const shots = process.env.SHOTS_DIR; // where to save pictures, when set
let browser;

before(async () => {
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
});
after(() => browser?.close());

const kinds = [
  { id: "pc", label: "PC", about: "A Windows PC.", setup: "provision/", removable: true, options: [{ flag: "role", label: "Role", type: "text", about: "When it runs." }] },
  { id: "modal", label: "Modal", about: "Cloud runs on Modal.", setup: "box setup modal", removable: true, options: [{ flag: "cap", label: "Monthly cap", type: "number", about: "Runs stop here." }] },
  { id: "daytona", label: "Daytona", about: "Cloud runs on Daytona.", setup: "box setup daytona", removable: true },
  { id: "cloudflare", label: "Fleet controller", about: "A free Cloudflare Worker.", setup: "box setup cloudflare", once: true, slot: "manager" },
];
const row = (name, kind, more) => ({ id: name, name, kind, state: "checking", line: "", where: name + ".example", values: { priority: "0" }, ...more });
const waiting = [row("pc", "pc"), row("modal", "modal"), row("daytona", "daytona"), { name: "controller", kind: "cloudflare", state: "checking", line: "", where: "https://controller.example.workers.dev" }];
const order = { hosts: { pc: 1, modal: -1, daytona: -1 } };
const answers = {
  pc: row("pc", "pc", { state: "ok", line: "Shared · room for 2 medium" }),
  modal: row("modal", "modal", { state: "ok", line: "0 of 4 running · ~$3.16 of $25.00 this month", values: { priority: "-2", cap: "25" } }),
  daytona: row("daytona", "daytona", { state: "ok", line: "0 of 4 running · ~$0.17 of $25.00 this month" }),
  fleet: { controller: { ...waiting[3], state: "ok", line: "On Cloudflare · 2,412 of 100,000 requests today" }, order: { ...order, by: "owner", at: "2026-12-10T09:00:00Z" }, kinds },
};

// box app's window at hash. Its box answers hosts and agents at once; every other question waits
// until the test calls say(name, answer), with name the host asked, or the op when it is no probe.
// cloud is boxd's own reports.
async function open(t, hash, cloud = [], hosts = { kinds, connections: waiting, order: { ...order, cached: true }, config: "C:\\Users\\you\\agent-box" }) {
  const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, deviceScaleFactor: 2 });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  t.after(async () => {
    await page.close();
    assert.deepEqual(errors, []);
  });
  const asked = [];
  const box = { hosts };
  await page.exposeFunction("fixtureAnswer", (op, arg) => {
    if (op === "hosts") return box.hosts;
    if (op === "agents") return { agents: [], manual: "" };
    return new Promise((done, fail) => asked.push({ key: op === "probe" ? JSON.parse(arg).name : op, done, fail }));
  });
  const state = await (await page.request.get(fixture + "/api/state")).json();
  state.cloud = cloud;
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  await page.addInitScript(() => {
    window.boxConnections = (op, arg) => window.fixtureAnswer(op, arg);
    window.EventSource = class extends EventTarget {
      constructor() {
        super();
        window.fixtureEvents = this;
      }
      close() {}
    };
  });
  await page.goto(fixture + "/" + hash);
  // say answers the oldest question to name that waits, once there is one.
  const say = async (name, answer = answers[name]) => {
    for (let i = 0; i < 100; i++) {
      const at = asked.findIndex((q) => q.key === name);
      if (at >= 0) {
        const [q] = asked.splice(at, 1);
        return answer instanceof Error ? q.fail(answer) : q.done(answer);
      }
      await page.waitForTimeout(20);
    }
    assert.fail(name + " wasn't asked");
  };
  return { page, say, asked, box };
}

const line = (page, name) => page.locator(".content .row", { has: page.locator(".conn-name", { hasText: name }) }).locator(".row-description").first();
const side = (page, name) => page.locator(`[data-key="host-cloud-${name}"] .side-host-line`);
const shot = (page, name) => shots && page.screenshot({ path: path.join(shots, name), timeout: 60000 });

test("every host is on the page at once, and fills in as it answers", async (t) => {
  const { page, say, asked } = await open(t, "#connections");
  await line(page, "modal").getByText("Checking… Modal can take 10 seconds to start its runner.").waitFor();
  for (const name of ["pc", "daytona", "controller"]) await line(page, name).getByText("Checking…").waitFor();
  await side(page, "modal").getByText("Checking…").waitFor();
  // The order is the copy box last read, so it can't be moved yet.
  assert.equal(await page.locator('[data-key^="tier-down-"]').count(), 0);
  await shot(page, "loading-1.png");

  await say("fleet");
  await line(page, "controller").getByText("2,412 of 100,000").waitFor();
  await page.locator('[data-key="tier-down-pc"]').waitFor();
  await say("daytona");
  await line(page, "daytona").getByText("~$0.17 of $25.00").waitFor();
  await side(page, "daytona").getByText("~$0.17 of $25.00").waitFor();
  await say("pc");
  await line(page, "pc").getByText("room for 2 medium").waitFor();
  await line(page, "modal").getByText("Checking…").waitFor();
  await shot(page, "loading-2.png");
  assert.equal(await page.locator('[data-key="conn-refresh"]').textContent(), "Checking…");
  assert.deepEqual(asked.map((q) => q.key), ["modal"], "the sidebar and the page share one probe of a host");

  await say("modal");
  await line(page, "modal").getByText("~$3.16 of $25.00").waitFor();
  await page.getByRole("button", { name: "Check again" }).waitFor();
  assert.equal(await page.locator(".conn-checking").count(), 0);

  // Asked again, a row keeps what it said.
  await page.locator('[data-key="conn-refresh"]').click();
  await line(page, "modal").getByText("~$3.16 of $25.00 this month · checking…").waitFor();
  await say("modal", { ...answers.modal, state: "down", line: "Not answering: timed out" });
  await line(page, "modal").getByText("Not answering: timed out").waitFor();
});

test("on any page, box app asks the cloud hosts, and boxd's report takes over from Checking", async (t) => {
  const { page, say, asked } = await open(t, "#overview", [{ name: "daytona", kind: "daytona", mode: "sandbox", running: 0, maxConcurrent: 4, reportedAt: "2026-11-26T12:00:00Z" }]);
  await side(page, "modal").getByText("Checking…").waitFor();
  await side(page, "daytona").getByText("Ready").waitFor();
  assert.deepEqual(asked.map((q) => q.key).sort(), ["daytona", "modal"]);
  const order = () => page.locator('[data-key^="host-cloud-"]').evaluateAll((rows) => rows.map((r) => r.dataset.key));
  assert.deepEqual(await order(), ["host-cloud-modal", "host-cloud-daytona"], "a report moved a row");
  await page.locator('[data-key="host-cloud-modal"]').click();
  await page.getByText("Checking modal…").waitFor();
  await say("modal", new Error("no route"));
  await side(page, "modal").getByText("Not answering").waitFor();
  await page.locator(".content").getByText("Not answering: no route").waitFor();
  await page.evaluate((data) => window.fixtureEvents.dispatchEvent(new MessageEvent("cloud", { data })), JSON.stringify({ cloud: [{ name: "modal", kind: "modal", mode: "function", running: 0, maxConcurrent: 4, budget: { month: "2026-12", spentUSD: 3, capUSD: 25 }, reportedAt: "2026-11-26T12:00:00Z" }] }));
  await side(page, "modal").getByText("Ready · ~$3 of $25").waitFor();
  assert.equal(await page.locator('[data-key="host-cloud-modal"]').count(), 1);
});

test("a host removed while another is still asked goes, and the old answers don't bring it back", async (t) => {
  const { page, say, box } = await open(t, "#connections");
  await say("fleet");
  await say("pc");
  await line(page, "pc").getByText("room for 2 medium").waitFor();
  await page.locator('[data-key="conn-remove-daytona"]').click();
  await page.getByRole("button", { name: "Remove", exact: true }).last().click();
  box.hosts = { ...box.hosts, connections: waiting.filter((c) => c.name !== "daytona") };
  await say("remove", { ok: true, log: "removed daytona: box sends it no more jobs" });
  await page.locator('[data-key="conn-remove-daytona"]').waitFor({ state: "detached" });
  await side(page, "daytona").waitFor({ state: "detached" });
  // The first probes of these were let go; the page waits for the second ones.
  await say("modal", { ...answers.modal, line: "from before" });
  await say("daytona");
  await say("modal");
  await line(page, "modal").getByText("~$3.16 of $25.00").waitFor();
  assert.equal(await page.locator('[data-key="conn-remove-daytona"]').count(), 0);
});

test("the order can't be moved until a host it doesn't name has said its priority", async (t) => {
  const { page, say } = await open(t, "#connections");
  const named = { hosts: { modal: -1, daytona: -1 } };
  await say("fleet", { ...answers.fleet, order: named });
  await line(page, "controller").getByText("2,412 of 100,000").waitFor();
  assert.equal(await page.locator('[data-key^="tier-down-"]').count(), 0);
  // Its boxd puts it below the cloud, which hosts.json didn't say.
  await say("pc", { ...answers.pc, values: { priority: "-2" } });
  await page.locator('[data-key="tier-up-pc"]').waitFor();
  assert.ok(await page.locator('[data-key="tier-up-pc"]').isEnabled());
});

test("a hosts.json that can't be read is said once", async (t) => {
  const { page, asked } = await open(t, "#connections", [], { kinds, connections: [], config: "C:\\Users\\you\\agent-box", error: "hosts.json: unexpected end" });
  await page.getByRole("button", { name: "Check again" }).waitFor();
  assert.equal(await page.locator(".row-error").count(), 1);
  assert.deepEqual(asked, []);
});
