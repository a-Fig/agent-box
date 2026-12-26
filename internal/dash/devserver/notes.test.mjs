// A host page's notes (#499). Start the devserver with -scenario busy -still, make playwright-core
// available on NODE_PATH, then run node --test internal/dash/devserver/notes.test.mjs.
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

const at = "2026-12-10T05:00:00Z";
const doc = (rev, prose) => ({
  id: "pc",
  rev,
  prose: { text: prose, by: "owner", at },
  specs: { gpu: { value: "Example GPU", by: "owner", at } },
  log: [{ text: "Lost power.", by: "agent: example", at }],
});

// The host page with /api/notes answered by notes(request): { status, json }.
async function notesPage(t, notes, { app } = {}) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  t.after(() => page.close());
  const state = await (await page.request.get(fixture + "/api/state")).json();
  await page.route("**/api/state", (route) => route.fulfill({ json: state }));
  const sent = [];
  await page.route("**/api/notes", async (route) => {
    const req = route.request();
    if (req.method() === "POST") sent.push({ body: JSON.parse(req.postData()), headers: req.headers() });
    const { status = 200, json } = await notes(req);
    await route.fulfill({ status, json });
  });
  await page.addInitScript((app) => {
    window.EventSource = class extends EventTarget {
      constructor() {
        super();
        window.fixtureEvents = this;
      }
      close() {}
    };
    if (app) {
      // box app's binding, as cmd/box/notes.go answers it.
      window.appCalls = [];
      window.boxConnections = async (op, arg) => {
        if (op === "hosts") throw new Error('unknown op "hosts"'); // a box from before it
        window.appCalls.push([op, JSON.parse(arg)]);
        const n = { id: "pc", rev: op === "notes" ? 1 : 2, prose: { text: op === "notes" ? "From the laptop." : "Saved.", by: "owner", at: "2026-12-10T05:00:00Z" } };
        return { ok: true, notes: n, editable: true };
      };
    }
  }, app);
  await page.goto(fixture + "/#fleet/" + state.machines[0].id);
  const section = page.locator("section").filter({ has: page.getByRole("heading", { name: "Notes", exact: true }) });
  return { page, state, section, sent };
}

test("the notes show, and a save sends the revision read and the form", async (t) => {
  let cur = doc(3, "Old gaming PC.");
  const { page, section, sent } = await notesPage(t, (req) => {
    if (req.method() === "POST") cur = { ...doc(4, JSON.parse(req.postData()).prose), specs: { gpu: { value: "Other GPU", by: "owner", at } } };
    return { json: { notes: cur, editable: true } };
  });
  await section.getByText("Old gaming PC.").waitFor();
  await section.getByText("Example GPU").waitFor();
  await section.getByText("Lost power.").waitFor();
  await section.getByText("rev 3").waitFor();

  await section.getByRole("button", { name: "Edit notes" }).click();
  const prose = page.getByRole("textbox", { name: /^Notes about/ });
  await prose.fill("Old gaming PC. Crashes on Tuesdays.");
  await section.getByRole("textbox", { name: "Spec value" }).fill("Other GPU");
  await section.getByRole("button", { name: "Add spec" }).click();
  await section.getByRole("textbox", { name: "Spec name" }).last().fill("Disk");
  await section.getByRole("textbox", { name: "Spec value" }).last().fill("slow");
  await section.getByRole("button", { name: "Save" }).click();
  await section.getByText("rev 4").waitFor();
  assert.deepEqual(sent[0].body, { rev: 3, prose: "Old gaming PC. Crashes on Tuesdays.", specs: { gpu: "Other GPU", disk: "slow" } });
  assert.equal(sent[0].headers["x-agent-box"], "1");
  await section.getByText("Crashes on Tuesdays.").waitFor();
});

test("the editor stays as it is while the page updates around it", async (t) => {
  const { page, state, section } = await notesPage(t, () => ({ json: { notes: doc(1, "Old."), editable: true } }));
  await section.getByRole("button", { name: "Edit notes" }).click();
  const prose = page.getByRole("textbox", { name: /^Notes about/ });
  await prose.fill("Half typed");
  const before = await prose.elementHandle();
  await page.evaluate(({ m }) => {
    window.fixtureEvents.dispatchEvent(new MessageEvent("machine", { data: JSON.stringify({ ...m, name: "Renamed elsewhere" }) }));
  }, { m: state.machines[0] });
  await page.getByRole("heading", { name: "Renamed elsewhere" }).waitFor();
  assert.equal(await prose.inputValue(), "Half typed");
  assert.ok(await page.evaluate(([a]) => a.isConnected && document.activeElement === a, [before]));
});

test("a save after someone else's is refused, and their version can be loaded", async (t) => {
  let rev = 1;
  const { section, page } = await notesPage(t, (req) => {
    if (req.method() === "POST") {
      rev = 2;
      return { status: 409, json: { error: "the notes are at revision 2, not 1", code: "conflict" } };
    }
    return { json: { notes: doc(rev, rev === 1 ? "Mine." : "Theirs."), editable: true } };
  });
  await section.getByRole("button", { name: "Edit notes" }).click();
  await page.getByRole("textbox", { name: /^Notes about/ }).fill("Mine, edited.");
  await section.getByRole("button", { name: "Save" }).click();
  await section.getByRole("alert").filter({ hasText: "changed since you opened them" }).waitFor();
  assert.equal(await page.getByRole("textbox", { name: /^Notes about/ }).inputValue(), "Mine, edited.");
  await section.getByRole("button", { name: "Load their version" }).click();
  await page.waitForFunction(() => document.querySelector('[data-key="notes-prose"]')?.value === "Theirs.");
});

test("a save refused only because an agent logged an observation goes again from the new revision", async (t) => {
  let rev = 1;
  const { section, page, sent } = await notesPage(t, (req) => {
    if (req.method() === "POST") {
      if (JSON.parse(req.postData()).rev === 1) {
        rev = 2; // an agent's observation came in meanwhile
        return { status: 409, json: { error: "the notes are at revision 2, not 1", code: "conflict" } };
      }
      return { json: { notes: doc(3, "Mine, edited."), editable: true } };
    }
    return { json: { notes: { ...doc(rev, "Old."), log: rev === 2 ? [{ text: "Slow disk.", by: "agent: example", at }] : [] }, editable: true } };
  });
  await section.getByRole("button", { name: "Edit notes" }).click();
  await page.getByRole("textbox", { name: /^Notes about/ }).fill("Mine, edited.");
  await section.getByRole("button", { name: "Save" }).click();
  await section.getByText("rev 3").waitFor();
  assert.deepEqual(sent.map((s) => s.body.rev), [1, 2]);
});

test("a spec value without a name isn't dropped quietly", async (t) => {
  const { section, page, sent } = await notesPage(t, () => ({ json: { notes: doc(1, "Old."), editable: true } }));
  await section.getByRole("button", { name: "Edit notes" }).click();
  await section.getByRole("button", { name: "Add spec" }).click();
  await section.getByRole("textbox", { name: "Spec value" }).last().fill("slow");
  await section.getByRole("button", { name: "Save" }).click();
  await section.getByRole("alert").filter({ hasText: "a name" }).waitFor();
  assert.equal(sent.length, 0);
  await page.getByRole("textbox", { name: /^Notes about/ }).waitFor();
});

test("a host that can't change them says where they can be changed", async (t) => {
  const { section } = await notesPage(t, () => ({ json: { notes: doc(1, "Lent PC."), editable: false } }));
  await section.getByText("Lent PC.").waitFor();
  await section.getByText(/Read-only here/).waitFor();
  assert.equal(await section.getByRole("button", { name: "Edit notes" }).count(), 0);
});

test("without a fleet manager the card says so", async (t) => {
  const { section } = await notesPage(t, () => ({ status: 404, json: { error: "Notes are kept on the fleet manager, and this host has none.", code: "no-manager" } }));
  await section.getByText("Notes are kept on the fleet manager, and this host has none.").waitFor();
});

test("in box app the laptop reads and saves them", async (t) => {
  const { page, section, sent } = await notesPage(t, () => ({ json: { notes: doc(1, "From the PC."), editable: false } }), { app: true });
  await section.getByText("From the laptop.").waitFor();
  await section.getByRole("button", { name: "Edit notes" }).click();
  await section.getByRole("button", { name: "Save" }).click();
  await section.getByText("Saved.").waitFor();
  const calls = await page.evaluate(() => window.appCalls);
  assert.deepEqual(calls[0], ["notes", { id: "pc" }]);
  assert.equal(calls[1][0], "notes-save");
  assert.equal(calls[1][1].rev, 1);
  assert.equal(sent.length, 0);
});
