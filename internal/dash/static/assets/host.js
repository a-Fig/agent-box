// A host's page (#fleet/<id>, #289): everything the dashboard knows about one host of the fleet, in
// one place. Its mode and what fits now (the card Overview shows), its running jobs and boxes, its
// builds and whether an update is out, and how it is set up. Before, the builds and setup were on
// Settings, which then held mostly things that couldn't be changed (#290).
//
// Every host is a PC running boxes in WSL today. Cloud hosts (Cloudflare Workers #277, Modal #278)
// will report a kind of their own; hostKind is the one place that knows the kinds, so the sidebar
// and this page say what a host is without assuming it has a tray.

import { h, icon, bytes, dur, plural, timeEl } from "./dom.js";
import { S, post, applyUpdates, setMachine, trayAlive, noTray, changed, jobsOf } from "./store.js";
import { hint } from "./tip.js";
import { section, empty, machineCard, banners, runningRow, boxRow, queued, queueSection, control } from "./views.js";
import { row, group } from "./settings.js";
import { drift, releaseStatus } from "./versions.js";
import { cloudPage, cloudLeave } from "./cloud.js";
import { useSection } from "./use.js";
import { notesSection, notesLeave } from "./notes.js";

export { host, hostKind, hostLink };

const KINDS = {
  pc: { icon: "monitor", label: "PC", about: "A Windows PC that runs boxes in WSL." },
  modal: { icon: "cloud", label: "Modal", about: "A Modal account that runs jobs in the cloud when the PCs have no room. Each job costs money, against a monthly cap." },
  cloud: { icon: "cloud", label: "Cloud", about: "A cloud runner that takes jobs when the PCs have no room. Each job costs money, against a monthly cap." },
};

// A PC has no kind; a cloud host (dash.CloudHost) always has one.
function hostKind(m) {
  return KINDS[m.kind] || (m.kind ? KINDS.cloud : KINDS.pc);
}

function hostLink(m) {
  return "#fleet/" + encodeURIComponent(m.id);
}

const value = (...kids) => h("span", { class: "num settings-value" }, ...kids);

function build(v) {
  if (!v || !v.commit) return value("unknown");
  const short = v.commit.slice(0, 7) + (v.modified ? "+" : "");
  return value(v.tag ? v.tag + " · " + short : short);
}

// A build and, under it, how long boxd has seen it run.
function buildCell(v, what) {
  return h("div", { class: "settings-stack" }, build(v), v?.since ? h("span", { class: "muted" }, timeEl("ago", v.since, what + " ")) : null);
}

let checking = null; // the host a check is on its way to
let checkErr = null; // { id, text }: what the last check said went wrong, and on which host

// On Cloudflare the check runs on the host whose page it was pressed on, and its result comes back
// in the reply, as it does from boxd.
async function checkUpdates(machineId) {
  if (checking) return;
  checking = machineId;
  checkErr = null;
  changed();
  try {
    applyUpdates(await post("/api/updates/check", {}, machineId));
  } catch (e) {
    checkErr = { id: machineId, text: e.message || "Couldn't check for updates." };
  } finally {
    checking = null;
    changed();
  }
}

function statusBadge(st, key) {
  if (!st) return null;
  return h("span", hint(st.why, { class: "badge " + st.cls }, key), st.label);
}

function latestRow(machineId) {
  const u = S.updates;
  const mine = checking === machineId;
  const err = checkErr?.id === machineId ? checkErr.text : "";
  return row(
    "Latest stable release",
    [u?.checkedAt ? timeEl("ago", u.checkedAt, "Last checked ") : "Not checked yet", ". Running builds stay as they are."],
    [
      value(u?.checkedAt ? u.latest || "none published" : "unknown"),
      control(
        "check-updates-" + machineId,
        {
          class: "btn btn-sm btn-outline settings-check",
          type: "button",
          host: machineId,
          working: mine,
          "aria-disabled": checking ? "true" : null,
          onclick: () => checkUpdates(machineId),
        },
        icon("retry", mine ? "spin" : ""),
        mine ? "Checking…" : "Check for updates",
      ),
    ],
    err ? h("p", { class: "row-error settings-error", role: "alert" }, err) : null,
  );
}

function buildRows(m) {
  const alive = trayAlive(m);
  const note = drift(m.boxd, m.tray, alive);
  const who = m.enforcer === "headless" ? "Headless enforcer" : "Tray";
  const fixed = noTray(m);
  return [
    latestRow(m.id),
    row(
      ["boxd", statusBadge(releaseStatus(m.boxd, S.updates), m.id + "/boxd/release-status")],
      m.boxd?.commit ? "The server behind this page." : "This server hasn't reported its build.",
      m.boxd?.commit ? buildCell(m.boxd, "running since") : h("span", { class: "badge badge-outline" }, "unknown"),
    ),
    row(
      ["Tray", statusBadge(releaseStatus(m.tray, S.updates), m.id + "/tray/release-status")],
      m.tray?.commit ? "Applies the mode on the PC." : fixed ? "This host has no tray, as on a Linux server." : "This host hasn't reported a tray build.",
      m.tray?.commit ? buildCell(m.tray, "this build since") : h("span", { class: "badge badge-outline" }, fixed ? "none on this host" : "not reporting"),
    ),
    note ? row(note.warn ? "Out of step" : "Different builds", note.why, h("span", { class: "badge " + (note.warn ? "badge-warn" : "") }, note.text)) : null,
    row(
      "Enforcer",
      "What applies the mode to the boxes: the tray while someone is logged on, a headless task while nobody is. With none reporting, a mode change waits and boxes keep the CPUs they have.",
      h("div", { class: "settings-stack" }, h("span", { class: "badge " + (alive ? "badge-on" : "badge-outline") }, alive ? who : fixed ? "none, mode fixed" : "none reporting"), m.trayLastSeen ? h("span", { class: "muted" }, timeEl("ago", m.trayLastSeen, "seen ")) : null),
    ),
  ];
}

const gpuWhy = (why) =>
  ({
    device: "the PC's GPU isn't visible in the Linux distro",
    blocked: "the project blocks GPU devices",
    both: "the PC's GPU isn't visible in the Linux distro and the project blocks GPU devices",
  })[why] || "no device";

function setupRows(m) {
  const k = m.config || {};
  const rows = [];
  for (const s of k.sizes || []) {
    if (s.gpu && !k.gpu) continue;
    rows.push(row((s.gpu ? "GPU" : s.name[0].toUpperCase() + s.name.slice(1)) + " box", "CPUs a box of this size gets, the same in every mode. It also holds " + bytes(s.memory) + " of memory and " + bytes(s.disk) + " of disk.", value(plural(s.cpus ?? s.fullCpus, "CPU"))));
  }
  rows.push(
    row("GPU boxes", k.gpu ? "This host can give a box a GPU. One runs at a time, always as a throwaway." : "This host can't give a box a GPU (" + gpuWhy(k.gpuWhy) + "), so runs that ask for one are turned away.", h("span", { class: "badge " + (k.gpu ? "badge-on" : "badge-outline") }, k.gpu ? "Available" : "Not on this host")),
  );
  return rows;
}

function limitRows(m) {
  const c = m.caps || {};
  const k = m.config || {};
  // An unset cap doesn't limit; one set to 0 does, so it reads 0.
  const cap = (key, fmt = String) => value(k.capped?.[key] ? fmt(c[key]) : "no limit");
  return [
    row("Boxes", "Most boxes that may exist at once; a run that needs one more waits in the queue.", cap("instances")),
    row("CPUs", "Most CPUs all boxes together may hold, counting each at its size's Full share.", cap("cpu")),
    row("Memory", "Most memory all boxes together may be given. The tray sets it from the mode.", cap("memory", bytes)),
    row("Disk", "Most disk all boxes together, and the image they start from, may use.", cap("disk", bytes)),
    row("Idle expiry", "A box made for a run expires this long after it is made unless a job keeps it.", value(dur(k.idleExpiry))),
    row("Expiry during a job", "The host checks for active work before deleting a box. A job's own timeout can still end its command.", value("Protected while active")),
    row("Kept after a job", "A throwaway box and its log stay up to this long once the job ends, so an agent can pull what it built. A queued job, or another launch that needs the room, takes it sooner.", value(dur(k.keptAfterJob))),
  ];
}

// Renaming (#291): the name is a label on the page, kept on the host so every device sees it.
// While the field is open, a redraw never takes it off the page: it replaces what is around the
// page's head (host.update). Moving the field, even the same element, would break off an input
// method's composition and drop the undo history (#328), as it did on Settings (40f048b).
const MAX_NAME = 40; // dash.MaxMachineName
let ed = null; // { id, saving, err, and once drawn: box, input, save, errEl }

function startRename(m) {
  ed = { id: m.id, saving: false, err: "" };
  changed();
  requestAnimationFrame(() => {
    const input = document.querySelector(`[data-key="rename-${CSS.escape(m.id)}"]`);
    input?.focus();
    input?.select();
  });
}

function stopRename() {
  ed = null;
  changed();
  requestAnimationFrame(() => document.querySelector('[data-key="rename-open"]')?.focus());
}

// The form's submit is the one way in (Enter submits it). It reads the host as it is now: another
// device may have renamed it while the field was open.
async function saveRename(id, input) {
  const m = S.machines.get(id);
  if (!ed || ed.saving || !m) return;
  const name = input.value.trim();
  if (name === m.name) return stopRename();
  ed.saving = true;
  ed.err = "";
  changed();
  try {
    setMachine(await post("/api/machine/name", { name }, m.id));
    stopRename();
  } catch (e) {
    if (ed) {
      ed.saving = false;
      ed.err = e.message || "Couldn't rename the host.";
    }
    changed();
    // A click on Save left the focus on the button, which was disabled while saving; give it back.
    requestAnimationFrame(() => input.focus());
  }
}

function nameHead(m) {
  if (ed?.id !== m.id) {
    return h("div", { class: "host-name" }, h("h2", null, m.name), control("rename-open", { host: m.id, class: "icon-btn", type: "button", title: "Rename", "aria-label": "Rename " + m.name, onclick: () => startRename(m) }, icon("pencil")));
  }
  if (!ed.box) {
    ed.input = h("input", { type: "text", value: m.name, maxlength: MAX_NAME, placeholder: "Name from the host's setup", "aria-label": "Host name", "data-key": "rename-" + m.id, spellcheck: "false", autocomplete: "off" });
    // Not while an input method composes: Escape cancels the composition (Safari says so only by keyCode 229).
    ed.input.addEventListener("keydown", (e) => e.key === "Escape" && !e.isComposing && e.keyCode !== 229 && stopRename());
    ed.save = h("button", { class: "btn btn-sm btn-primary", type: "submit" }, "Save");
    ed.errEl = h("div");
    const input = ed.input;
    ed.box = h(
      "div",
      null,
      h(
        "form",
        { class: "host-rename", onsubmit: (e) => (e.preventDefault(), saveRename(m.id, input)) },
        h("label", { class: "field" }, input),
        ed.save,
        h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: stopRename }, "Cancel"),
      ),
      h("p", { class: "host-rename-note" }, "Only a label on this page, the same on every device. Agents keep using the host's ID, " + m.id + ". Leave it empty for the name from the host's setup."),
      ed.errEl,
    );
  }
  // Read-only while saving, not disabled, which would take the focus away.
  ed.input.readOnly = ed.saving;
  ed.save.disabled = ed.saving;
  ed.save.textContent = ed.saving ? "Saving…" : "Save";
  if (ed.errEl.textContent !== ed.err) ed.errEl.replaceChildren(...(ed.err ? [h("p", { class: "row-error", role: "alert" }, ed.err)] : []));
  return ed.box;
}

// place makes page's children nodes, in order, without moving a node it already holds: the kept
// ones (the rename field's head, the open notes editor) are always in the same order.
function place(page, nodes) {
  const want = new Set(nodes);
  for (const c of [...page.children]) if (!want.has(c)) c.remove();
  let at = page.firstElementChild;
  for (const n of nodes) {
    if (n === at) at = at.nextElementSibling;
    else page.insertBefore(n, at);
  }
}

const host = {
  mount(el, id) {
    this.cache = new Map();
    el.replaceChildren(); // place() below reuses only this page's own children
    this.update(el, id);
  },
  leave() {
    if (!checking) checkErr = null;
    ed = null;
    this.cache = null;
    notesLeave();
    cloudLeave();
  },
  cached(key, sig, build) {
    const prev = this.cache?.get(key);
    if (prev && prev.sig === sig) return prev.node;
    const node = build();
    this.cache?.set(key, { sig, node });
    return node;
  },
  update(el, id) {
    if (id.startsWith("cloud/")) return cloudPage(el, id);
    const m = S.machines.get(id);
    if (!m) {
      el.replaceChildren(h("div", { class: "page" }, empty("offline", "No such host", "The fleet has no host called " + id + ". It may have been removed.", h("a", { class: "btn btn-sm btn-outline", href: "#overview" }, "Back to Overview"))));
      return;
    }
    const kind = hostKind(m);
    const running = [];
    const q = [];
    for (const j of S.jobs.values()) {
      if (j.machine !== m.id) continue;
      if (j.state === "running" || j.state === "paused") running.push(j);
      else if (j.state === "queued") q.push(j);
    }
    running.sort((a, b) => Date.parse(b.startedAt) - Date.parse(a.startedAt));
    q.sort((a, b) => a.position - b.position);
    const bx = [];
    let gpuBox = null;
    for (const b of S.boxes.values()) {
      if (b.machine !== m.id) continue;
      bx.push(b);
      if (b.gpu && !gpuBox) gpuBox = b;
    }
    bx.sort((a, b) => a.name.localeCompare(b.name));

    const alive = trayAlive(m);
    const buildsSig = JSON.stringify([m.id, m.boxd, m.tray, m.enforcer, m.trayLastSeen, alive, noTray(m), S.updates, checking === m.id, checkErr?.id === m.id ? checkErr.text : "", S.cloud, !!m.stale]);
    const setupSig = JSON.stringify([m.id, m.config]);
    const limitsSig = JSON.stringify([m.id, m.caps, m.config]);

    const rest = [
      banners(m),
      section("Now", null, machineCard(m, false, gpuBox)),
      m.host ? section("Whole machine", null, useSection(m)) : null,
      section("Running jobs", running.length ? String(running.length) : null, h("div", { class: "group" }, running.length ? running.map((j) => runningRow(j)) : h("p", { class: "row-empty" }, "Nothing is running on " + m.name + "."))),
      q.length ? queueSection(q) : null,
      section("Boxes", bx.length ? plural(bx.length, "box", "boxes") : null, h("div", { class: "group" }, bx.length ? bx.map((b) => boxRow(b, false, running.find((j) => j.box === b.name && (!j.boxUid || j.boxUid === b.uid)) || null)) : h("p", { class: "row-empty" }, "No boxes on " + m.name + "."))),
      notesSection(m),
      this.cached("builds", buildsSig, () => section("Builds", null, group(buildRows(m).filter(Boolean)))),
      this.cached("setup", setupSig, () => section("Box sizes", null, group(setupRows(m)))),
      this.cached("limits", limitsSig, () => section("Limits and expiry", null, group(limitRows(m)))),
    ];
    // While the rename field is open, keep the head that holds it and redraw the rest (#328). The
    // head isn't built again: putting the field into a new one would move it. The notes editor is
    // kept the same way: notesSection returns the same section while it is open.
    const page = el.firstElementChild;
    const renaming = ed?.id === m.id && ed.box?.isConnected && page?.contains(ed.box);
    if (renaming) nameHead(m); // brings the field's saving state and error up to date, in place
    const head = renaming
      ? page.firstElementChild
      : h("div", { class: "page-head host-head" }, h("span", { class: "host-ico" }, icon(kind.icon)), h("div", { class: "host-title" }, nameHead(m), ed?.id === m.id ? null : h("p", null, kind.about + (m.reachable ? "" : " It isn't answering now."))));
    const all = [head, ...rest.flat(Infinity).filter(Boolean)];
    if (page?.classList.contains("page")) place(page, all);
    else el.replaceChildren(h("div", { class: "page" }, all));
  },
};
