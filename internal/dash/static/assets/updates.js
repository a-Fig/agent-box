// A host's row in Settings' Updates group (#329), as Murmur's Settings → About: what boxd and the tray
// run and whether that is up to date, the switch Off / On / On, nightly, and Go back to stable
// while a part runs a nightly. boxd keeps the choice in the project (user.agent-box.updates and
// user.agent-box.update-hold); the tray's updater and update-boxd.sh read it at their hourly checks.

import { h, timeEl } from "./dom.js";
import { S, post, changed, setMachine } from "./store.js";
import { hint } from "./tip.js";
import { control as button, confirmDialog } from "./views.js";
import { newer } from "./versions.js";

export { updatesRow, laptopRow, laptopReset, updatesSig };

const CHOICES = [
  ["off", "Off", "Nothing installs on its own: boxtray.exe --update and agent-box-update-boxd install a release by hand."],
  ["stable", "On", "Stable releases install on their own, at each part's hourly check."],
  ["nightly", "On, nightly", "Nightlies install too, as each one is published after a merge to main."],
];

const busy = new Map(); // host ID → the key of the control whose change is on its way
const errs = new Map(); // host ID → what the last change said went wrong

async function send(m, key, path, body) {
  if (busy.has(m.id)) return;
  busy.set(m.id, key);
  errs.delete(m.id);
  changed();
  try {
    const got = await post(path, body, m.id);
    setMachine(got);
  } catch (e) {
    errs.set(m.id, e.message || "That didn't work.");
  } finally {
    busy.delete(m.id);
    changed();
  }
}

const prerelease = (tag) => /^v\d+\.\d+\.\d+-/.test(tag || "");
const nightly = (tag) => /^v\d+\.\d+\.\d+-nightly\./.test(tag || "");
// A part that knows the host's channel and hold (#329): one from before follows stable only.
const aware = (v) => !!v?.channels;
const tagOf = (v) => (v?.commit ? v.tag || "a dev build" : null);

// The nightly Go back to stable would hold: the newer of the nightlies boxd and the tray run, as
// boxd's BackFrom decides it.
function backFrom(m) {
  let hold = "";
  for (const v of [m.boxd, m.tray]) if (aware(v) && nightly(v.tag) && (!hold || newer(v.tag, hold))) hold = v.tag;
  return hold;
}

// The release the host's channel installs, from boxd's last check: the newest nightly on the
// nightly channel unless it is held, else the latest stable release.
function target(u, ch, hold) {
  if (!u?.checkedAt) return null;
  if (ch === "nightly" && u.nightly && !(hold && !newer(u.nightly, hold))) return u.nightly;
  return u.latest || null;
}

// "Runs v0.3.1. Up to date. Checked 5 minutes ago."
function about(m, ch, hold, going) {
  const b = tagOf(m.boxd), t = tagOf(m.tray);
  const parts = [];
  if (b && t) parts.push(b === t ? "Runs " + b + "." : "boxd runs " + b + ", the tray " + t + ".");
  else if (b) parts.push("boxd runs " + b + "; the tray hasn't said.");
  const want = target(S.updates, ch, hold);
  if (!S.updates?.checkedAt) parts.push("Not checked yet: Check for updates is on its page.");
  else if (going) parts.push(timeEl("ago", S.updates.checkedAt, "Checked ", "."));
  else if (!want) parts.push("No release published yet.");
  else {
    const behind = [m.boxd, m.tray].some((v) => v?.tag && newer(want, v.tag));
    parts.push(behind ? want + " is out" + (ch === "off" ? "; it installs only by hand." : "; it installs at the hourly check.") : "Up to date.");
    parts.push(timeEl("ago", S.updates.checkedAt, "Checked ", "."));
  }
  return parts.flatMap((p, i) => (i ? [" ", p] : [p]));
}

// What overrides the choice here, and what a return to stable holds.
function notes(m, ch, hold, going) {
  const out = [];
  const off = [m.boxd?.updatesOff && "boxd's (in /etc/agent-box/update.env)", m.tray?.updatesOff && "the tray's"].filter(Boolean);
  if (off.length) out.push("AGENT_BOX_NO_UPDATE turns " + off.join(" and ") + " updates off on this host, whatever this says.");
  if (hold && ch !== "off") {
    if (going && !S.updates?.latest && S.updates?.checkedAt) out.push("Going back from " + hold + " once a stable release is out: there is none yet.");
    else if (going) out.push("Going back to the latest stable release from " + hold + " at the hourly check.");
    else if (ch === "nightly" && ![m.boxd, m.tray].some((v) => prerelease(v?.tag) && newer(v.tag, hold))) out.push("On stable until a nightly newer than " + hold + " is out.");
  }
  return out;
}

// The host's row, built with settings.js's row() under title: null from a boxd from before #329,
// which has no choice. Settings is rebuilt on each redraw, so what a change is doing is kept here.
function updatesRow(m, row, title) {
  const u = m.updates;
  if (!u) return null;
  const ch = u.channel || "stable";
  const hold = u.hold || "";
  const from = backFrom(m);
  const canGoBack = ch !== "off" && from && !(hold && !newer(from, hold));
  const sending = busy.has(m.id);
  // A part on the held nightly or an older one goes back at its next check, if it knows the hold
  // and nothing turns its updates off.
  const going = !!hold && ch !== "off" && [m.boxd, m.tray].some((v) => aware(v) && !v.updatesOff && prerelease(v.tag) && !newer(v.tag, hold));
  const control = [
    canGoBack
      ? button(
          "updates-back-" + m.id,
          hint("Install the latest stable release over " + from + ", older or not. No nightly installs again until one is newer than it; stable releases still come.", {
            host: m.id,
            class: "btn btn-outline btn-xs",
            type: "button",
            disabled: sending,
            working: busy.get(m.id) === "updates-back-" + m.id,
            onclick: () => send(m, "updates-back-" + m.id, "/api/machine/updates/back", {}),
          }),
          "Go back to stable",
        )
      : null,
    h(
      "div",
      { class: "segmented", role: "group", "aria-label": "Updates on " + m.name },
      // Written on press, one at a time, as the mode switch is.
      CHOICES.map(([id, label, tip]) =>
        button("updates-" + m.id + "-" + id, hint(tip, { host: m.id, "aria-pressed": ch === id ? "true" : "false", disabled: sending, working: busy.get(m.id) === "updates-" + m.id + "-" + id, onclick: () => ch !== id && send(m, "updates-" + m.id + "-" + id, "/api/machine/updates", { channel: id }) }), label),
      ),
    ),
  ];
  const err = errs.get(m.id);
  const feedback = [...notes(m, ch, hold, going).map((n) => h("p", { class: "mode-note" }, n)), err ? h("p", { class: "row-error settings-error", role: "alert" }, err) : null];
  return row(title, about(m, ch, hold, going), control, feedback);
}

// This laptop's box (#465): the build agents here run, its update channel, Update now and Roll back,
// as box update does. Only in box app's window, whose window.boxConnections runs them on the laptop
// (cmd/box/connections.go); a browser tab has no laptop to ask, so the row is left out there.
const inApp = () => typeof window.boxConnections === "function";
const LAPTOP_CHOICES = [
  ["off", "Off", "Nothing installs on its own; a press here or box update installs the latest stable release."],
  ["stable", "On", "Stable releases install on their own: box app and box mcp check hourly while they run."],
  ["nightly", "On, nightly", "Nightlies install too, at the same hourly check."],
];
// info is what box said (selfState); asked, whether this visit to Settings has asked yet; seq
// numbers the asks, so a slow answer doesn't overwrite a newer one.
const self = { info: null, asked: false, err: "", busy: "", note: "", seq: 0 };

async function call(op, arg) {
  return window.boxConnections(op, JSON.stringify(arg || {}));
}

async function loadSelf() {
  const n = ++self.seq;
  try {
    // An error is left alone: it is the last op's, which selfOp clears when the next one starts.
    const info = await call("self");
    if (n === self.seq) self.info = info;
  } catch (e) {
    if (n === self.seq) self.err = String(e?.message || e);
  }
  changed();
}

// What is out, as the hourly check will treat it.
function outLine(i) {
  if (!i.latest || !i.version) return null;
  if (newer(i.version, i.latest)) return "Newer than " + i.latest + ", the latest on this channel.";
  if (!newer(i.latest, i.version)) return "Up to date.";
  // Only a box app that checks (#551) says what it runs; an older one leaves it to box mcp.
  let how = i.running ? "box app installs it at its next hourly check." : "box mcp installs it within the hour while an agent session runs.";
  if (i.latest === i.skip) how = "you rolled back from it, so only Update now installs it.";
  else if (i.channel === "off") how = "it installs only by hand.";
  else if (i.noUpdate) how = "AGENT_BOX_NO_UPDATE is set, so only Update now installs it.";
  return i.latest + " is out; " + how;
}

// Settings opened again asks again: another session may have updated box since.
function laptopReset() {
  self.asked = false;
  if (!self.busy) self.note = self.err = "";
  if (inApp() && !self.busy) {
    self.asked = true;
    loadSelf();
  }
}

function updatesSig() {
  return JSON.stringify([S.updates || null, [...busy], [...errs], self.info, self.busy, self.note, self.err]);
}

async function selfOp(op, channel) {
  if (self.busy) return;
  self.busy = op === "channel" ? "channel-" + channel : op;
  self.err = "";
  self.note = "";
  changed();
  try {
    const r = await call(op, channel ? { values: { channel } } : {});
    if (r?.ok) self.note = (r.log || "").split("\n").filter(Boolean).pop() || "";
    else self.err = r?.error || "That didn't work.";
  } catch (e) {
    self.err = String(e?.message || e);
  }
  self.busy = "";
  await loadSelf();
}

function laptopRow(row) {
  if (!inApp()) return null;
  if (!self.asked) {
    self.asked = true;
    // An op under way asks when it ends.
    if (!self.busy) loadSelf();
  }
  const i = self.info;
  const busyNow = !!self.busy;
  let about = "Reading what this laptop runs…";
  if (i) {
    const parts = [i.version ? "Runs " + i.version + "." : "Runs a dev build, which updates leave alone: box update --version <tag> installs a release."];
    // An update installed while this window is open is used by the next one (#551).
    if (i.running && i.version && i.running !== i.version) parts.push("This window still runs " + i.running + "; reopen box app to use " + i.version + ".");
    const out = outLine(i);
    if (out) parts.push(out);
    if (i.checked && i.version) parts.push(timeEl("ago", i.checked, "Checked ", "."));
    about = parts.flatMap((p, n) => (n ? [" ", p] : [p]));
  }
  const ch = i?.channel || "stable";
  const control = i
    ? [
        i.rollback
          ? h(
              "button",
              hint("Swap back the build this one replaced (box update --rollback). The release rolled back from isn't installed again until a newer one is out.", {
                class: "btn btn-ghost btn-xs",
                type: "button",
                "data-key": "laptop-rollback",
                disabled: busyNow,
                onclick: () => confirmDialog({ title: "Roll back this laptop's box?", body: "The build it ran before this one comes back. Agents' box tools use it from their next call; box app keeps this build until it is opened again.", action: "Roll back", danger: false, run: () => selfOp("rollback") }),
              }),
              self.busy === "rollback" ? "Rolling back…" : "Roll back",
            )
          : null,
        i.version
          ? h(
              "button",
              hint("Check for a release on this channel and install it now (box update).", { class: "btn btn-outline btn-xs", type: "button", "data-key": "laptop-update", disabled: busyNow, onclick: () => selfOp("update") }),
              self.busy === "update" ? "Checking…" : i.latest && newer(i.latest, i.version) ? "Update now" : "Check for updates",
            )
          : null,
        // A dev build is never updated on its own, so it has no channel to pick.
        !i.version ? null : h(
          "div",
          { class: "segmented", role: "group", "aria-label": "Updates on this laptop" },
          LAPTOP_CHOICES.map(([id, label, tip]) =>
            h("button", hint(tip, { type: "button", "data-key": "laptop-channel-" + id, "aria-pressed": ch === id ? "true" : "false", disabled: busyNow, onclick: () => ch !== id && selfOp("channel", id) }), self.busy === "channel-" + id ? label + "…" : label),
          ),
        ),
      ]
    : null;
  const feedback = [self.note ? h("p", { class: "mode-note" }, self.note) : null, self.err ? h("p", { class: "row-error settings-error", role: "alert" }, self.err) : null];
  return row("This laptop", about, control, feedback);
}
