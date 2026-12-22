// A host's notes on its page (#499, part of #478): what the owner and agents know about the host
// that box can't measure. The prose and specs are the owner's; the log is agents' observations,
// shown here and never edited. They live on the fleet manager, not on the host.
//
// Where they can be changed depends on who serves the page. Cloudflare's dashboard and a boxd that
// is the manager save them with POST /api/notes. In box app, window.boxConnections reads and saves
// them with the laptop's client token (cmd/box/notes.go). Any other boxd reads them with its host
// token, which can't write notes (#482), so they are read-only there.

import { h, icon, timeEl } from "./dom.js";
import { S, api, changed } from "./store.js";

export { notesSection, notesLeave };

const inApp = () => typeof window.boxConnections === "function";
const MAX_SPECS = 32; // controller.MaxNoteSpecs

// The host's ID on the manager, which its notes are kept under.
const notesID = (m) => m.controllerId || m.id;

const seen = new Map(); // id: { loading, err: { code, text }, notes, editable }
let ed = null; // the open editor: { id, rev, saving, err, conflict, el, prose, specs, save }
let viewCache = null; // { id, name, v, node } for reusing unchanged view-mode section

async function read(id) {
  if (inApp()) {
    const r = await window.boxConnections("notes", JSON.stringify({ id }));
    if (!r?.ok) throw Object.assign(new Error(r?.error || "Couldn't read the notes."), { code: r?.noManager ? "no-manager" : "laptop" });
    return { notes: r.notes, editable: true };
  }
  return api("/api/notes", { headers: S.cloud ? { "X-Agent-Box-Host": id } : {} });
}

async function write(id, body) {
  if (inApp()) {
    const r = await window.boxConnections("notes-save", JSON.stringify({ id, ...body }));
    if (!r?.ok) throw Object.assign(new Error(r?.error || "Couldn't save the notes."), { code: r?.conflict ? "conflict" : "laptop" });
    return { notes: r.notes, editable: true };
  }
  const headers = { "Content-Type": "application/json", "X-Agent-Box": "1" };
  if (S.cloud) headers["X-Agent-Box-Host"] = id;
  return api("/api/notes", { method: "POST", headers, body: JSON.stringify(body) });
}

async function load(id) {
  const v = seen.get(id) || {};
  if (v.loading) return;
  seen.set(id, { ...v, loading: true });
  try {
    seen.set(id, await read(id));
  } catch (e) {
    seen.set(id, { ...v, loading: false, err: { code: e.code, text: e.message || "Couldn't read the notes." } });
  }
  changed();
}

function notesLeave() {
  ed = null;
  viewCache = null;
  seen.clear(); // a host's page reads them again when it opens
}

const by = (who, at) => h("span", { class: "muted notes-by" }, who, " · ", timeEl("ago", at));

function view(m, v) {
  const n = v.notes;
  const specs = Object.entries(n.specs || {}).sort(([a], [b]) => a.localeCompare(b));
  const log = [...(n.log || [])].reverse(); // newest first
  const parts = [];
  if (n.prose) parts.push(h("div", { class: "notes-prose" }, h("p", null, n.prose.text), by(n.prose.by, n.prose.at)));
  if (specs.length)
    parts.push(h("dl", { class: "notes-specs" }, specs.map(([k, s]) => h("div", { class: "notes-spec" }, h("dt", null, k), h("dd", null, h("span", null, s.value), by(s.by, s.at))))));
  if (log.length)
    parts.push(
      h(
        "div",
        { class: "notes-log" },
        h("p", { class: "notes-log-head" }, "Observations, newest first"),
        h("ul", null, log.map((e) => h("li", null, h("span", null, e.text), by(e.by, e.at)))),
      ),
    );
  if (!parts.length) parts.push(h("p", { class: "row-empty" }, "No notes about " + m.name + " yet."));
  parts.push(
    h(
      "div",
      { class: "notes-foot" },
      v.editable
        ? h("button", { class: "btn btn-sm btn-outline", type: "button", "data-key": "notes-edit", onclick: () => openEditor(m, n) }, icon("pencil"), n.rev ? "Edit notes" : "Add notes")
        : h("p", { class: "muted" }, "Read-only here: this host can read the notes but not change them. Edit them in box app, on the Cloudflare dashboard, or with box hosts notes edit."),
    ),
  );
  return h("div", { class: "group notes" }, parts);
}

function specRow(k = "", val = "") {
  const row = h(
    "div",
    { class: "notes-spec-edit" },
    h("label", { class: "field notes-key" }, h("input", { type: "text", value: k, placeholder: "name, such as gpu", "aria-label": "Spec name", maxlength: 32, spellcheck: "false", autocomplete: "off" })),
    h("label", { class: "field notes-value" }, h("input", { type: "text", value: val, placeholder: "value", "aria-label": "Spec value", maxlength: 200, autocomplete: "off" })),
  );
  row.append(h("button", { class: "icon-btn", type: "button", title: "Remove", "aria-label": "Remove this spec", onclick: () => row.remove() }, icon("x")));
  return row;
}

// The editor is built once and kept: a redraw leaves it where it is (host.js), so typing, an input
// method's composition and the undo history survive the page's updates, as renaming's do (#328).
function openEditor(m, n) {
  const prose = h("textarea", { class: "notes-text", rows: 6, "aria-label": "Notes about " + m.name, placeholder: "What should people and agents know about this host?", "data-key": "notes-prose" });
  prose.value = n.prose?.text || "";
  const specs = h("div", { class: "notes-specs-edit" }, Object.entries(n.specs || {}).sort(([a], [b]) => a.localeCompare(b)).map(([k, s]) => specRow(k, s.value)));
  const add = h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: () => specs.childElementCount < MAX_SPECS && specs.append(specRow()) }, icon("plus"), "Add spec");
  const save = h("button", { class: "btn btn-sm btn-primary", type: "submit" }, "Save");
  const err = h("div");
  const form = h(
    "form",
    { class: "notes-form", onsubmit: (e) => (e.preventDefault(), submit()) },
    h("label", { class: "notes-label" }, "About this host", prose),
    h("div", { class: "notes-label" }, "Specs", h("span", { class: "muted" }, " short facts, such as gpu, reliability or availability"), specs, add),
    h("p", { class: "muted notes-hint" }, "Agents' observations stay as they are."),
    err,
    h("div", { class: "notes-actions" }, save, h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: closeEditor }, "Cancel")),
  );
  // base is what the form started from: a save refused only because an agent logged an observation
  // since (which moves rev too) goes again from the new revision.
  ed = { id: notesID(m), rev: n.rev, base: sameAs(n), saving: false, err: "", shown: "", conflict: false, el: h("div", { class: "group notes notes-editing" }, form), prose, specs, save, errEl: err };
  changed();
  requestAnimationFrame(() => prose.focus());
}

function closeEditor() {
  ed = null;
  changed();
  requestAnimationFrame(() => document.querySelector('[data-key="notes-edit"]')?.focus());
}

// The prose and specs of notes n, to compare: the log and who wrote what don't count.
const sameAs = (n) => JSON.stringify([n.prose?.text || "", Object.entries(n.specs || {}).map(([k, s]) => [k, s.value]).sort()]);

async function submit() {
  if (!ed || ed.saving) return;
  const specs = {};
  for (const row of ed.specs.children) {
    const [k, v] = [...row.querySelectorAll("input")].map((i) => i.value.trim());
    if (v && !k) {
      ed.conflict = false;
      ed.err = "Give the spec with the value " + JSON.stringify(v) + " a name, or empty its value to leave it out.";
      return changed();
    }
    // Names are a-z, 0-9 and -; an emptied value takes the spec out.
    if (k && v) specs[k.toLowerCase()] = v;
  }
  ed.saving = true;
  ed.err = "";
  changed();
  const e0 = ed;
  const body = { rev: e0.rev, prose: e0.prose.value.trim(), specs };
  try {
    let v;
    try {
      v = await write(e0.id, body);
    } catch (e) {
      if (e.code !== "conflict") throw e;
      // Only an observation since? Then nothing the form started from changed: save again.
      const now = await read(e0.id);
      if (sameAs(now.notes) !== e0.base) throw e;
      v = await write(e0.id, { ...body, rev: now.notes.rev });
    }
    seen.set(e0.id, v);
    if (ed === e0) closeEditor();
  } catch (e) {
    if (ed !== e0) return;
    ed.saving = false;
    ed.conflict = e.code === "conflict";
    ed.err = ed.conflict ? "These notes changed since you opened them. Your text is still here: copy what you need, then start again from theirs." : e.message || "Couldn't save the notes.";
    changed();
  }
}

// Start again from the notes as they are now, after a conflict.
async function reopen(m) {
  ed = null;
  seen.delete(notesID(m));
  await load(notesID(m));
  const v = seen.get(notesID(m));
  if (v?.notes) openEditor(m, v.notes);
}

function editor(m) {
  ed.save.disabled = ed.saving;
  ed.save.textContent = ed.saving ? "Saving…" : "Save";
  ed.prose.readOnly = ed.saving;
  // Only when it changes: a new alert would be read out again, and a new button would lose the focus.
  if (ed.shown !== ed.err) {
    ed.shown = ed.err;
    const kids = ed.err
      ? [h("p", { class: "row-error", role: "alert" }, ed.err), ed.conflict ? h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: () => reopen(m) }, icon("retry"), "Load their version") : null]
      : [];
    ed.errEl.replaceChildren(...kids.filter(Boolean));
  }
  return ed.el;
}

// The Notes section of host m's page. While the editor is open it returns the same section, which
// host.js keeps in place.
function notesSection(m) {
  const id = notesID(m);
  if (ed?.id === id) {
    ed.section ||= h("section", { class: "section" }, h("div", { class: "section-head" }, h("h2", { class: "section-title" }, "Notes")), editor(m));
    editor(m);
    return ed.section;
  }
  const v = seen.get(id);
  if (!v) load(id);
  const cur = seen.get(id);
  if (viewCache && viewCache.id === id && viewCache.name === m.name && viewCache.v === cur) {
    return viewCache.node;
  }
  let body;
  if (!cur || (cur.loading && !cur.notes)) body = h("div", { class: "group" }, h("p", { class: "row-empty" }, "Reading the notes…"));
  else if (cur.err && !cur.notes)
    body = h(
      "div",
      { class: "group" },
      cur.err.code === "no-manager"
        ? h("p", { class: "row-empty" }, cur.err.text)
        : h("div", { class: "row notes-error" }, h("p", { class: "row-error", role: "alert" }, cur.err.text), h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: () => (seen.delete(id), changed()) }, icon("retry"), "Try again")),
    );
  else body = view(m, cur);
  const node = h("section", { class: "section" }, h("div", { class: "section-head" }, h("h2", { class: "section-title" }, "Notes"), cur?.notes?.rev ? h("span", { class: "section-aside" }, "rev " + cur.notes.rev) : null), body);
  viewCache = { id, name: m.name, v: cur, node };
  return node;
}
