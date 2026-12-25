// Connections' fleet controller rows (#530): Cloudflare or one of the owner's hosts, never both.
// Run as host.test.mjs says: the devserver with -scenario headless -still. Each test stands in
// for box app with its own answers. SHOTS=<dir> also writes the pictures a PR shows.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import path from "node:path";
import { after, before, test } from "node:test";

const { chromium } = createRequire(import.meta.url)("playwright-core");
const fixture = process.env.DASH_FIXTURE_URL || "http://127.0.0.1:7767";
const shots = process.env.SHOTS;
let browser;

before(async () => {
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
});
after(() => browser?.close());

const pcURL = "https://pc.example.ts.net";
const lentURL = "https://agent-box-lent.example.ts.net";
const cost =
  "box setup manager: what this means\n  - The fleet manager is the host whose boxd every host pushes its state to,\n    and where box reads the pause on cloud launches. It costs nothing.\n  - Choose a host that's always on.\nYour hosts:\n  - pc: WARNING: pc.example.ts.net is a Windows PC its owner uses. It is down whenever that PC is off, asleep or restarting, whatever mode it is in.\n  - lent: WARNING: agent-box-lent.example.ts.net is an overflow host: its runtime is off until a run wakes it.\n";
// The kinds as box sends them (connKinds in cmd/box/connections.go), with the hosts offered.
const kinds = (offered) => [
  { id: "pc", label: "PC", about: "A Windows PC that runs boxes in WSL, through Incus.", setup: "Set the PC up with provision/ (docs/DESIGN.md).", removable: true },
  { id: "cloudflare", label: "Fleet controller", about: "A free Cloudflare Worker that keeps each host's last state.", setup: "box setup cloudflare", cost: "box setup cloudflare: what this costs\n  - $0 a month.\n", connectable: true, once: true, slot: "manager", working: "Deploying the Worker" },
  {
    id: "manager",
    label: "Fleet controller on a host",
    about: "One of your own hosts does the controller's job instead of Cloudflare. Only your tailnet reaches it.",
    setup: "box setup manager --url https://<host>.<tailnet>.ts.net",
    cost: offered ? cost : "box setup manager: what this means\n",
    connectable: true,
    once: true,
    slot: "manager",
    working: "Writing this laptop's side",
    connect: [
      offered
        ? { flag: "url", label: "Host", type: "choice", about: "The hosts in hosts.json that have a tailnet address.", default: pcURL, choices: [[pcURL, "pc (sleeps)"], [lentURL, "lent (sleeps)"]] }
        : { flag: "url", label: "Host", type: "text", about: "The host's tailnet address." },
    ],
  },
];
const pc = { name: "pc", kind: "pc", state: "ok", line: "Shared · room for 2 medium", where: "pc/agents", values: { priority: "0", role: "always-on" } };
const controller = (kind, line, where, state = "ok") => ({ name: "controller", kind, state, line, where });
const config = "C:\\Users\\you\\AppData\\Roaming\\agent-box";

// answer(op, arg) is what box app's binding says; the page's calls are kept in window.fixtureCalls.
async function connectionsPage(t, answer) {
  const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, deviceScaleFactor: 2 });
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.exposeFunction("fixtureAnswer", (op, arg) => answer(op, JSON.parse(arg)));
  await page.addInitScript(() => {
    window.fixtureCalls = [];
    // A box from before op hosts: loading.test.mjs has one that knows it.
    window.boxConnections = (op, arg) => (op === "hosts" ? Promise.reject(new Error('unknown op "hosts"')) : (window.fixtureCalls.push([op, JSON.parse(arg)]), window.fixtureAnswer(op, arg)));
  });
  await page.goto(fixture + "/#connections");
  await page.getByRole("heading", { name: "Add" }).waitFor();
  return page;
}

const kindRow = (page, label) => page.locator(".row", { has: page.locator(".row-title", { hasText: new RegExp("^" + label + "$") }) });
const shot = async (page, name) => shots && (await page.screenshot({ path: path.join(shots, name), fullPage: true }));

test("with no controller, a host the owner has is offered beside Cloudflare, with what setup says of it", async (t) => {
  let connected = false;
  const page = await connectionsPage(t, (op) => {
    if (op === "agents") return { agents: [], manual: "" };
    if (op === "add") return (connected = true), { ok: true, log: "On the manager host (for the PC, inside its agents distro), as root:\n  1. Copy both files to /etc/agent-box/" };
    return { kinds: kinds(!connected), connections: connected ? [pc, controller("manager", "On pc's boxd · not answering: connection refused", pcURL, "down")] : [pc], config };
  });
  const row = kindRow(page, "Fleet controller on a host");
  await row.locator('[data-key="conn-add-manager"]').waitFor();
  await kindRow(page, "Fleet controller").locator('[data-key="conn-add-cloudflare"]').waitFor();
  await shot(page, "after-none.png");

  await row.locator('[data-key="conn-add-manager"]').click();
  const costText = await row.locator(".conn-cost").textContent();
  assert.match(costText, /pc: WARNING: pc\.example\.ts\.net is a Windows PC its owner uses/);
  assert.deepEqual(await row.locator("select[name=url] option").allTextContents(), ["pc (sleeps)", "lent (sleeps)"]);
  await shot(page, "after-form.png");

  await row.locator("select[name=url]").selectOption(lentURL);
  await row.locator('[data-key="conn-submit-kind:manager"]').click();
  await row.locator(".conn-log", { hasText: "On the manager host" }).waitFor();
  const calls = await page.evaluate(() => window.fixtureCalls.filter(([op]) => op === "add"));
  assert.deepEqual(calls, [["add", { kind: "manager", values: { url: lentURL }, secrets: {} }]]);

  // Connected: the list says where it is, and neither kind offers Connect any more.
  await page.locator(".row-description", { hasText: "On pc's boxd" }).waitFor();
  assert.equal(await page.locator('[data-key="conn-add-manager"], [data-key="conn-add-cloudflare"]').count(), 0);
  assert.match(await row.textContent(), /To move it to another host, from a terminal: box setup manager --url .*, then box setup carry/);
  assert.match(await kindRow(page, "Fleet controller").textContent(), /The fleet controller is on a host now\. To move it here, from a terminal .*box setup cloudflare/);
  // What is left to do on each host stays on the page after leaving and coming back.
  await page.goto(fixture + "/#overview");
  await page.goto(fixture + "/#connections");
  await kindRow(page, "Fleet controller on a host").locator(".conn-log", { hasText: "On the manager host" }).waitFor();
  await shot(page, "after-connected.png");
});

test("a controller on Cloudflare says so, and a host is then a terminal's move", async (t) => {
  const page = await connectionsPage(t, (op) =>
    op === "agents" ? { agents: [], manual: "" } : { kinds: kinds(false), connections: [pc, controller("cloudflare", "On Cloudflare · 2,412 of 100,000 requests today", "https://agent-box-controller.example.workers.dev")], config },
  );
  await page.locator(".row-description", { hasText: "On Cloudflare · 2,412 of 100,000 requests today" }).waitFor();
  assert.equal(await page.locator('[data-key="conn-add-manager"], [data-key="conn-add-cloudflare"]').count(), 0);
  assert.match(await kindRow(page, "Fleet controller").textContent(), /Connected\. To set it up again, with new tokens for every host: box setup cloudflare/);
  assert.match(await kindRow(page, "Fleet controller on a host").textContent(), /The fleet controller is on Cloudflare now\. To move it here, from a terminal .*box setup manager --url .*, then box setup carry once the new one answers\./);
});

test("a move that hasn't been carried shows as a warning on the controller's row", async (t) => {
  const line = "On pc's boxd · moved from https://agent-box-controller.example.workers.dev: cloud launches are stopped until box setup carry has run";
  const page = await connectionsPage(t, (op) => (op === "agents" ? { agents: [], manual: "" } : { kinds: kinds(false), connections: [pc, controller("manager", line, pcURL, "warn")], config }));
  const desc = page.locator(".row-description", { hasText: "cloud launches are stopped" });
  await desc.waitFor();
  assert.equal(await desc.locator(".dot").getAttribute("class"), "dot dot-warn");
});
