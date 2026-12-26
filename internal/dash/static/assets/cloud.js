// A cloud host's page (#fleet/cloud/<name>, #280): a cloud runner (Modal or Daytona) as box last
// reported it to this boxd (dash/cloud.go): what it has spent this month against its cap, what
// runs on it, and the page's pause on cloud launches. Cloud hosts have no boxd, mode or boxes, so
// they get a page of their own rather than the PC's.
//
// Stopping a runner's jobs, and resuming a runner, take its token, which stays on the laptop
// (docs/runner-protocol.md). So those two buttons show only in box app's window, whose
// window.boxConnections runs box cloud stop and resume there (cmd/box/connections.go, #459). Its
// limits can be changed anywhere (#564): the fleet controller keeps them, and box gives them to the
// runner before it next sends a run there.

import { h, icon, timeEl, clock } from "./dom.js";
import { S, cloudID, post, applyCloud, changed, toast, inApp, call } from "./store.js";
import { hint } from "./tip.js";
import { section, empty, confirmDialog } from "./views.js";
import { hostKind } from "./host.js";
import { ours } from "./laptop.js";

export { cloudPage, cloudStatus, cloudLink, cloudLine, cloudLeave };

const CLOUD_KEY = "cloud/";

function cloudLink(c) {
  return "#fleet/" + CLOUD_KEY + encodeURIComponent(c.name);
}

const usd = (n) => "$" + (n || 0).toFixed(2);
// The sidebar's narrower money: whole dollars without the cents, so the cap fits on the line.
const usdShort = (n) => usd(n).replace(/\.00$/, "");
const count = (n) => (n || 0).toLocaleString("en-US");

// What this month costs so far: settled spend and what running jobs have run up, as box's own cap
// check counts it (cloudhost.go).
function spend(c) {
  const b = c.budget;
  return b ? (b.spentUSD || 0) + (b.runningUSD || 0) : 0;
}

// The spend without the correction typed on this page (#838): box's own estimate.
function estimate(c) {
  const a = c.spentAdjust;
  return spend(c) - (a && a.month === c.budget?.month ? a.usd : 0);
}

// One state for a cloud host, for its dot, badge and sidebar line. The page's pause comes first:
// it is the one a person here can change.
function cloudStatus(c) {
  const b = c.budget;
  const cap = b?.capUSD || 0;
  const spent = spend(c);
  if (S.cloudPaused) return { key: "paused", label: "Paused", dot: "dot-off", badge: "badge-outline", why: "Cloud launches are paused from this page, so box sends no new job to a cloud host." + (c.paused ? " The runner itself is paused too." : "") };
  if (c.paused) return { key: "paused", label: "Paused on the runner", dot: "dot-off", badge: "badge-outline", why: "The runner itself is paused, so it takes no job from any agent. " + (inApp() ? "Resume runner starts it again." : "box cloud resume, or Resume runner in box app, starts it again.") };
  if (cap > 0 && spent >= cap) return { key: "capped", label: "Cap reached", dot: "dot-bad", badge: "badge-bad", why: "This month's spend reached the runner's cap, so it takes no new job until next month or a higher cap." };
  if (cap > 0 && b.warnAt > 0 && spent / cap >= b.warnAt) return { key: "warn", label: "Near its cap", dot: "dot-warn", badge: "badge-warn", why: "This month's spend passed " + Math.round(b.warnAt * 100) + "% of the runner's cap." };
  if (c.maxConcurrent > 0 && c.running >= c.maxConcurrent) return { key: "busy", label: "Busy", dot: "dot-shared", badge: "badge-shared", why: "Every job slot on the runner is taken; the next cloud run waits for one." };
  return { key: "ready", label: "Ready", dot: "dot-on", badge: "badge-on", why: "Takes cloud jobs when the PCs have no room." };
}

// The sidebar's one line for a cloud host: its state, then its spend against the cap.
function cloudLine(c) {
  const st = cloudStatus(c);
  const cap = c.budget?.capUSD || 0;
  return st.label + (c.budget ? " · " + usdShort(spend(c)) + (cap > 0 ? " of " + usdShort(cap) : "") : "");
}

const MODES = {
  function: "Each job runs as a function call, so nothing is left to pull once it ends.",
  sandbox: "Each job runs in a sandbox the runner keeps a while, so box pull can copy what it built.",
};

let pausing = false;
let pauseErr = "";

async function togglePause() {
  if (pausing) return;
  pausing = true;
  pauseErr = "";
  changed();
  try {
    const r = await post("/api/cloud/pause", { paused: !S.cloudPaused });
    // boxd answers with its cloud fields; the controller on Cloudflare with its pause alone.
    if ("cloudPaused" in r) applyCloud(r);
    else S.cloudPaused = !!r.paused;
  } catch (e) {
    pauseErr = e.message || "Couldn't change the pause.";
  } finally {
    pausing = false;
    changed();
  }
}

function cloudLeave() {
  if (!pausing) pauseErr = "";
  if (!runnerBusy) runnerErr = null;
  if (!saving) drafts.clear(), (limitsErr = null);
}

// While box cloud runs: { name, op } of the cloud host and stop or resume. runnerErr is what went
// wrong last, for the host named.
let runnerBusy = null;
let runnerErr = null;

// box cloud stop or resume on the laptop, through box app (cmd/box/connections.go).
async function runner(op, name) {
  if (runnerBusy) return;
  runnerBusy = { name, op };
  runnerErr = null;
  changed();
  try {
    const r = await call(op, { name });
    if (r?.ok) toast(r.log || (op === "stop" ? "Stopped." : "Resumed."));
    else runnerErr = { name, text: r?.error || "That didn't work." };
  } catch (e) {
    runnerErr = { name, text: String(e?.message || e) };
  } finally {
    runnerBusy = null;
    changed();
  }
}

function confirmStop(c) {
  confirmDialog({
    title: "Stop jobs on " + c.name + "?",
    body: "The runner is paused, then every job running or queued on it is cancelled. Their work is lost, and the agents that started them see them cancelled. The runner takes no new job until you resume it here.",
    action: "Stop jobs",
    run: () => runner("stop", c.name),
  });
}

// The runner's own buttons, in box app only: Stop jobs while any run, Resume runner while paused.
function runnerButtons(c) {
  if (!inApp()) return [];
  const out = [];
  const doing = runnerBusy?.name === c.name ? runnerBusy.op : "";
  if (c.paused) {
    const tip = "Let the runner take jobs again (box cloud resume)." + (S.cloudPaused ? " Launches from this page stay paused until you resume them too." : "");
    out.push(h("button", hint(tip, { class: "btn btn-sm btn-outline", type: "button", "data-key": "cloud-resume", "aria-disabled": runnerBusy ? "true" : null, onclick: () => runner("resume", c.name) }), doing === "resume" ? "Resuming…" : "Resume runner"));
  }
  if (c.running > 0) {
    out.push(h("button", hint("Pause the runner and cancel every job running or queued on it (box cloud stop). Asks first.", { class: "btn btn-sm btn-danger-ghost", type: "button", "data-key": "cloud-stop", "aria-disabled": runnerBusy ? "true" : null, onclick: () => runnerBusy || confirmStop(c) }), doing === "stop" ? "Stopping…" : "Stop jobs"));
  }
  return out;
}

// What ends jobs already running, said where the pause is explained.
function stopHow() {
  return inApp() ? ["Stop jobs ends them."] : [h("code", null, "box cloud stop"), " ends them, as does Stop jobs in box app on the laptop."];
}

// A meter as the PC's card draws them, with a line under it. cls is "", "hot" or "full".
function meter(label, value, p, cls, tip, under, key) {
  return h(
    "div",
    { class: key === "spend" ? "cloud-spend" : null },
    h("div", { class: "meter-label" }, h("span", hint(tip, {}, "cloud-" + key), label), h("strong", { class: "num" }, value)),
    p == null ? null : h("div", { class: "bar" + (cls ? " " + cls : ""), role: "meter", "aria-label": label, "aria-valuenow": Math.round(p), "aria-valuemin": 0, "aria-valuemax": 100 }, h("i", { "data-w": p })),
    under ? h("p", { class: "meter-under" }, under) : null,
  );
}

function spendMeter(c) {
  const b = c.budget;
  if (!b) return meter("Spend this month", "not reported", null, "", "The runner didn't report a budget.", null, "spend");
  const cap = b.capUSD || 0;
  const spent = spend(c);
  const under = [];
  if (b.runningUSD > 0) under.push(usd(b.runningUSD) + " of it is jobs still running");
  if (Math.abs(spent - estimate(c)) >= 0.005) under.push("corrected by hand, box had counted " + usd(estimate(c)));
  if (b.creditUSD > 0) under.push(usd(b.creditUSD) + " of free credit" + (spent <= b.creditUSD ? " covers it so far" : ", used up"));
  if (!cap) {
    under.push("no monthly cap is set");
    return meter("Spend this month", usd(spent), null, "", "What the runner has spent this month (" + b.month + ").", under.join(" · "), "spend");
  }
  const p = Math.min(100, (spent / cap) * 100);
  const cls = spent >= cap ? "full" : b.warnAt > 0 && spent / cap >= b.warnAt ? "hot" : "";
  const tip = "What the runner has spent this month (" + b.month + "), of its monthly cap. It warns past " + Math.round((b.warnAt || 0) * 100) + "% and takes no new job at the cap.";
  return meter("Spend this month", usd(spent) + " of " + usd(cap), p, cls, tip, under.join(" · ") || null, "spend");
}

function runningMeter(c) {
  const max = c.maxConcurrent || 0;
  const p = max ? Math.min(100, (c.running / max) * 100) : null;
  return meter("Running", c.running + " of " + max, p, max && c.running >= max ? "full" : "", "Jobs running on the runner now, of the most it runs at once.", null, "running");
}

function controllerMeter(u) {
  const p = u.limit ? Math.min(100, (u.requests / u.limit) * 100) : null;
  return meter("Controller requests", count(u.requests) + " of " + count(u.limit), p, p >= 100 ? "full" : p >= 80 ? "hot" : "", "Requests the fleet controller (a free Cloudflare Worker) has answered today, of its free daily limit.", "requests today" + (u.day ? " (" + u.day + ", UTC)" : ""), "controller");
}

// The limits a person can change here. now is what the runner last reported, in the field's unit:
// null for one it doesn't report, which has no field. min and max are the controller's
// (controller/src/limits.js); a runner can have lower ones. flag is box hosts set's. The spend isn't a
// limit, but goes the same way: what is typed is the month's total, and what is sent is that less
// box's estimate, so later jobs add to it (dash.SpentAdjust).
const mins = (sec) => (sec == null ? null : Math.round((sec / 60) * 100) / 100);
const cents = (v) => Math.round(v * 100) / 100;
const LIMITS = [
  {
    name: "spentAdjust",
    flag: "spent",
    label: "Spent this month (USD)",
    // Until box reports this month's spend there is none to correct.
    now: (c) => (c.spentAdjust && c.budget?.month >= new Date(clock.now()).toISOString().slice(0, 7) ? cents(spend(c)) : null),
    wanted: (c, a) => (a.month === c.budget?.month ? cents(estimate(c) + a.usd) : null),
    send: (c, v) => ({ month: c.budget.month, usd: Math.round((v - estimate(c)) * 1e6) / 1e6 }),
    of: (v) => v,
    to: (v) => v,
    min: 0,
    max: 1e6,
    about: "box only estimates this. Type the total from the provider's own page, before any free credit, and the cap counts from it. It is most exact with no job running.",
    show: (v) => usd(v) + " spent",
  },
  { name: "capUSD", flag: "cap", label: "Monthly cap (USD)", now: (c) => (c.budget ? c.budget.capUSD || 0 : null), of: (v) => v, to: (v) => v, min: 0, max: 1e6, about: "At the cap the runner takes no new job until next month. 0 is no cap.", show: (v) => (v ? usd(v) + " a month" : "no monthly cap") },
  { name: "maxConcurrent", flag: "max-concurrent", label: "Jobs at once", now: (c) => c.maxConcurrent || null, of: (v) => v, to: (v) => v, whole: true, min: 1, max: 100, about: "A run past this waits, or goes to another host.", show: (v) => v + " at once" },
  { name: "maxTimeoutSec", flag: "max-timeout", label: "Longest run (minutes)", now: (c) => c.maxTimeoutSec || null, of: mins, to: (v) => Math.round(v * 60), min: 1 / 60, max: 1440, about: "The runner ends a job still going after this.", show: (v) => "runs up to " + mins(v) + " min" },
  { name: "keepSec", flag: "keep", label: "Kept after a job (minutes)", now: (c) => (c.mode === "sandbox" ? (c.keepSec ?? null) : null), of: mins, to: (v) => Math.round(v * 60), min: 0, max: 1440, about: "How long a sandbox stays for box pull. Its machine is paid for meanwhile, unless the provider stops it first.", show: (v) => "kept " + mins(v) + " min" },
];

const drafts = new Map(); // a cloud host's name → { limit: what is typed }, so a redraw keeps it
let saving = ""; // the host whose limits are being saved
let limitsErr = null; // { name, text } of the last save

const wanted = (c) => S.hostLimits[cloudID(c)] || {};
// What the controller wants for a field, in the field's own value, or null.
const want = (c, f) => {
  const w = wanted(c)[f.name];
  return w == null ? null : f.wanted ? f.wanted(c, w) : w;
};
const limitNow = (c, f) => (f.now(c) == null && f.wanted ? null : (want(c, f) ?? f.now(c)));

// What Save would send: the fields that differ from now, or why it can't.
function typedLimits(c) {
  const change = {};
  const typed = {}; // in the fields' own values, for box hosts set
  for (const f of LIMITS) {
    const text = drafts.get(c.name)?.[f.name];
    const now = limitNow(c, f);
    if (text == null || now == null || text === String(f.of(now))) continue;
    const v = Number(text);
    if (text === "" || !(v >= f.min && v <= f.max) || (f.whole && !Number.isInteger(v))) return { error: f.label + " must be a " + (f.whole ? "whole " : "") + "number from " + (f.min < 1 ? (f.min ? "1 second" : 0) : f.min) + " to " + count(f.max) + "." };
    if (f.to(v) === now) continue;
    typed[f.name] = f.to(v);
    change[f.name] = f.send ? f.send(c, v) : f.to(v);
  }
  return { change, typed };
}

async function saveLimits(c) {
  if (saving) return;
  const { change, typed, error } = typedLimits(c);
  limitsErr = error ? { name: c.name, text: error } : null;
  if (error || !Object.keys(change).length) {
    if (!error) drafts.delete(c.name);
    changed();
    return;
  }
  saving = c.name;
  changed();
  const id = cloudID(c);
  try {
    if (S.priorities) {
      const got = inApp() ? await call("limits", { id, limits: change }) : await post("/api/hosts/" + id + "/limits", change);
      S.hostLimits = { ...S.hostLimits, [id]: got };
      S.limitsSaved = got.at;
    } else {
      // No controller keeps them, so box app gives them to the runner itself.
      const values = Object.fromEntries(LIMITS.filter((f) => f.name in change).map((f) => [f.flag, typed[f.name] + (f.name.endsWith("Sec") ? "s" : "")]));
      const r = await call("set", { kind: c.kind, name: c.name, values });
      if (!r?.ok) throw new Error(r?.error || "That didn't work.");
    }
    drafts.delete(c.name);
    toast("Saved " + c.name + ".");
  } catch (e) {
    limitsErr = { name: c.name, text: "Not saved: " + String(e?.message || e) };
  } finally {
    saving = "";
    changed();
  }
}

// Where the limits stand: refused by the runner, on their way to it, or who set them.
function limitsLine(c) {
  const w = wanted(c);
  const waiting = LIMITS.filter((f) => want(c, f) != null && f.now(c) != null && f.now(c) !== want(c, f));
  const set = w.at ? [timeEl("ago", w.at, "Set "), w.by ? " by " + w.by : "", ". "] : [];
  if (waiting.length && c.limitsError && Date.parse(c.reportedAt) >= Date.parse(w.at)) return h("p", { class: "row-error", role: "alert" }, "The runner didn't take this change, so box sends it no runs until it is changed again: " + c.limitsError);
  if (waiting.length) return h("p", { class: "row-description", role: "status" }, ...set, "The runner still has " + waiting.map((f) => f.show(f.now(c))).join(", ") + ". box gives it the change before it next sends a run there.");
  return set.length ? h("p", { class: "row-description" }, ...set) : null;
}

function limitsSection(c) {
  const more = h("p", { class: "row-description" }, "On or Off, and where it comes in the order, are on ", h("a", { href: "#connections" }, "Connections"), ".");
  if (!S.priorities && !inApp()) {
    return section("Spend and limits", null, h("div", { class: "group" }, h("div", { class: "row" }, h("p", { class: "row-description" }, "With no fleet controller to keep them, these are changed on the laptop: in box app, or with ", h("code", null, "box hosts set <name> --cap 40"), "."))));
  }
  const busy = saving === c.name;
  const nothing = () => {
    const { change, error } = typedLimits(c);
    return !error && !Object.keys(change).length;
  };
  const save = h("button", { class: "btn btn-sm btn-primary", type: "submit", "data-key": "limits-save", disabled: busy || nothing() }, busy ? "Saving…" : "Save");
  const fields = LIMITS.filter((f) => limitNow(c, f) != null).map((f) => {
    const id = "limit-" + f.name;
    const input = h("input", { id, name: f.name, "data-key": id, type: "text", inputmode: "decimal", autocomplete: "off", "aria-describedby": id + "-about", readonly: busy, value: drafts.get(c.name)?.[f.name] ?? String(f.of(limitNow(c, f))) });
    return h("div", { class: "conn-field" }, h("label", { for: id, class: "row-title" }, f.label), h("div", { class: "field" }, input), h("p", { class: "row-description", id: id + "-about" }, f.about));
  });
  return section(
    "Spend and limits",
    null,
    h(
      "div",
      { class: "group" },
      h(
        "div",
        { class: "row" },
        limitsLine(c),
        h(
          "form",
          {
            class: "conn-form cloud-limits",
            oninput: (e) => {
              drafts.set(c.name, { ...drafts.get(c.name), [e.target.name]: e.target.value.trim() });
              save.disabled = nothing();
            },
            onsubmit: (e) => {
              e.preventDefault();
              saveLimits(c);
            },
          },
          fields,
          h("div", { class: "conn-actions" }, save),
          limitsErr?.name === c.name ? h("p", { class: "row-error", role: "alert" }, limitsErr.text) : null,
        ),
      ),
      h("div", { class: "row" }, c.kind === "modal" ? null : h("p", { class: "row-description" }, "Each laptop counts its own spend and jobs here, so with several the cap and jobs at once hold for each, and a corrected spend fits only the one that reported last."), more),
    ),
  );
}

function cloudPage(el, key) {
  const name = key.slice(CLOUD_KEY.length);
  const c = S.cloudHosts.get(name);
  const asked = !c && ours().get(name);
  if (asked) {
    const back = h("a", { class: "btn btn-sm btn-outline", href: "#connections" }, "Open Connections");
    el.replaceChildren(h("div", { class: "page" }, asked.state ? empty(asked.state === "down" ? "offline" : "cloud", name, asked.line, back) : empty("retry", "Checking " + name + "…", "This laptop's box is asking it how it is.")));
    return;
  }
  if (!c) {
    el.replaceChildren(h("div", { class: "page" }, empty("offline", "No such cloud host", "No box has reported a cloud host called " + name + " to this PC since boxd started. One shows up here once box probes it.", h("a", { class: "btn btn-sm btn-outline", href: "#overview" }, "Back to Overview"))));
    return;
  }
  const kind = hostKind(c);
  const st = cloudStatus(c);
  const paused = S.cloudPaused;
  const pauseBtn = h(
    "button",
    hint(paused ? "Let box launch cloud jobs again." : "Stop box from launching new cloud jobs, on every cloud host.", { class: "btn btn-sm " + (paused ? "btn-primary" : "btn-outline") + " cloud-pause", type: "button", "data-key": "cloud-pause", "aria-disabled": pausing ? "true" : null, "aria-pressed": paused ? "true" : "false", onclick: togglePause }),
    icon(paused ? "play" : "pause"),
    pausing ? (paused ? "Resuming…" : "Pausing…") : paused ? "Resume cloud launches" : "Pause cloud launches",
  );
  el.replaceChildren(
    h(
      "div",
      { class: "page" },
      h("div", { class: "page-head host-head" }, h("span", { class: "host-ico" }, icon(kind.icon)), h("div", { class: "host-title" }, h("div", { class: "host-name" }, h("h2", null, c.name)), h("p", null, kind.about))),
      paused ? h("div", { class: "banner", role: "status" }, icon("pause"), h("div", null, h("strong", null, "Cloud launches are paused from this page. "), "box sends no new job to a cloud host until you resume. Jobs already running go on.")) : null,
      section(
        "Now",
        null,
        h(
          "div",
          { class: "group" },
          h(
            "div",
            { class: "row" },
            h("div", { class: "machine-head" }, h("span", hint(st.why, { class: "badge " + st.badge }, "cloud-state"), h("span", { class: "dot " + st.dot }), st.label), h("span", hint(MODES[c.mode] || "", { class: "badge badge-outline" }, "cloud-mode"), c.mode || "function"), pauseBtn, ...runnerButtons(c)),
            h("p", { class: "mode-note" }, "Pausing stops new cloud launches from this page, for every agent. Jobs already running keep going. ", ...stopHow()),
            pauseErr ? h("p", { class: "row-error", role: "alert" }, pauseErr) : null,
            runnerErr?.name === c.name ? h("p", { class: "row-error", role: "alert" }, runnerErr.text) : null,
          ),
          h("div", { class: "row" }, h("div", { class: "meters cloud-meters" }, spendMeter(c), runningMeter(c), S.controller ? controllerMeter(S.controller) : null)),
          h("div", { class: "row room" }, h("span", { class: "muted" }, timeEl("ago", c.reportedAt, "Reported " + (c.reportedBy ? "from " + c.reportedBy + " " : "")), ". box reports a cloud host each time it probes one or a job on it ends.")),
        ),
      ),
      limitsSection(c),
    ),
  );
}
