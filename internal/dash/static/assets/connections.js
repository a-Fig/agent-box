// Connections (#410): everything box can run on, how each is doing, and adding, changing or
// removing one. What box runs on is the laptop's: hosts.json, the token files and the cloud CLIs
// are there, not on the PC that serves this page. So the page does this only in box app's window,
// whose window.boxConnections(op, arg) runs box setup and box hosts on the laptop (cmd/box/
// connections.go); the forms are those commands' flags, drawn from the kinds box sends. In a
// browser tab the page lists the hosts it knows and the commands that change them.

import { h, icon, timeEl } from "./dom.js";
import { S, changed, post, toast } from "./store.js";
import { section, empty, confirmDialog } from "./views.js";
import { hostKind } from "./host.js";
import { row, group } from "./settings.js";
import { cloudLine } from "./cloud.js";
import { inApp, call, configured, probe, forget } from "./laptop.js";
import { tiersOf, numbers, orderList, orderBusy, orderSaver } from "./order.js";

export { connections };

let list = null; // connList from box; a connection has checking while its host is asked
let fleetRead = false; // whether the fleet controller's part of list has been asked for yet
let agents = null; // agentsInfo from box: the coding agents box join sets up (#466)
let agentsErr = "";
let loading = false;
let loadErr = "";
let open = null; // { what: "add" | "set", key }: the form that is open, by kind ID or host name
let busy = null; // the key a command is running for
let runningOp = null; // and its op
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

// The rows are drawn at once from this laptop's files, and each fills in as its host answers. A
// later load takes over from one still waiting.
let loads = 0;
async function load() {
  const n = ++loads;
  const mine = () => n === loads;
  loading = true;
  loadErr = "";
  bump();
  const agentsRead = loadAgents().then(bump);
  const got = await configured().catch(() => null);
  if (mine()) {
    if (got) {
      showConfigured(got);
      bump();
      const hosts = list.connections.filter((c) => c.id);
      // hosts.json that can't be read stops fleet too, and list.error says so already.
      if (!got.error) await Promise.all([...hosts.map((c) => probe(c.name).then((now) => mine() && answered(c, now))), loadFleet(mine)]);
    } else await loadList(mine);
  }
  await agentsRead;
  if (!mine()) return;
  loading = false;
  bump();
}

const same = (a, b) => a.name === b.name && a.kind === b.kind && a.id === b.id;

// Until a host answers, its row keeps what it last said here.
function showConfigured(got) {
  const was = list;
  list = {
    ...got,
    connections: got.connections.map((c) => {
      const old = was?.connections.find((o) => same(o, c));
      return { ...c, ...(old && { state: old.state, line: old.line, values: old.values }), checking: true };
    }),
    ...(was && { kinds: was.kinds, order: was.order, off: was.off }),
  };
}

function answered(c, now) {
  list.connections = list.connections.map((x) => (same(x, c) ? { ...x, ...now, checking: false } : x));
  bump();
}

// The fleet controller's own row, the order and the hosts off. An order saved while this was read is
// newer.
async function loadFleet(mine) {
  const { order, off } = list;
  try {
    const got = await call("fleet");
    if (!mine()) return;
    if (list.order === order) list.order = got.order;
    if (list.off === off) list.off = got.off;
    list.kinds = got.kinds;
    list.connections = [...list.connections.filter((c) => c.id), ...(got.controller ? [got.controller] : [])];
    fleetRead = true;
  } catch (e) {
    if (!mine()) return;
    loadErr = String(e?.message || e);
    list.connections = list.connections.map((c) => (c.id ? c : { ...c, checking: false, state: "down", line: "Couldn't be read" }));
  }
  bump();
}

// A box from before the ops above answers with the whole list, once every host has.
async function loadList(mine) {
  const was = list?.order;
  const wasOff = list?.off;
  try {
    const got = await call("list");
    if (!mine()) return;
    // The order is read before the probes end, so one saved meanwhile is newer.
    if (list && list.order !== was) got.order = list.order;
    if (list && list.off !== wasOff) got.off = list.off;
    list = got;
    fleetRead = true;
  } catch (e) {
    if (mine()) loadErr = String(e?.message || e);
  }
}

async function loadAgents() {
  try {
    agents = await call("agents");
    agentsErr = "";
  } catch (e) {
    agentsErr = String(e?.message || e);
  }
}

async function run(key, op, arg) {
  if (busy) return;
  busy = key;
  runningOp = op;
  results.delete(key);
  bump();
  try {
    const res = await call(op, arg);
    results.set(key, res);
    if (res.ok) close(key);
  } catch (e) {
    results.set(key, { ok: false, error: String(e?.message || e), log: "" });
  } finally {
    busy = runningOp = null;
    bump();
  }
  // Join and Leave change the agents' files even when one of them fails; only they need reading.
  if (key === "agents") await loadAgents(), bump();
  else if (results.get(key)?.ok) forget(), load();
}

const kindOf = (id) => list?.kinds.find((k) => k.id === id);
// The fleet controller on a host (#530) is one of the owner's machines, not a cloud.
const kindIcon = (id) => icon(hostKind({ kind: id === "pc" || id === "manager" ? "" : id }).icon);
const DOTS = { ok: "dot-on", warn: "dot-warn", down: "dot-off" };

function field(f, value, key) {
  const id = "conn-" + key + "-" + f.flag;
  const typed = drafts.get(key)?.[f.flag];
  if (typed != null) value = typed;
  let input;
  if (f.type === "choice") input = h("select", { name: f.flag, id, "data-key": id }, f.choices.map(([v, label]) => h("option", { value: v, selected: v === value }, label)));
  else if (f.type === "switch") input = h("input", { type: "checkbox", name: f.flag, id, "data-key": id, checked: value === "true" });
  else
    input = h("input", {
      name: f.flag,
      id,
      "data-key": id,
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

// The hosts as the fleet's tier list (#539), under Connected. items are { id, priority }, loose the
// IDs with no number this page knows, cloud the IDs of cloud hosts. set is whether the owner has saved an order yet.
function orderSection({ count, order, items, loose, cloud, render, save, why, after }) {
  const set = Object.keys(order.hosts).length > 0;
  const tiers = tiersOf(items);
  const aside = set && order.at ? h("span", null, timeEl("ago", order.at, "Order saved "), order.by ? " by " + order.by : "") : count;
  return section(
    "Connected",
    aside,
    h(
      "p",
      { class: "tier-about" },
      "box tries tier 1 first, and a lower one only when no host above it can start the job. Within a tier it picks by room and warm caches. ",
      set ? "Every laptop follows this order." : "No order is saved yet, so each laptop uses its own priorities." + (save && tiers.length ? " Move a host to save one." : ""),
    ),
    why ? h("p", { class: "tier-about" }, why) : null,
    orderList({ tiers, loose, render, save: save && ((next) => save(numbers(next, cloud))) }),
    set && save
      ? h(
          "div",
          { class: "tier-foot" },
          h(
            "button",
            {
              class: "btn btn-xs btn-ghost",
              type: "button",
              "data-key": "order-clear",
              onclick: () => confirmDialog({ title: "Clear the order?", body: "Each laptop goes back to its own priorities, from its hosts.json and each PC's boxd.json.", action: "Clear", cancel: "Keep it", run: () => save({}) }),
            },
            "Clear the order",
          ),
        )
      : null,
    after,
  );
}

// A host's On/Off (#568): the fleet controller keeps it, and while a host is off no laptop's box
// starts or queues a run there. In box app it goes through box, which has the host token; in a tab,
// through the server of the page.
const hostsOff = () => (inApp() ? list.off || {} : S.hostsOff);
const flipping = new Set();
async function flip(id, off) {
  if (flipping.has(id)) return;
  flipping.add(id);
  orderErr = "";
  bump();
  try {
    const got = inApp() ? await call("off", { id, off }) : await post("/api/hosts/" + id + "/off", { off });
    const next = without(hostsOff(), id);
    if (off) next[id] = { by: got.by, at: got.at };
    if (inApp()) list.off = next;
    else (S.hostsOff = next), (S.offSaved = got.at);
  } catch (e) {
    const why = id + " wasn't turned " + (off ? "off" : "on") + ": " + String(e?.message || e);
    if (inApp()) orderErr = why;
    else toast(why, true);
  } finally {
    flipping.delete(id);
    bump();
  }
}

function onOff(id, name) {
  const off = id in hostsOff();
  const choice = (label, to) =>
    h("button", { type: "button", "aria-pressed": String(off === to), "aria-disabled": flipping.has(id) ? "true" : null, title: to ? "No laptop's box starts a run here; jobs already here go on" : "box may start runs here", "data-key": "host-" + label.toLowerCase() + "-" + id, onclick: () => off !== to && flip(id, to) }, label);
  return h("div", { class: "segmented", role: "group", "aria-label": "New runs on " + name }, choice("On", false), choice("Off", true));
}

function offLine(id) {
  const off = hostsOff()[id];
  return off ? h("p", { class: "row-description host-off" }, off.at ? timeEl("ago", off.at, "Turned off ") : "Turned off", off.by ? " by " + off.by : "", ". No laptop's box starts a run here.") : null;
}

// A host in the saved order, or turned off, that this page doesn't know: one that doesn't report
// here, or one removed since. takeOut is null for one that isn't in the order: whether it is a cloud
// host isn't known, so where it belongs isn't either, and it has only On/Off.
function strangerRow(id, handle, arrows, takeOut) {
  const canChange = !!arrows;
  if (!takeOut) handle = arrows = null;
  return h(
    "div",
    { class: "row" },
    h(
      "div",
      { class: "row-grid" },
      h("div", null, h("div", { class: "row-title conn-name" }, handle, icon("box"), id), h("p", { class: "row-description" }, "Not a host this page knows: another PC or laptop's, or one removed since."), offLine(id)),
      canChange ? h("div", { class: "row-control conn-actions" }, arrows, onOff(id, id), takeOut ? h("button", { class: "btn btn-sm btn-ghost", type: "button", "data-key": "order-out-" + id, onclick: takeOut }, "Take out of the order") : null) : null,
    ),
  );
}

// A listed host this page doesn't know that is below 0 was put there as a cloud host, or after one.
const strangersPaid = (hosts, known) => Object.keys(hosts).filter((id) => !known.has(id) && hosts[id] < 0);

const without = (hosts, id) => Object.fromEntries(Object.entries(hosts).filter(([k]) => k !== id));

let orderErr = "";
const saveOrder = orderSaver({
  current: () => list.order,
  show: (order) => {
    list.order = order;
    orderErr = "";
    bump();
  },
  send: async (hosts) => {
    const order = await call("order", { hosts });
    if (!Object.keys(hosts).length) setTimeout(load); // the hosts' own priorities, which only box knows
    return order;
  },
  failed: (e) => {
    orderErr = e;
    bump();
  },
});

function connectedSections() {
  const all = list.connections;
  const hosts = all.filter((c) => c.id);
  const others = all.filter((c) => !c.id);
  const order = list.order;
  if (!order || !hosts.length) return section("Connected", String(all.length), group(all.length ? all.map((c) => connectionRow(c)) : h("p", { class: "row-empty" }, "Nothing yet.")));
  const known = new Set(hosts.map((c) => c.id));
  // A host the order doesn't name keeps its own priority, so it shows where that puts it.
  const items = hosts.map((c) => ({ id: c.id, priority: order.hosts[c.id] ?? Number(c.values?.priority || 0) }));
  for (const [id, priority] of Object.entries(order.hosts)) if (!known.has(id)) items.push({ id, priority });
  // A PC's own priority can be its boxd's, which only its answer has, and a move saves every place.
  const unplaced = hosts.some((c) => c.checking && !(c.id in order.hosts));
  const render = (id, handle, arrows) => {
    const here = hosts.filter((c) => c.id === id); // two names in hosts.json can be one host
    return here.length ? here.map((c, i) => connectionRow(c, i ? null : handle, i ? null : arrows)) : strangerRow(id, handle, arrows, id in order.hosts ? () => saveOrder(without(order.hosts, id)) : null);
  };
  return orderSection({
    count: String(hosts.length),
    order,
    items,
    loose: Object.keys(hostsOff()).filter((id) => !known.has(id) && !(id in order.hosts)),
    cloud: new Set([...hosts.filter((c) => c.kind !== "pc").map((c) => c.id), ...strangersPaid(order.hosts, known)]),
    render,
    save: order.why || order.cached || unplaced || busy ? null : saveOrder,
    why: order.why,
    after: [orderErr ? h("p", { class: "row-error tier-about", role: "alert" }, orderErr) : null, others.length ? group(others.map((c) => connectionRow(c))) : null],
  });
}

// What a host last said, from this page or boxd, while it is asked again.
function checkingLine(c) {
  const seen = c.kind !== "pc" && c.id && S.cloudHosts.get(c.name);
  const last = c.line || (seen ? cloudLine(seen) : "");
  return [icon("retry", "spin conn-checking"), " ", last ? last + " · checking…" : "Checking…" + (c.kind === "modal" ? " Modal can take 10 seconds to start its runner." : "")];
}

function connectionRow(c, handle = null, arrows = null) {
  const k = kindOf(c.kind);
  const key = "host:" + c.name;
  const editing = open?.what === "set" && open.key === c.name;
  const canChange = k?.options?.length && !k.once;
  const removeBody =
    c.kind === "pc"
      ? "box stops sending jobs to " + c.name + ". The PC, its boxes and its boxd stay as they are, and you can add it back to hosts.json."
      : "box stops sending jobs to " + c.name + " and deletes the token file box setup made for it. " + (k?.removed || "");
  // With an order to change, a host's place in it is its priority.
  const placed = list.order?.hosts[c.id];
  const values = placed == null ? c.values || {} : { ...c.values, priority: String(placed) };
  const options = list.order && !list.order.why && c.id ? k?.options?.filter((f) => f.flag !== "priority") : k?.options;
  const controls = [
    arrows,
    arrows ? onOff(c.id, c.name) : null,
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
        h("div", { class: "row-title conn-name" }, handle, kindIcon(c.kind), c.name, h("span", { class: "badge badge-outline" }, k?.label || c.kind)),
        h("p", { class: "row-description" }, c.checking ? checkingLine(c) : [h("span", { class: "dot " + (DOTS[c.state] || "dot-off") }), " ", c.line || ""], c.where ? h("span", { class: "muted" }, " · " + c.where) : null),
        offLine(c.id),
      ),
      controls.length ? h("div", { class: "row-control conn-actions" }, controls) : null,
    ),
    editing ? form(key, options, values, ({ values }) => run(key, "set", { kind: c.kind, name: c.name, values }), "Save", "Saving…") : null,
    outcome(key),
  );
}

function kindRow(k) {
  const key = "kind:" + k.id;
  const adding = open?.what === "add" && open.key === k.id;
  // A box from before connectable (#464) sends Connect fields only for kinds it can connect.
  const connectable = k.connectable ?? !!k.connect?.length;
  // A kind there is one of (the fleet controller) is set up again only from a terminal: that makes
  // new tokens, which every host would have to copy. The controller is on Cloudflare or on a host,
  // never both (the kinds share a slot, #530), and moving it has steps on every host, so that is a
  // terminal's job too.
  const taken = k.once ? list.connections.find((c) => c.kind === k.id || (k.slot && kindOf(c.kind)?.slot === k.slot)) : null;
  const there = !!taken;
  const canAdd = connectable && !there;
  const how = !there
    ? "From a terminal on this laptop: "
    : taken.kind !== k.id
      ? "The fleet controller is " + (taken.kind === "cloudflare" ? "on Cloudflare" : "on a host") + " now. To move it here, from a terminal (docs/cloud.md, Moving the manager): "
      : k.id === "manager"
        ? "Connected. To move it to another host, from a terminal: "
        : "Connected. To set it up again, with new tokens for every host: ";
  const then = there && k.id === "manager" ? ", then box setup carry once the new one answers." : null;
  return h(
    "div",
    { class: "row" },
    h(
      "div",
      { class: "row-grid" },
      h("div", null, h("div", { class: "row-title conn-name" }, kindIcon(k.id), k.label), h("p", { class: "row-description" }, k.about), canAdd ? null : h("p", { class: "row-description" }, how, h("code", null, k.setup), then)),
      canAdd && !adding ? h("div", { class: "row-control" }, h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: !!busy || (k.id === "manager" && !fleetRead), "data-key": "conn-add-" + k.id, onclick: () => (drafts.clear(), (open = { what: "add", key: k.id }), results.delete(key), bump()) }, icon("plus"), "Connect")) : null,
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
    h("p", null, "Hosts configured on this laptop, their live status, and installed coding agents. Local host config saves to ", h("code", null, list?.config || "hosts.json"), "."),
    h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: loading, "data-key": "conn-refresh", onclick: load }, icon("retry", loading ? "spin" : ""), loading ? "Checking…" : "Check again"),
  );
  if (!list) return h("div", { class: "page" }, head, loadErr ? h("p", { class: "row-error", role: "alert" }, loadErr) : empty("retry", "Reading this laptop's connections…"));
  return h(
    "div",
    { class: "page" },
    head,
    list.error ? h("p", { class: "row-error", role: "alert" }, list.error) : null,
    loadErr ? h("p", { class: "row-error", role: "alert" }, loadErr) : null,
    connectedSections(),
    section("Add", null, group(list.kinds.map(kindRow))),
    agents || agentsErr ? agentsSection() : null,
  );
}

// Agents (#466): the coding agents on this laptop and whether box join has given each box's MCP
// server and skill, with Join and Leave for all of them at once, as box join and box join --leave
// do.
const setUp = (s) => s.mcp && s.skill && s.hook;

// An agent whose CLI isn't on PATH (its note) can get only the skill from Join, and Leave can't
// take a server registered with it out.
function agentLine(s) {
  if (setUp(s)) return "box's tools and skill are set up";
  if (!s.mcp && !s.skill) return "Not set up" + (s.note ? ": " + s.note + ", so Join can install only the skill" : "");
  const missing = [!s.mcp && "MCP server", !s.skill && "skill", !s.hook && "hook"].filter(Boolean).join(" and ");
  if (!s.note) return "Missing the " + missing + ": Join adds it";
  return "Missing the " + missing + "; " + s.note + (s.mcp ? ", so Leave can't remove its MCP server" : ", so Join can install only the skill");
}

function agentRow(s) {
  const part = !setUp(s) && (s.mcp || s.skill);
  return row(s.name, [h("span", { class: "dot " + (setUp(s) ? "dot-on" : part ? "dot-warn" : "dot-off") }), " ", agentLine(s), h("span", { class: "muted" }, " · " + s.where)]);
}

// Join writes into other programs' config, so it says where first: the rows' folders, as box join
// will find them.
function confirmJoin(all, go) {
  confirmDialog({
    title: "Set box up in these agents?",
    body: h(
      "div",
      null,
      h("p", null, "box join registers box's MCP server, installs the box skill and adds Claude Code's hook, in:"),
      h("ul", { class: "join-list" }, all.map((s) => h("li", null, s.name + " · ", h("code", null, s.where)))),
      h("p", null, "Leave takes all of it out again."),
    ),
    action: "Join",
    cancel: "Cancel",
    danger: false,
    run: go,
  });
}

function agentsSection() {
  const key = "agents";
  const mine = busy === key;
  if (!agents) return section("Agents", null, h("p", { class: "row-error", role: "alert" }, agentsErr));
  const all = agents.agents;
  if (!all.length)
    return section(
      "Agents",
      null,
      group(row("No Claude Code, Codex or Antigravity here", ["For another agent that speaks MCP, add this to its MCP config:", h("pre", { class: "conn-log" }, agents.manual.trim())])),
    );
  const some = all.some((s) => s.mcp || s.skill);
  // An agent whose CLI isn't on PATH can have only the skill; Join can't do more for it.
  const missing = all.some((s) => !s.skill || !s.hook || (!s.mcp && !s.note));
  const controls = [
    missing ? h("button", { class: "btn btn-sm btn-outline", type: "button", disabled: !!busy, "data-key": "agents-join", onclick: () => confirmJoin(all, () => run(key, "join")) }, mine && runningOp === "join" ? [icon("retry", "spin"), "Joining…"] : "Join") : null,
    some
      ? h(
          "button",
          {
            class: "btn btn-sm btn-ghost",
            type: "button",
            disabled: !!busy,
            "data-key": "agents-leave",
            onclick: () => confirmDialog({ title: "Take box out of every agent?", body: "box join --leave removes box's MCP server, skill and Claude Code hook from every agent here. Sessions already open keep box's tools until they restart.", action: "Leave", run: () => run(key, "leave") }),
          },
          mine && runningOp === "leave" ? [icon("retry", "spin"), "Leaving…"] : "Leave",
        )
      : null,
  ].filter(Boolean);
  return section(
    "Agents",
    null,
    group([
      ...all.map(agentRow),
      h(
        "div",
        { class: "row" },
        h(
          "div",
          { class: "row-grid" },
          h(
            "div",
            null,
            h(
              "p",
              { class: "row-description" },
              missing
                ? ["Join gives each agent above box's tools and skill, and Claude Code its hook, as ", h("code", null, "box join"), " does. Sessions already open get them when they restart."]
                : ["Leave takes them out again, as ", h("code", null, "box join --leave"), " does."],
            ),
            agentsErr ? h("p", { class: "row-error", role: "alert" }, agentsErr) : null,
          ),
          controls.length ? h("div", { class: "row-control conn-actions" }, controls) : null,
        ),
        outcome(key),
      ),
    ]),
  );
}

// In a tab the order and On/Off are changed through the page's server: the fleet controller itself
// (#539), or a PC's boxd, which passes them on with its host token (#568). The page knows the hosts
// that report to that server and the cloud hosts they named, and not the priorities each laptop has
// for a host the order doesn't name, so those are shown apart.
const saveFleetOrder = orderSaver({
  current: () => S.priorities,
  show: (order) => {
    S.priorities = order;
    changed();
  },
  send: async (hosts) => {
    S.orderSaving = true;
    S.orderSkipped = null;
    try {
      return await post("/api/fleet/priorities", { hosts });
    } finally {
      S.orderSaving = false;
    }
  },
  failed: (e) => {
    if (S.orderSkipped) S.priorities = S.orderSkipped;
    toast(e, true);
  },
});

// controller.SanitizeHostID, the key of a host with no controller ID of its own.
const hostID = (name) => name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 40).replace(/-$/, "") || "pc";

function fleetOrder() {
  const known = new Map();
  for (const m of S.machines.values()) known.set(m.controllerId || m.id, m);
  for (const c of S.cloudHosts.values()) known.set(hostID(c.name), c);
  const hosts = S.priorities.hosts;
  return orderSection({
    count: String(known.size),
    order: S.priorities,
    items: [...new Set([...known.keys(), ...Object.keys(hosts)])].filter((id) => id in hosts).map((id) => ({ id, priority: hosts[id] })),
    loose: [...new Set([...known.keys(), ...Object.keys(S.hostsOff)])].filter((id) => !(id in hosts)),
    cloud: new Set([...[...S.cloudHosts.values()].map((c) => hostID(c.name)), ...strangersPaid(hosts, known)]),
    render: (id, handle, arrows) => {
      const m = known.get(id);
      if (!m) return strangerRow(id, handle, arrows, id in hosts ? () => saveFleetOrder(without(hosts, id)) : null);
      const about = id in hosts ? hostKind(m).about : "Not in the order: each laptop uses its own priority for it, so it can go before a tier above.";
      return row([handle, icon(hostKind(m).icon), m.name], about, h("div", { class: "conn-actions" }, arrows, onOff(id, m.name)), offLine(id));
    },
    save: saveFleetOrder,
  });
}

// In a browser tab: what the page knows, and the commands.
function tabPage() {
  const cmd = (text) => h("code", null, text);
  // The page's names aren't always hosts.json's (a PC can be renamed here), so the commands say <name>.
  const hosts = [...S.machines.values(), ...S.cloudHosts.values()].map((m) => row(m.name, hostKind(m).about));
  return h(
    "div",
    { class: "page" },
    h("div", { class: "page-head" }, h("p", null, S.priorities ? "Tier order and host On/Off switches apply across every laptop. " : "", "Host entries and cloud tokens live on your laptop. Open ", cmd("box app"), " there to add, edit, or remove connections, or run the commands below.")),
    S.priorities ? fleetOrder() : hosts.length ? section("Connected", null, group(hosts)) : null,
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
        row("Daytona", ["Metered overflow in Daytona's sandboxes, with nothing to deploy. ", cmd("box setup daytona --token-in -")]),
        row("Fleet controller", ["A free Cloudflare Worker that keeps each host's last state. ", cmd("box setup cloudflare")]),
        row("Fleet controller on a host", ["One of your own hosts keeps it instead; only your tailnet reaches it. ", cmd("box setup manager --url https://<host>.<tailnet>.ts.net")]),
        row("PC", "Set the PC up with provision/ (docs/DESIGN.md), add it as an Incus remote, then add it to hosts.json."),
      ]),
    ),
  );
}

const connections = {
  mount(el) {
    el.dataset.ver = "";
    if (inApp() && !busy && !loading) load(); // each time: the order may have been changed elsewhere since
    this.update(el);
  },
  leave() {
    open = null;
    drafts.clear();
    // A controller's Connect result holds what is left to do on each host: keep it.
    for (const key of results.keys()) if (key !== "kind:cloudflare" && key !== "kind:manager") results.delete(key);
  },
  update(el) {
    if (orderBusy()) return; // the drop, or the next redraw after it, draws the page
    if (!inApp()) return el.replaceChildren(tabPage());
    // In the window the page is drawn from box's answers, not the stream, so a redraw for the
    // stream's events would only wipe what is being typed.
    if (el.dataset.ver === String(ver)) return;
    el.dataset.ver = String(ver);
    el.replaceChildren(appPage());
  },
};
