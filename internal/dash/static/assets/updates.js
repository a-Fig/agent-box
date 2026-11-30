// A host's row in Settings' Updates group (#329), as Murmur's Settings → About: what boxd and the tray
// run and whether that is up to date, the switch Off / On / On, nightly, and Go back to stable
// while a part runs a nightly. boxd keeps the choice in the project (user.agent-box.updates and
// user.agent-box.update-hold); the tray's updater and update-boxd.sh read it at their hourly checks.

import { h, timeEl } from "./dom.js";
import { S, post, changed, setMachine } from "./store.js";
import { hint } from "./tip.js";
import { control as button } from "./views.js";
import { newer } from "./versions.js";

export { updatesRow };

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
