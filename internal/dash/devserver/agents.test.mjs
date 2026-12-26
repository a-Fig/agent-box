// Connections' Agents section (#466): which coding agents on the laptop box join has set up, and
// Join and Leave, run through box app's window.boxConnections. Run as host.test.mjs says: the
// devserver with -scenario headless -still. Each test stands in for box app with its own answers.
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

const list = { kinds: [], connections: [], config: "C:\\Users\\you\\AppData\\Roaming\\agent-box" };
const manual = '{\n  "mcpServers": {\n    "box": { "command": "box.exe", "args": ["mcp"] }\n  }\n}\n';
const agent = (name, mcp, skill, note, hook = true) => ({ name, where: "C:\\Users\\you\\." + name.toLowerCase(), mcp, skill, hook, note });

// answer(op) is what box app's binding says; the page's ops are kept in window.fixtureCalls.
async function connectionsPage(t, answer) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      close() {}
    };
  });
  await page.exposeFunction("fixtureAnswer", (op) => answer(op));
  await page.addInitScript(() => {
    window.fixtureCalls = [];
    // A box from before op hosts: loading.test.mjs has one that knows it.
    window.boxConnections = (op, arg) => (op === "hosts" ? Promise.reject(new Error('unknown op "hosts"')) : (window.fixtureCalls.push(op), window.fixtureAnswer(op, arg)));
  });
  await page.goto(fixture + "/#connections");
  await page.getByRole("heading", { name: "Agents" }).waitFor();
  return page;
}

const agentLine = (page, name) => page.locator(".row", { has: page.locator(".row-title", { hasText: new RegExp("^" + name + "$") }) }).locator(".row-description");

test("each agent says whether box is set up there", async (t) => {
  const page = await connectionsPage(t, (op) =>
    op === "list"
      ? list
      : {
          agents: [
            agent("Claude", true, true),
            agent("Codex", false, false),
            agent("Gemini", false, true, "gemini isn't on PATH here"),
            agent("Work", true, true, undefined, false),
            agent("Old", true, false, "old isn't on PATH here"),
          ],
          manual,
        },
  );
  assert.match(await agentLine(page, "Claude").textContent(), /box's tools and skill are set up/);
  assert.match(await agentLine(page, "Codex").textContent(), /^ ?Not set up ·/);
  assert.match(await agentLine(page, "Gemini").textContent(), /Missing the MCP server; gemini isn't on PATH here, so Join can install only the skill/);
  assert.match(await agentLine(page, "Work").textContent(), /Missing the hook: Join adds it/);
  assert.match(await agentLine(page, "Old").textContent(), /Missing the skill; old isn't on PATH here, so Leave can't remove its MCP server/);
  await page.locator('[data-key="agents-join"]').waitFor();
  await page.locator('[data-key="agents-leave"]').waitFor();
});

test("with every agent set up there is only Leave, and it asks first", async (t) => {
  const page = await connectionsPage(t, (op) => (op === "list" ? list : op === "leave" ? { ok: true, log: "skill: removed x" } : { agents: [agent("Claude", true, true)], manual }));
  assert.equal(await page.locator('[data-key="agents-join"]').count(), 0);
  await page.locator('[data-key="agents-leave"]').click();
  assert.ok(!(await page.evaluate(() => window.fixtureCalls)).includes("leave"));
  await page.getByRole("button", { name: "Leave", exact: true }).last().click();
  await page.getByText("skill: removed x").waitFor();
});

test("a failed Join says why and still reads the agents again", async (t) => {
  let reads = 0;
  const page = await connectionsPage(t, (op) => {
    if (op === "list") return list;
    if (op === "join") return { ok: false, error: "claude: boom; antigravity: bad json", log: "codex: registered" };
    reads++;
    return { agents: [agent("Codex", reads > 1, reads > 1)], manual };
  });
  await page.locator('[data-key="agents-join"]').click();
  await page.getByRole("button", { name: "Join", exact: true }).last().click();
  await page.getByRole("alert").getByText("claude: boom; antigravity: bad json").waitFor();
  await agentLine(page, "Codex").getByText("box's tools and skill are set up").waitFor();
  assert.equal((await page.evaluate(() => window.fixtureCalls)).filter((op) => op === "list").length, 1, "Join read the hosts again");
});

test("Join runs box join, shows its log and reads the agents again", async (t) => {
  let joined = false;
  const page = await connectionsPage(t, (op) => {
    if (op === "list") return list;
    if (op === "join") return (joined = true), { ok: true, log: "set up: codex" };
    return { agents: [agent("Codex", joined, joined)], manual };
  });
  await page.locator('[data-key="agents-join"]').click();
  // It says where it writes before it does.
  await page.getByRole("alertdialog").getByText("C:\\Users\\you\\.codex").waitFor();
  assert.ok(!(await page.evaluate(() => window.fixtureCalls)).includes("join"));
  await page.getByRole("button", { name: "Join", exact: true }).last().click();
  await page.getByText("set up: codex").waitFor();
  await agentLine(page, "Codex").getByText("box's tools and skill are set up").waitFor();
  assert.equal(await page.locator('[data-key="agents-join"]').count(), 0);
});

test("with no agent found, the page gives the server entry to add by hand", async (t) => {
  const page = await connectionsPage(t, (op) => (op === "list" ? list : { agents: [], manual }));
  await page.getByText("No Claude Code, Codex or Antigravity here").waitFor();
  assert.match(await page.locator("pre.conn-log").textContent(), /"command": "box.exe"/);
});
