// A cloud host's page (#fleet/cloud/<name>, #280): a cloud runner (Modal or Daytona) as box last
// reported it to this boxd (dash/cloud.go), with what the fleet controller counts of it for every
// laptop (#874): what it has spent this month against its cap, what runs on it, and the page's pause
// on cloud launches. Cloud hosts have no boxd, mode or boxes, so
// they get a page of their own rather than the PC's.
//
// Stopping a runner's jobs, and resuming a runner, take its token, which stays on the laptop
// (docs/runner-protocol.md). So those two buttons show only in box app's window, whose
// window.boxConnections runs box cloud stop and resume there (cmd/box/connections.go, #459). Its
// limits can be changed anywhere (#564): the fleet controller keeps them, and box gives them to the
// runner before it next sends a run there.

import { h, icon, timeEl, clock } from "./dom.js";
import { S, cloudID, jobsOf, post, applyCloud, changed, toast, inApp, call } from "./store.js";
import { hint } from "./tip.js";
import { section, empty, confirmDialog } from "./views.js";
import { hostKind } from "./host.js";
import { row } from "./settings.js";
import { ours } from "./laptop.js";

export { cloudPage, cloudRunning, queueWait, queueWaitSection, cloudStatus, cloudLink, cloudLine, spendLine, spendText, cloudLeave };

const CLOUD_KEY = "cloud/";

function cloudLink(c) {
  return "#fleet/" + CLOUD_KEY + encodeURIComponent(c.name);
}

const usd = (n) => "$" + (n || 0).toFixed(2);
// The sidebar's narrower money: whole dollars without the cents, so the cap fits on the line.
const usdShort = (n) => usd(n).replace(/\.00$/, "");
// A month's spend is box's own estimate (docs/cloud.md), so it is always shown with a ~.
const about = (money) => "~" + money;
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

// How many jobs run on it: the controller's count for every laptop, which boxd reads once a minute,
// or without one the runner's own, which box reports before a launch; and the jobs sent there since.
// A job's start is when box was asked for it, so one that waited in the queue shows at the next
// count. A job whose end nobody saw stays running here, so the count is trusted over older ones; a
// minute's grace on the runner's, as boxd's cloudJobGrace, as a probe takes a while.
function cloudRunning(c) {
  const js = jobsOf((j) => j.state === "running" && j.machine === "cloud/" + c.name);
  const since = (c.counted ? clock.now() : Date.parse(c.reportedAt)) - 60e3;
  const recent = js.filter((j) => Date.parse(j.startedAt) > since).length;
  return Math.max(c.running || 0, Math.min(js.length, (c.running || 0) + recent));
}

// The minutes a run waits for another host before it may go to the one with this ID (#886), or 0.
function queueWait(id) {
  return S.priorities ? mins(S.hostLimits[id]?.queueWaitSec ?? 0) : 0;
}

// One state for a cloud host, for its dot, badge and sidebar line. The page's pause comes first:
// it is the one a person here can change.
function cloudStatus(c) {
  const b = c.budget;
  const cap = b?.capUSD || 0;
  const spent = spend(c);
  if (S.cloudPaused) return { key: "paused", label: "Paused", dot: "dot-off", badge: "badge-outline", why: "Cloud launches are paused from this page, so box sends no new job to a cloud host." + (c.paused ? " The runner itself is paused too." : "") };
  if (c.paused) return { key: "paused", label: "Paused on the runner", short: "Paused", dot: "dot-off", badge: "badge-outline", why: "The runner itself is paused, so it takes no job from any agent. " + (inApp() ? "Resume runner starts it again." : "box cloud resume, or Resume runner in box app, starts it again.") };
  if (cap > 0 && spent >= cap) return { key: "capped", label: "Cap reached", dot: "dot-bad", badge: "badge-bad", why: "This month's spend reached the cap, so it takes no new job until next month or a higher cap." };
  if (cap > 0 && b.warnAt > 0 && spent / cap >= b.warnAt) return { key: "warn", label: "Near its cap", short: "Near cap", dot: "dot-warn", badge: "badge-warn", why: "This month's spend passed " + Math.round(b.warnAt * 100) + "% of the cap." };
  if (c.maxConcurrent > 0 && cloudRunning(c) >= c.maxConcurrent) return { key: "busy", label: "Busy", dot: "dot-shared", badge: "badge-shared", why: "Every job slot there is taken; the next cloud run waits for one." };
  return { key: "ready", label: "Ready", dot: "dot-on", badge: "badge-on", why: "Takes cloud jobs when the PCs have no room." };
}

// The sidebar's one line for a cloud host: its state, then its spend against the cap.
function cloudLine(c) {
  const st = cloudStatus(c);
  return [st.short || st.label, spendLine(c)].filter(Boolean).join(" · ");
}

// This month's spend, of the cap if there is one; "" from a host that reports no budget.
function spendLine(c) {
  const cap = c.budget?.capUSD || 0;
  return c.budget ? about(usdShort(spend(c))) + (cap > 0 ? " of " + usdShort(cap) : "") : "";
}

// A line with its spend, the ~$ figure, as a hint that says it is an estimate. The line can be
// cloudLine's or box's own (cmd/box/connections.go). term is hint's.
function spendText(line, term) {
  const [, before, money, after] = /^(.*?)(~\$[\d.]+)(.*)$/.exec(line) || [];
  if (!money) return line;
  return [before, h("span", hint("box's estimate, from the provider's list prices. The real bill can differ.", {}, term), money), after];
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
  if (cloudRunning(c) > 0) {
    out.push(h("button", hint("Pause the runner and cancel every job running or queued on it (box cloud stop). Asks first.", { class: "btn btn-sm btn-danger-ghost", type: "button", "data-key": "cloud-stop", "aria-disabled": runnerBusy ? "true" : null, onclick: () => runnerBusy || confirmStop(c) }), doing === "stop" ? "Stopping…" : "Stop jobs"));
  }
  return out;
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

// Parts of a line, as h's kids, with a dot between them; null with none.
const dotted = (parts) => (parts.length ? parts.map((p, i) => [i ? " · " : null, p]) : null);

function spendMeter(c) {
  const b = c.budget;
  if (!b) return meter("Spend this month", "not reported", null, "", "The runner didn't report a budget.", null, "spend");
  const cap = b.capUSD || 0;
  const spent = spend(c);
  const under = [];
  if (b.runningUSD > 0) under.push(spendText(about(usd(b.runningUSD)) + " of it is jobs still running", "cloud-running-estimate"));
  if (Math.abs(spent - estimate(c)) >= 0.005) under.push(spendText("corrected by hand, box had counted " + about(usd(estimate(c))), "cloud-own-estimate"));
  if (b.creditUSD > 0) under.push(usd(b.creditUSD) + " of free credit" + (spent <= b.creditUSD ? " covers it so far" : ", used up"));
  if (!cap) {
    under.push("no monthly cap is set");
    return meter("Spend this month", spendText(about(usd(spent)), "cloud-estimate"), null, "", "What jobs here have cost this month (" + b.month + "), from every laptop.", dotted(under), "spend");
  }
  const p = Math.min(100, (spent / cap) * 100);
  const cls = spent >= cap ? "full" : b.warnAt > 0 && spent / cap >= b.warnAt ? "hot" : "";
  const tip = "What jobs here have cost this month (" + b.month + "), from every laptop, of the monthly cap. It warns past " + Math.round((b.warnAt || 0) * 100) + "% and takes no new job at the cap.";
  return meter("Spend this month", spendText(about(usd(spent)) + " of " + usd(cap), "cloud-estimate"), p, cls, tip, dotted(under), "spend");
}

function runningMeter(c) {
  const max = c.maxConcurrent || 0;
  const n = cloudRunning(c);
  const p = max ? Math.min(100, (n / max) * 100) : null;
  // The button that ends them is in box app only.
  const under = n > 0 && !inApp() ? [h("code", null, "box cloud stop --host " + (/^[\w.-]+$/.test(c.name) ? c.name : '"' + c.name + '"')), " ends running jobs and pauses the runner"] : null;
  return meter("Running", n + " of " + max, p, max && n >= max ? "full" : "", "Jobs running here now, from every laptop, of the most at once.", under, "running");
}

// Under the meters: how old they are, and the fleet controller's own requests, which aren't this
// host's.
function reportLine(c) {
  const u = S.controller;
  const near = u?.limit && u.requests / u.limit >= 0.8;
  return h(
    "div",
    { class: "row room" },
    h("span", null, h("span", hint("box reports a cloud host each time it probes one or a job on it ends.", {}, "cloud-reported"), "Reported"), timeEl("ago", c.reportedAt, (c.reportedBy ? " from " + c.reportedBy : "") + " ")),
    u ? h("span", { class: "cloud-requests" + (near ? " near" : "") }, h("span", hint("Requests the fleet controller (a free Cloudflare Worker) has answered today" + (u.day ? " (" + u.day + ", UTC)" : "") + ", of its free daily limit.", {}, "cloud-controller"), "Controller"), ": " + count(u.requests) + " of " + count(u.limit) + " requests today") : null,
  );
}

// The limits a person can change here. now is what the runner last reported, in the field's unit:
// null for one it doesn't report, which has no field. min and max are the controller's
// (controller/src/limits.js); a runner can have lower ones. flag is box hosts set's. The spend isn't a
// limit, but goes the same way: what is typed is the month's total, and what is sent is that less
// box's estimate, so later jobs add to it (dash.SpentAdjust).
const mins = (sec) => (sec == null ? null : Math.round((sec / 60) * 100) / 100);
const cents = (v) => Math.round(v * 100) / 100;
const money = (v) => (Number.isInteger(v) ? String(v) : v.toFixed(2));
const LIMITS = [
  {
    name: "spentAdjust",
    flag: "spent",
    label: "Spent this month",
    unit: "$",
    // Until box reports this month's spend there is none to correct.
    now: (c) => (c.spentAdjust && c.budget?.month >= new Date(clock.now()).toISOString().slice(0, 7) ? cents(spend(c)) : null),
    wanted: (c, a) => (a.month === c.budget?.month ? cents(estimate(c) + a.usd) : null),
    send: (c, v) => ({ month: c.budget.month, usd: Math.round((v - estimate(c)) * 1e6) / 1e6 }),
    of: money,
    to: (v) => v,
    min: 0,
    max: 1e6,
    about: ["An ", "estimate", ". Correct it with the total on the provider's own page."],
    tip: "Type the total before any free credit. The cap counts from it and later jobs add to it, until the month ends. It is most exact with no job running.",
    show: (v) => about(usd(v)) + " spent",
  },
  { name: "capUSD", flag: "cap", label: "Monthly cap", unit: "$", now: (c) => (c.budget ? c.budget.capUSD || 0 : null), of: money, to: (v) => v, min: 0, max: 1e6, about: "No new jobs past this until next month. 0 is no cap.", show: (v) => (v ? usd(v) + " a month" : "no monthly cap") },
  { name: "maxConcurrent", flag: "max-concurrent", label: "Jobs at once", now: (c) => c.maxConcurrent || null, of: (v) => v, to: (v) => v, whole: true, min: 1, max: 100, about: "More wait, or go to another host.", show: (v) => v + " at once" },
  { name: "maxTimeoutSec", flag: "max-timeout", label: "Longest run", unit: "min", now: (c) => c.maxTimeoutSec || null, of: mins, to: (v) => Math.round(v * 60), min: 1 / 60, max: 1440, about: "A job still going after this is ended.", show: (v) => "runs up to " + mins(v) + " min" },
  { name: "keepSec", flag: "keep", label: "Kept after a job", unit: "min", now: (c) => (c.mode === "sandbox" ? (c.keepSec ?? null) : null), of: mins, to: (v) => Math.round(v * 60), min: 0, max: 1440, about: ["How long ", "box pull", " can still copy files."], show: (v) => "kept " + mins(v) + " min", tip: "The sandbox's machine is paid for meanwhile, unless the provider stops it first." },
  // The fleet controller's own, which no runner gets, so any host can have it (#886).
  { name: "queueWaitSec", flag: "queue-wait", label: "Queue wait", unit: "min", now: (c) => (S.priorities ? (S.hostLimits[cloudID(c)]?.queueWaitSec ?? 0) : null), of: mins, to: (v) => Math.round(v * 60), min: 0, max: 1440, about: ["A job waits this long for ", "another host", " before it can come here."], show: (v) => "after " + mins(v) + " min in the queue", tip: "It counts only while a host with a shorter wait can run the job, even if that one is full now. The shorter wait is taken off this one." },
];

const drafts = new Map(); // a cloud host's name → { limit: what is typed }, so a redraw keeps it
let saving = ""; // the host whose limits are being saved
let sending = {}; // what is being saved for it: the page shows it as set meanwhile
let limitsErr = null; // { name, text } of the last save

const wanted = (c) => ({ ...S.hostLimits[cloudID(c)], ...(saving === c.name ? sending : null) });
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
    if (text === "" || !(v >= f.min && v <= f.max) || (f.whole && !Number.isInteger(v))) return { error: f.label + " must be a " + (f.whole ? "whole " : "") + "number from " + (f.min < 1 ? (f.min ? "1 second" : 0) : f.min) + " to " + count(f.max) + (f.unit === "min" ? " minutes." : f.unit === "$" ? " dollars." : ".") };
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
  // The page takes the change at once, and gives back what was typed if it isn't saved.
  const sent = drafts.get(c.name);
  drafts.delete(c.name);
  saving = c.name;
  sending = change;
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
    toast("Saved " + c.name + ".");
  } catch (e) {
    const why = "Not saved: " + String(e?.message || e);
    drafts.set(c.name, { ...sent, ...drafts.get(c.name) });
    limitsErr = { name: c.name, text: why };
    if (location.hash !== (c.link ?? cloudLink(c))) toast(c.name + ": " + why, true); // its page was left
  } finally {
    saving = "";
    changed();
  }
}

// Where the limits stand: refused by the runner, on their way to it, or who set them.
function limitsLine(c) {
  if (saving === c.name) return h("p", { class: "row-description", role: "status" }, "Saving…");
  const w = wanted(c);
  // The controller holds a host it counts to these itself, so they don't wait for its runner.
  const here = c.counted ? ["spentAdjust", "capUSD", "maxConcurrent"] : [];
  const waiting = LIMITS.filter((f) => !here.includes(f.name) && want(c, f) != null && f.now(c) != null && f.now(c) !== want(c, f));
  const set = w.at ? [timeEl("ago", w.at, "Set "), w.by ? " by " + w.by : "", ". "] : [];
  if ((waiting.length || c.counted) && c.limitsError && Date.parse(c.reportedAt) >= Date.parse(w.at)) return h("p", { class: "row-error", role: "alert" }, "The runner didn't take this change, so box sends it no runs until it is changed again: " + c.limitsError);
  if (waiting.length) return h("p", { class: "row-description", role: "status" }, ...set, "The runner still has ", spendText(waiting.map((f) => f.show(f.now(c))).join(", "), "cloud-still-estimate"), ". box gives it the change " + (inApp() && S.priorities ? "now, or " : "") + "before it next sends a run there.");
  return set.length ? h("p", { class: "row-description" }, ...set) : null;
}

const UNITS = { $: " (USD)", min: " (minutes)" };

// One limit, as a Settings row: what it is on the left, its box on the right. With a tip, about is
// in three parts and the middle one carries it.
function limitRow(c, f) {
  const id = "limit-" + f.name;
  const input = h("input", { id, name: f.name, "data-key": id, type: "text", inputmode: "decimal", autocomplete: "off", "aria-label": f.label + (UNITS[f.unit] || ""), "aria-describedby": id + "-about", value: drafts.get(c.name)?.[f.name] ?? String(f.of(limitNow(c, f))) });
  const unit = f.unit && h("span", { class: "limit-unit", "aria-hidden": "true" }, f.unit);
  return row(h("label", { for: id }, f.label), h("span", { id: id + "-about" }, f.tip ? [f.about[0], h("span", hint(f.tip, {}, id), f.about[1]), f.about[2]] : f.about), h("div", { class: "field limit-field" }, f.unit === "$" ? unit : null, input, f.unit === "$" ? null : unit));
}

// An overflow PC's page has the queue wait alone: its other limits are its own boxd's.
function queueWaitSection(m) {
  const c = { id: m.controllerId || m.id, name: m.name || m.id, pc: true, link: location.hash };
  if (!S.priorities || !(m.config?.overflow || S.hostLimits[c.id]?.queueWaitSec)) return null;
  return limitsSection(c);
}

function limitsSection(c) {
  if (!S.priorities && !inApp()) {
    return section("Spend and limits", null, h("div", { class: "group" }, h("div", { class: "row" }, h("p", { class: "row-description" }, "With no fleet controller to keep them, these are changed on the laptop: in box app, or with ", h("code", null, "box hosts set <name> --cap 40"), "."))));
  }
  const busy = saving === c.name;
  let err = limitsErr?.name === c.name ? h("p", { class: "row-error", role: "alert" }, limitsErr.text) : null;
  const line = limitsLine(c);
  const actions = h(
    "div",
    { class: "row-control" },
    h("button", { class: "btn btn-sm btn-ghost", type: "button", "data-key": "limits-discard", onclick: (e) => (e.currentTarget.form.focus(), drafts.delete(c.name), (limitsErr = null), changed()) }, "Discard"),
    h("button", { class: "btn btn-sm btn-primary", type: "submit", "data-key": "limits-save", disabled: busy }, "Save"),
  );
  const foot = h("div", { class: "row limits-foot" }, h("div", null, line, err), actions);
  // Save and Discard are there only while something typed differs. What is typed during a save
  // waits for it to end.
  const show = () => {
    const { change, error } = typedLimits(c);
    actions.hidden = !error && !Object.keys(change).length;
    foot.hidden = actions.hidden && !line && !err;
  };
  show();
  return section(
    c.pc ? "Overflow" : "Spend and limits",
    h("a", { href: "#connections" }, "Reorder or turn off"),
    h(
      "form",
      {
        class: "group limits",
        // Discard and Save go away once pressed, so the focus moves here and Tab goes on from it.
        tabindex: -1,
        "data-key": "limits",
        oninput: (e) => {
          err?.remove(); // it was about what was typed before
          err = limitsErr = null;
          drafts.set(c.name, { ...drafts.get(c.name), [e.target.name]: e.target.value.trim() });
          show();
        },
        onsubmit: (e) => {
          e.preventDefault();
          if (document.activeElement?.type === "submit") e.currentTarget.focus();
          saveLimits(c);
        },
      },
      LIMITS.filter((f) => limitNow(c, f) != null).map((f) => limitRow(c, f)),
      foot,
    ),
  );
}

function cloudPage(el, key) {
  const name = key.slice(CLOUD_KEY.length);
  const c = S.cloudHosts.get(name);
  const asked = !c && ours().get(name);
  if (asked) {
    const back = h("a", { class: "btn btn-sm btn-outline", href: "#connections" }, "Open Connections");
    el.replaceChildren(h("div", { class: "page" }, asked.state ? empty(asked.state === "down" ? "offline" : "cloud", name, spendText(asked.line, "cloud-estimate"), back) : empty("retry", "Checking " + name + "…", "This laptop's box is asking it how it is.")));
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
    hint(paused ? "Let box launch cloud jobs again." : "Stop box from launching new cloud jobs, on every cloud host and for every agent. Jobs already running go on.", { class: "btn btn-sm " + (paused ? "btn-primary" : "btn-outline") + " cloud-pause", type: "button", "data-key": "cloud-pause", "aria-disabled": pausing ? "true" : null, "aria-pressed": paused ? "true" : "false", onclick: togglePause }),
    icon(paused ? "play" : "pause"),
    pausing ? (paused ? "Resuming…" : "Pausing…") : paused ? "Resume cloud launches" : "Pause cloud launches",
  );
  el.replaceChildren(
    h(
      "div",
      { class: "page" },
      h(
        "div",
        { class: "page-head host-head cloud-head" },
        h("span", { class: "host-ico" }, icon(kind.icon)),
        h(
          "div",
          { class: "host-title" },
          h("div", { class: "host-name" }, h("h2", null, c.name), h("span", hint(st.why, { class: "badge " + st.badge }, "cloud-state"), h("span", { class: "dot " + st.dot }), st.label)),
          h("p", null, kind.label + ", ", h("span", hint(MODES[c.mode] || "", {}, "cloud-mode"), (c.mode || "function") + " mode"), ". Takes jobs when the PCs have no room."),
        ),
        h("div", { class: "row-control" }, ...runnerButtons(c), pauseBtn),
      ),
      pauseErr ? h("p", { class: "row-error", role: "alert" }, pauseErr) : null,
      runnerErr?.name === c.name ? h("p", { class: "row-error", role: "alert" }, runnerErr.text) : null,
      paused ? h("div", { class: "banner", role: "status" }, icon("pause"), h("div", null, h("strong", null, "Cloud launches are paused from this page. "), "box sends no new job to a cloud host until you resume. Jobs already running go on.")) : null,
      h("div", { class: "group" }, h("div", { class: "row" }, h("div", { class: "meters cloud-meters" }, spendMeter(c), runningMeter(c))), reportLine(c)),
      limitsSection(c),
    ),
  );
}
