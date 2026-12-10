// Connections (#410): everything box can run on, how each is doing, and adding, changing or
// removing one. What box runs on is the laptop's: hosts.json, the token files and the cloud CLIs
// are there, not on the PC that serves this page. So the page does this only in box app's window,
// whose window.boxConnections(op, arg) runs box setup and box hosts on the laptop (cmd/box/
// connections.go); the forms are those commands' flags, drawn from the kinds box sends. In a
// browser tab the page lists the hosts it knows and the commands that change them.

import { h, icon } from "./dom.js";
import { S, changed } from "./store.js";
import { section, empty, confirmDialog } from "./views.js";
import { hostKind } from "./host.js";
import { row, group } from "./settings.js";

export { connections };

const inApp = () => typeof window.boxConnections === "function";

let list = null; // connList from box
let loading = false;
let loadErr = "";
let open = null; // { what: "add" | "set", key }: the form that is open, by kind ID or host name
let busy = null; // the key a command is running for
const results = new Map(); // key → { ok, error, log } of the last command run for it
// key → { flag: value }: what is typed in an open form, so a redraw (a command starting or ending,
// Check again) puts it back. Kept only in this page, and dropped when the form closes.
const drafts = new Map();

function close(key) {
  open = null;
  drafts.delete(key);
}
let ver = 0; // the page redraws in the window only when this moves, so typing survives events

function bump() {
  ver++;
  changed();
}

async function call(op, arg) {
  return window.boxConnections(op, JSON.stringify(arg || {}));
}

async function load() {
  if (loading) return;
  loading = true;
  loadErr = "";
  bump();
  try {
    list = await call("list");
  } catch (e) {
    loadErr = String(e?.message || e);
  } finally {
    loading = false;
    bump();
  }
}

async function run(key, op, arg) {
  if (busy) return;
  busy = key;
  results.delete(key);
  bump();
  try {
    const res = await call(op, arg);
    results.set(key, res);
    if (res.ok) close(key);
  } catch (e) {
    results.set(key, { ok: false, error: String(e?.message || e), log: "" });
  } finally {
    busy = null;
    bump();
  }
  if (results.get(key)?.ok) load();
}

const kindOf = (id) => list?.kinds.find((k) => k.id === id);
const DOTS = { ok: "dot-on", warn: "dot-warn", down: "dot-off" };

function field(f, value, key) {
  const id = "conn-" + key + "-" + f.flag;
  const typed = drafts.get(key)?.[f.flag];
  if (typed != null) value = typed;
  let input;
  if (f.type === "choice") input = h("select", { name: f.flag, id }, f.choices.map(([v, label]) => h("option", { value: v, selected: v === value }, label)));
  else if (f.type === "switch") input = h("input", { type: "checkbox", name: f.flag, id, checked: value === "true" });
  else
    input = h("input", {
      name: f.flag,
      id,
      type: f.type === "secret" ? "password" : "text",
      inputmode: f.type === "number" ? "decimal" : null,
      value: value ?? "",
      placeholder: value == null && f.type !== "secret" ? (open?.what === "set" ? "unchanged" : f.default || "") : null,
      autocomplete: "off",
      spellcheck: "false",
    });
  return h("div", { class: "conn-field" }, h("label", { for: id, class: "row-title" }, f.label), h("div", { class: f.type === "switch" ? "conn-switch" : "field" }, input), f.about ? h("p", { class: "row-description" }, f.about) : null);
}

const valueOf = (f, el) => (f.type === "switch" ? String(el.checked) : el.value.trim());

// A form's fields as the command's flags. A change sends only what differs from now, and nothing
// for an option whose value box couldn't read (a runner that isn't answering) unless it was set.
function read(form, fields, now) {
  const values = {};
  const secrets = {};
  for (const f of fields) {
    const v = valueOf(f, form.elements[f.flag]);
    if (f.type === "secret") secrets[f.flag] = v;
    else if (!now) v !== "" && (values[f.flag] = v);
    else if (now[f.flag] == null ? v !== "" && v !== "false" : v !== now[f.flag]) values[f.flag] = v;
  }
  return { values, secrets };
}

function outcome(key) {
  const r = results.get(key);
  if (!r) return null;
  return h("div", { class: "conn-result" }, r.error ? h("p", { class: "row-error", role: "alert" }, r.error) : null, r.log ? h("pre", { class: "conn-log" }, r.log) : null);
}

function form(key, fields, now, submit, action, working) {
  const mine = busy === key;
  return h(
    "form",
    {
      class: "conn-form",
      oninput: (e) => {
        const f = fields.find((x) => x.flag === e.target.name);
        if (f) drafts.set(key, { ...drafts.get(key), [f.flag]: valueOf(f, e.target) });
      },
      onchange: (e) => e.target.type === "checkbox" && drafts.set(key, { ...drafts.get(key), [e.target.name]: String(e.target.checked) }),
      onsubmit: (e) => {
        e.preventDefault();
        submit(read(e.currentTarget, fields, now));
      },
    },
    fields.map((f) => field(f, now ? now[f.flag] : f.type === "choice" || f.type === "text" ? f.default : null, key)),
    h(
      "div",
      { class: "conn-actions" },
      h("button", { class: "btn btn-sm btn-primary", type: "submit", disabled: !!busy, "data-key": "conn-submit-" + key }, mine ? [icon("retry", "spin"), working] : action),
      h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: mine, onclick: () => (close(key), results.delete(key), bump()) }, "Cancel"),
    ),
  );
}

function connectionRow(c) {
  const k = kindOf(c.kind);
  const key = "host:" + c.name;
  const editing = open?.what === "set" && open.key === c.name;
  const canChange = k?.options?.length && c.kind !== "cloudflare";
  const removeBody =
    c.kind === "pc"
      ? "box stops sending jobs to " + c.name + ". The PC, its boxes and its boxd stay as they are, and you can add it back to hosts.json."
      : "box stops sending jobs to " + c.name + " and deletes the token file box setup made for it. The runner stays deployed in your Modal workspace, where it costs nothing idle; the result says how to delete it.";
  const controls = [
    canChange && !editing ? h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: !!busy, "data-key": "conn-change-" + c.name, onclick: () => (drafts.clear(), (open = { what: "set", key: c.name }), results.delete(key), bump()) }, "Change") : null,
    k?.removable
      ? h(
          "button",
          {
            class: "btn btn-sm btn-ghost",
            type: "button",
            disabled: !!busy,
            "data-key": "conn-remove-" + c.name,
            onclick: () => confirmDialog({ title: "Remove " + c.name + "?", body: removeBody, action: "Remove", run: () => run(key, "remove", { name: c.name }) }),
          },
          busy === key && !editing ? "Removing…" : "Remove",
        )
      : null,
  ].filter(Boolean);
  return h(
    "div",
    { class: "row" },
    h(
      "div",
      { class: "row-grid" },
      h(
        "div",
        null,
        h("div", { class: "row-title conn-name" }, icon(hostKind({ kind: c.kind === "pc" ? "" : c.kind }).icon), c.name, h("span", { class: "badge badge-outline" }, k?.label || c.kind)),
        h("p", { class: "row-description" }, h("span", { class: "dot " + (DOTS[c.state] || "dot-off") }), " ", c.line || "", c.where ? h("span", { class: "muted" }, " · " + c.where) : null),
      ),
      controls.length ? h("div", { class: "row-control conn-actions" }, controls) : null,
    ),
    editing ? form(key, k.options, c.values || {}, ({ values }) => run(key, "set", { kind: c.kind, name: c.name, values }), "Save", "Saving…") : null,
    outcome(key),
  );
}

function kindRow(k) {
  const key = "kind:" + k.id;
  const adding = open?.what === "add" && open.key === k.id;
  // A box from before connectable (#464) sends Connect fields only for kinds it can connect.
  const connectable = k.connectable ?? !!k.connect?.length;
  // A kind there is one of (the fleet controller) is set up again only from a terminal: that makes
  // new tokens, which every host would have to copy.
  const there = k.once && list.connections.some((c) => c.kind === k.id);
  const canAdd = connectable && !there;
  const how = there ? "Connected. To set it up again, with new tokens for every host: " : "From a terminal on this laptop: ";
  return h(
    "div",
    { class: "row" },
    h(
      "div",
      { class: "row-grid" },
      h("div", null, h("div", { class: "row-title conn-name" }, icon(hostKind({ kind: k.id === "pc" ? "" : k.id }).icon), k.label), h("p", { class: "row-description" }, k.about), canAdd ? null : h("p", { class: "row-description" }, how, h("code", null, k.setup))),
      canAdd && !adding ? h("div", { class: "row-control" }, h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: !!busy, "data-key": "conn-add-" + k.id, onclick: () => (drafts.clear(), (open = { what: "add", key: k.id }), results.delete(key), bump()) }, icon("plus"), "Connect")) : null,
    ),
    adding && k.cost ? h("pre", { class: "conn-log conn-cost" }, k.cost.trim()) : null,
    adding ? form(key, k.connect || [], null, ({ values, secrets }) => run(key, "add", { kind: k.id, values, secrets }), "Connect", k.working || "Connecting…") : null,
    outcome(key),
  );
}

function appPage() {
  const head = h(
    "div",
    { class: "page-head conn-head" },
    h("p", null, "Everything box can run on, as this laptop's hosts.json says, and how each answers now. Changes are written to ", h("code", null, list?.config || "hosts.json"), ", as box setup and box hosts write them."),
    h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: loading, "data-key": "conn-refresh", onclick: load }, icon("retry", loading ? "spin" : ""), loading ? "Checking…" : "Check again"),
  );
  if (!list) return h("div", { class: "page" }, head, loadErr ? h("p", { class: "row-error", role: "alert" }, loadErr) : empty("retry", "Checking each connection…", "Every host is asked how it is, which takes a few seconds."));
  return h(
    "div",
    { class: "page" },
    head,
    list.error ? h("p", { class: "row-error", role: "alert" }, list.error) : null,
    loadErr ? h("p", { class: "row-error", role: "alert" }, loadErr) : null,
    section("Connected", String(list.connections.length), group(list.connections.length ? list.connections.map(connectionRow) : h("p", { class: "row-empty" }, "Nothing yet."))),
    section("Add", null, group(list.kinds.map(kindRow))),
  );
}

// In a browser tab: what the page knows, and the commands.
function tabPage() {
  const cmd = (text) => h("code", null, text);
  // The page's names aren't always hosts.json's (a PC can be renamed here), so the commands say <name>.
  const hosts = [...S.machines.values(), ...S.cloudHosts.values()].map((m) => row(m.name, hostKind(m).about));
  return h(
    "div",
    { class: "page" },
    h("div", { class: "page-head" }, h("p", null, "What box runs on is set on the laptop your agents run on: hosts.json and the cloud tokens live there. Open this page in box app there (", cmd("box app"), ") to add, change or remove a connection, or use the commands below.")),
    hosts.length ? section("Connected", null, group(hosts)) : null,
    section(
      "Change or remove",
      null,
      group([
        row("List the hosts", "With their names in hosts.json and how each answers now.", cmd("box hosts")),
        row("Change one", "Its priority, and a cloud runner's cap, mode, jobs at once, longest run, keep and pause.", cmd("box hosts set <name> --cap 40")),
        row("Remove one", "box sends it no more jobs; it says what is still deployed.", cmd("box hosts remove <name>")),
      ]),
    ),
    section(
      "Add",
      null,
      group([
        row("Modal", ["Metered overflow when every PC is busy. ", cmd("box setup modal --token-in -")]),
        row("Fleet controller", ["A free Cloudflare Worker that keeps each host's last state. ", cmd("box setup cloudflare")]),
        row("PC", "Set the PC up with provision/ (docs/DESIGN.md), add it as an Incus remote, then add it to hosts.json."),
      ]),
    ),
  );
}

const connections = {
  mount(el) {
    el.dataset.ver = "";
    if (inApp() && !list) load();
    this.update(el);
  },
  leave() {
    open = null;
    drafts.clear();
    // A controller's Connect result holds what is left to do on each host: keep it.
    for (const key of results.keys()) if (key !== "kind:cloudflare") results.delete(key);
  },
  update(el) {
    if (!inApp()) return el.replaceChildren(tabPage());
    // In the window the page is drawn from box's answers, not the stream, so a redraw for the
    // stream's events would only wipe what is being typed.
    if (el.dataset.ver === String(ver)) return;
    el.dataset.ver = String(ver);
    el.replaceChildren(appPage());
  },
};
