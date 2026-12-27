// Boxes and Jobs, and the rows and controls Overview (overview.js) and the hosts' pages share. Each view has mount, which builds it when it
// opens, and update, which redraws it when something changes; a view with an input or a log
// redraws only around them, so typing and scrolling survive the stream's events.

import { h, icon, clock, dur, bytes, pct, shortRepo, plural, stamp, hhmm, timeEl } from "./dom.js";
import { S, api, post, start, cloudID, inApp, call, changed, toast, jobsOf, boxOf, machineOf, setMachine, trayAlive, noTray } from "./store.js";
import { hint, hideTip } from "./tip.js";
import { jobUse } from "./usage.js";
import { hostKind, hostLink } from "./host.js";
import { cloudLink } from "./cloud.js";

export { boxes, jobs, jobsHref, modeDot, jobDetail, confirmDialog, checkDialog, empty, section, modeLabel, machineCard, banners, runningRow, boxRow, queued, queueSection, queueLines, waitFacts, control, modeSwitch, cancelJob, elapsed, result, ranOn, roomFor, roomHeld, jobLink, sizeLabel, isCloud, hostOf, untitled, enforcerName, tailsOpen, setTails, HELD, MODE_HINTS, RESULT_HINTS };

const MODES = [
  ["full", "Full"],
  ["shared", "Shared"],
  ["mypc", "My PC"],
];
const KINDS = ["go-test", "go-build", "js-test", "py-test", "gradle", "build", "gpu", "other"];
const RESULTS = ["pass", "fail", "cancelled", "lost"];

function modeLabel(m) {
  return (MODES.find(([id]) => id === m) || [m, m])[1];
}

// Hints (tip.js) for agent-box's words and controls, written for someone who hasn't read the docs.
// Each says what the code does: internal/mode for the modes, internal/boxd for the controls.
const MODE_HINTS = {
  full: "Boxes can use the full project cap (almost three times as many as Shared), at higher priority. Best when nobody is using the PC.",
  shared: "Boxes share the machine with you: about a third as many as Full, at normal priority, so the PC stays responsive. Box sizes stay the same.",
  mypc: "Pauses every box (and stops GPU boxes) so the PC is all yours; new runs queue or are refused. Jobs paused over 15 minutes (4 hours if swapped) are lost.",
};
const RESULT_HINTS = {
  pass: "The command exited 0.",
  fail: "The command exited with a code other than 0 or 130: usually tests failed or a build broke.",
  cancelled: "Exit 130: the job was cancelled, from this page or by its agent, or the command was interrupted.",
  lost: "No exit code was read: its box was deleted, stopped or went away while it ran, nothing reported its end from a cloud host, or, still queued, it was dropped without starting.",
};

// What an exit code means here. 124 is box's when --timeout fired (cmd/box exitTimeout), but a
// command can exit 124 itself, so the hint says both. box
// also exits 75 when it couldn't run a job now, but such a run is never a job here (History counts
// it as refused), and a job paused or lost shows as that, so a finished job's 75 is the command's.
function exitHint(code) {
  if (code === 0) return RESULT_HINTS.pass;
  if (code === 130) return RESULT_HINTS.cancelled;
  if (code === 124) return "Exit 124: the run hit its time limit (--timeout) and box killed it, or the command itself exited 124.";
  if (code === 75) return "The command itself exited 75.";
  return "The command exited " + code + ": usually tests failed or a build broke.";
}

// Shared pieces.

function section(title, aside, ...body) {
  return h("section", { class: "section" }, h("div", { class: "section-head" }, h("h2", { class: "section-title" }, title), aside && h("span", { class: "section-aside" }, aside)), ...body);
}

function empty(ico, title, line, ...extra) {
  return h("div", { class: "empty" }, h("span", { class: "empty-ico" }, icon(ico)), h("p", { class: "empty-title" }, title), line && h("p", { class: "empty-line" }, line), ...extra);
}

function result(j) {
  if (j.state === "lost") return "lost";
  if (j.state !== "done" || j.exit == null) return "";
  return j.exit === 0 ? "pass" : j.exit === 130 ? "cancelled" : "fail";
}

// A job's badge sits inside the row's link on Jobs, where a tab stop of its own would
// be a second one for the same row: there it is the link's inner hint (tip.js), shown when the
// keyboard focuses the link.
function jobBadge(j, term = false) {
  const tip = (text, props) => hint(text, props, term || "inner");
  switch (j.state) {
    case "running":
      return h("span", tip("The command is running now.", { class: "badge badge-info" }), h("span", { class: "dot dot-on" }), "running");
    case "paused":
      return h("span", tip("Its box is paused because the PC is in My PC. It carries on if the mode goes back to Shared or Full within 15 minutes (longer once its memory is moved to swap); after that it is lost. It can't be cancelled while its box is paused.", { class: "badge badge-warn" }), "paused");
    case "lost":
      return h("span", tip(RESULT_HINTS.lost, { class: "badge badge-warn" }), "lost");
  }
  const r = result(j);
  const cls = { pass: "badge-on", fail: "badge-bad", cancelled: "" }[r] ?? "";
  return h("span", r ? tip(exitHint(j.exit), { class: "badge " + cls }) : { class: "badge " + cls }, r === "fail" ? "exit " + j.exit : r);
}

const BOX_STATE_HINTS = {
  frozen: "Paused because the host is in My PC mode. Resumes when switched back to Shared or Full.",
  stopped: "Stopped (for example, idle-cooled between runs, saved after a throwaway job, or stopped by My PC: GPU boxes immediately, others after 15 minutes paused or 4 hours once swapped). Any running job is lost.",
};

function boxBadge(b) {
  const cls = { running: "badge-on", frozen: "badge-warn", stopped: "" }[b.state] ?? "";
  const tip = BOX_STATE_HINTS[b.state];
  return h("span", tip ? hint(tip, { class: "badge " + cls }, "box-" + b.name + "-state") : { class: "badge " + cls }, b.state);
}

// The reason is the job's headline; a job from before box run asked has none.
function reasonEl(j, cls = "row-title") {
  return j.reason ? h("p", { class: cls }, j.reason) : h("p", { class: cls + " no-reason" }, "no reason given");
}

function elapsed(j) {
  if (!j.endedAt) return timeEl("elapsed", j.startedAt);
  return dur((Date.parse(j.endedAt) - Date.parse(j.startedAt)) / 1000);
}

// ranOn says whether j ran on b, as dash.Job.RanOn does: by the box's uid, which a later box of the
// name doesn't share. jobBox is the box j ran on while it is there.
function ranOn(j, b) {
  return !!j.boxUid && j.box === b.name && j.machine === b.machine && j.boxUid === b.uid;
}
function jobBox(j) {
  const b = boxOf(j.machine, j.box);
  return b && ranOn(j, b) ? b : null;
}

// A job's box and size. A cloud job has no box: it has a container of its own.
function boxName(j) {
  return [isCloud(j.machine) ? "" : j.box, j.size ? sizeLabel(j.size, j.gpu) : ""].filter(Boolean).join(" · ");
}

function sizeLabel(size, gpu, sep = " ") {
  return size + (gpu && size !== "gpu" ? sep + "GPU" : "");
}

// Where a box or job runs, from its machine: a PC's ID, or "cloud/" and a cloud host's name
// (dash.CloudMachine). A name nobody reported since boxd started is still shown. A PC on a boxd from
// before #753 leaves a queued job's machine empty, which can only mean itself.
const CLOUD_MACHINE = "cloud/";
function isCloud(id) {
  return !!id?.startsWith(CLOUD_MACHINE);
}
function hostOf(id) {
  if (isCloud(id)) {
    const name = id.slice(CLOUD_MACHINE.length);
    const c = S.cloudHosts.get(name) || { name, kind: "cloud" };
    return { name, icon: hostKind(c).icon, href: cloudLink(c) };
  }
  const m = machineOf(id) || (!id && S.machines.size === 1 ? [...S.machines.values()][0] : null);
  return m ? { name: m.name || m.id, icon: hostKind(m).icon, href: hostLink(m) } : { name: id || "unknown host", icon: "monitor", href: null };
}
function hostEl(id, tip, key) {
  const o = hostOf(id);
  return h("span", hint(tip, { class: "meta-host" }, key), icon(o.icon), o.name);
}
function hostLinkEl(id) {
  const o = hostOf(id);
  return o.href ? h("a", { href: o.href }, o.name) : o.name;
}
// The hosts to filter Jobs by, as [machine, name]: those that report, and cloud hosts that only have
// jobs, as after a restart of boxd, which forgets the hosts but not their jobs (#846).
function hostChoices() {
  const cloud = [...S.jobs.values()].map((j) => j.machine).filter(isCloud);
  const ids = new Set([...S.machines.keys(), ...[...S.cloudHosts.keys()].map((n) => CLOUD_MACHINE + n), ...cloud.sort()]);
  return [...ids].map((id) => [id, hostOf(id).name]);
}
function jobHost(j) {
  const tip = j.state === "queued" ? "The host whose queue it waits in." : (j.endedAt ? "The host it ran on" : "The host it runs on") + (isCloud(j.machine) ? ", in the cloud." : ".");
  return hostEl(j.machine, tip, "job-" + j.key + "-host");
}

// linked makes the agent a link to its jobs; a row is a link itself and can't hold one.
function jobMeta(j, linked) {
  const agent = j.agent?.session;
  return h(
    "div",
    { class: "meta" },
    h("span", null, icon("user"), agent && linked ? h("a", { href: jobsHref({ agent }), title: "This agent's jobs", "data-key": "job-" + j.key + "-agent" }, agent) : agent || "unknown agent", j.agent?.client ? h("span", { class: "muted" }, "· " + j.agent.client) : null),
    h("span", null, icon("branch"), shortRepo(j.repo), j.branch ? "@" + j.branch : ""),
    jobHost(j),
    boxName(j) && h("span", null, icon("box"), boxName(j)),
    h("span", { title: stamp(j.startedAt) }, icon("clock"), j.state === "running" || j.state === "paused" ? elapsed(j) : [timeEl("ago", j.endedAt || j.startedAt), " · took " + elapsed(j)]),
  );
}

function lastLines(text, n) {
  const lines = (text || "").replace(/\n$/, "").split("\n");
  return lines.slice(-n).join("\n");
}

// Actions in flight, by what they act on, so a button drawn again while its request is out stays
// disabled and the action isn't sent twice.
const busy = new Set();

function jobLink(j) {
  return "#jobs/" + encodeURIComponent(j.key);
}

// Controls. Each goes through act, which keeps the button busy and says what failed. key is what
// it acts on, or that and the control pressed, such as one mode of a host's switch.

async function act(key, fn, done) {
  const keys = [].concat(key);
  if (busy.has(keys[0])) return;
  for (const k of keys) busy.add(k);
  changed();
  try {
    const out = await fn();
    done?.(out);
  } catch (e) {
    toast(e.message || "That didn't work.", true);
  } finally {
    for (const k of keys) busy.delete(k);
    changed();
  }
}

// A control: its data-key lets the page put the focus back on it after a redraw, and host is the
// machine it acts on, which post names to the controller. A control in flight is disabled.
//
// On Cloudflare (docs/dashboard-cloud.md, phase B) a control waits for its host up to a minute, so
// the one in flight says it is working (aria-busy). One the controller doesn't carry (it has no
// host: the update check) is drawn as it is, disabled, and says so; it stays focusable
// and hoverable (aria-disabled, not disabled), so its tip can say why. A host not heard from for 3
// minutes keeps its controls, and their tip says the click may expire. working says it is in flight
// for a control whose module keeps its own busy state (updates.js, keep.js).
const PC_ONLY = "This control is on the PC's own dashboard: the controller doesn't carry it.";
const ASLEEP = "The controller hasn't heard from this host for a few minutes. If it is asleep, the click expires after a minute and nothing is done.";
function control(key, props, ...kids) {
  const { host, working: own, ...rest } = props;
  if (S.cloud && !host) {
    const { onclick, disabled, title, ...r } = rest;
    return h("button", hint(PC_ONLY, { ...r, type: "button", "data-key": key, "aria-disabled": "true" }), ...kids);
  }
  const working = own || busy.has(key);
  let p = { ...rest, "data-key": key, disabled: rest.disabled || working };
  if (S.cloud) {
    p["aria-busy"] = working ? "true" : null;
    if (machineOf(host)?.stale) {
      const { title, ...r } = p;
      p = hint(r["data-tip"] ? r["data-tip"] + "\n" + ASLEEP : ASLEEP, r);
    }
  }
  return h("button", p, ...kids);
}

// The open confirm, if any. valid says whether what it acts on is still the thing it was opened
// for; after each redraw checkDialog closes it if not, so a click can't land on a replacement.
let dialog = null;

function checkDialog() {
  if (dialog && !dialog.valid()) {
    const { close, goneText } = dialog;
    close();
    toast(goneText);
  }
}

// body is text, or nodes for more than a line; cancel names the button that backs out.
function confirmDialog({ title, body, action, danger = true, run, valid = () => true, goneText = "That changed while the dialog was open.", cancel = "Keep it" }) {
  let close = () => {};
  const go = h("button", { class: "btn btn-sm " + (danger ? "btn-danger" : "btn-primary"), onclick: () => (close(), run()) }, action);
  const scrim = h(
    "div",
    { class: "scrim", onclick: (e) => e.target === scrim && close() },
    h("div", { class: "dialog", role: "alertdialog", "aria-modal": "true", "aria-labelledby": "dlg-t" }, h("h2", { id: "dlg-t" }, title), typeof body === "string" ? h("p", null, body) : body, h("div", { class: "dialog-actions" }, h("button", { class: "btn btn-sm btn-ghost", onclick: () => close() }, cancel), go)),
  );
  close = openDialog(scrim, valid, goneText);
  go.focus();
}

// Shows scrim as the open dialog, closed by Escape, and returns its close. On close the focus goes
// back to what opened it, found again by its data-key, since a redraw may have replaced it.
function openDialog(scrim, valid, goneText) {
  const opener = document.activeElement?.closest?.("[data-key]")?.dataset.key;
  const close = () => {
    if (!scrim.isConnected) return;
    scrim.remove();
    document.removeEventListener("keydown", onKey);
    // A late close of a dialog another has replaced leaves that one's entry alone.
    if (dialog?.close === close) dialog = null;
    const back = opener && document.querySelector(`[data-key="${CSS.escape(opener)}"]`);
    (back || document.querySelector(".content"))?.focus?.({ preventScroll: true });
  };
  const onKey = (e) => {
    if (e.key === "Escape") close();
  };
  dialog?.close();
  hideTip(); // a tap on the button that opened it showed its hint, which would sit on the dialog
  document.addEventListener("keydown", onKey);
  document.body.append(scrim);
  dialog = { close, valid, goneText };
  return close;
}

// A box is one generation of a name: the box of that name made at createdAt. Controls send it,
// and boxd refuses with 409 "gone" when the box of that name now is another.
function sameBox(b) {
  const now = boxOf(b.machine, b.name);
  return !!now && now.createdAt === b.createdAt;
}

function setMode(m, mode) {
  act(
    ["mode-" + m.id, "mode-" + m.id + "-" + mode],
    () => post("/api/mode", { mode }, m.id),
    (machine) => setMachine(machine),
  );
}

function cancelJob(j) {
  confirmDialog({
    valid: () => ["running", "paused"].includes(S.jobs.get(j.key)?.state),
    goneText: "The job ended before it was cancelled.",
    title: "Cancel this job?",
    body: "Its command on " + j.box + " is killed and the job ends with exit 130. The agent that started it sees it cancelled.",
    action: "Cancel job",
    run: () => act("cancel-" + j.key, () => post("/api/jobs/" + encodeURIComponent(j.key) + "/cancel", {}, j.machine), (job) => job?.key && S.jobs.set(job.key, job)),
  });
}

// Deleting asks first only when a job on the box would be interrupted, or ended so recently that boxd
// may still be copying its log and files off (#247, dash.RecentJobWindow).
const RECENT_MS = 2 * 60 * 1000;
// The boxes boxd refused to delete unconfirmed, for a job this page didn't know of.
const refusedDelete = new Set();

// The dialog opens on the click or not at all: a reply can take a minute on Cloudflare, and a dialog
// it opened would land on whatever the user is doing by then. So a refusal is a toast, and the next
// click asks. On Cloudflare its body can come cut off, with no code.
function deleteBox(b) {
  const now = clock.now();
  // A job that is starting has no box uid yet: it is the queued one that waits for nothing.
  const starting = (j) => j.state === "queued" && !j.why && j.box === b.name && j.machine === b.machine;
  const active = jobsOf((j) => starting(j) || (ranOn(j, b) && ["running", "paused"].includes(j.state))).length;
  const recent = jobsOf((j) => ranOn(j, b) && ["done", "lost"].includes(j.state) && Date.parse(j.endedAt) <= now && Date.parse(j.endedAt) > now - RECENT_MS).length;
  const box = boxKey(b);
  const send = (confirmed) =>
    act(
      boxKeyOf("del", b),
      () =>
        post("/api/boxes/" + encodeURIComponent(b.name) + "/delete", { createdAt: b.createdAt, confirmed }, b.machine).catch((e) => {
          if (confirmed || !["needs-confirmation", "http-409"].includes(e.code)) throw e;
          refusedDelete.add(box);
          throw new Error("A job on " + b.name + " is still working or just ended, so nothing was deleted. Click Delete again to confirm.");
        }),
      () => S.boxes.delete(b.machine + "/" + b.name),
    );
  if (!active && !recent && !refusedDelete.has(box)) return send(false);
  const why = [];
  if (active) why.push(plural(active, "job") + " on it " + (active === 1 ? "is" : "are") + " still working and would be interrupted and lost.");
  if (recent) why.push(plural(recent, "job") + " on it ended in the last 2 minutes; deleting now can lose the log and files boxd is still copying off the box.");
  if (!why.length) why.push("When you last tried, a job on it was still working or had just ended. Deleting now can lose its work.");
  confirmDialog({
    valid: () => sameBox(b),
    goneText: "Box " + b.name + " went away or was replaced, so nothing was deleted.",
    title: "Delete " + b.name + "?",
    body: why.join(" ") + " Boxes are compute, not storage: anything on it that wasn't pushed is gone.",
    action: "Delete box",
    run: () => send(true),
  });
}

// A box control's key: two hosts' boxes can share a name.
function boxKeyOf(what, b) {
  return what + "-" + b.machine + "/" + b.name;
}

// Publishes port of box b to the tailnet, or closes it for 0 (#460), as box expose does.
function setPort(b, port) {
  act(boxKeyOf("port", b), () => post("/api/boxes/" + encodeURIComponent(b.name) + "/port", { port, createdAt: b.createdAt }, b.machine), (box) => box?.name && S.boxes.set(box.machine + "/" + box.name, box));
}

// Asks which port of b to publish. Its own dialog, outside the view, so a redraw doesn't take what
// is typed.
function portDialog(b) {
  const input = h("input", { type: "text", inputmode: "numeric", maxlength: 5, placeholder: "5173", "aria-label": "Port in the box", autocomplete: "off", spellcheck: "false" });
  const err = h("p", { class: "row-error", role: "alert", hidden: true });
  const submit = (e) => {
    e.preventDefault();
    const raw = input.value.trim();
    const port = Number(raw);
    if (!/^[0-9]+$/.test(raw) || port < 1 || port > 65535) {
      err.textContent = "A port is a number from 1 to 65535.";
      err.hidden = false;
      input.focus();
      return;
    }
    close();
    setPort(b, port);
  };
  const scrim = h(
    "div",
    { class: "scrim", onclick: (e) => e.target === scrim && close() },
    h(
      "form",
      { class: "dialog", role: "dialog", "aria-modal": "true", "aria-labelledby": "dlg-t", novalidate: true, onsubmit: submit },
      h("h2", { id: "dlg-t" }, "Publish a port of " + b.name),
      h("p", null, "It gets an https address on this host's tailnet name, which only the owners' tailnet logins can open. The service has to listen on the box's network address, not only on localhost: ", h("code", null, "vite --host"), ", for one."),
      h("label", { class: "field port-field" }, input),
      err,
      h("div", { class: "dialog-actions" }, h("button", { class: "btn btn-sm btn-ghost", type: "button", onclick: () => close() }, "Cancel"), h("button", { class: "btn btn-sm btn-primary", type: "submit" }, "Publish")),
    ),
  );
  const close = openDialog(scrim, () => sameBox(b), "The box was deleted while the dialog was open.");
  input.focus();
}

function extendBox(b, hours) {
  act([boxKeyOf("ext", b), boxKeyOf("ext", b) + "-" + hours], () => post("/api/boxes/" + encodeURIComponent(b.name) + "/extend", { hours, createdAt: b.createdAt }, b.machine), (box) => box?.name && S.boxes.set(box.machine + "/" + box.name, box));
}

// New box (#462): box new from the page, and a service box (#463), box service add. box app's
// window.boxConnections runs them on the laptop (cmd/box/connections.go) with box's own checks,
// reclaim and refusals; a browser tab has no laptop to run them on, so the button is only in box
// app. They go to the laptop's default PC, as box new does.
const NEW_TTLS = [
  ["1h", "1 hour"],
  ["2h", "2 hours"],
  ["4h", "4 hours"],
  ["8h", "8 hours"],
  ["24h", "1 day"],
];

function newBoxDialog() {
  const pcs = [...S.machines.values()].filter((m) => m.config?.sizes?.length);
  // The GPU only when every PC has one: the page can't tell which is the laptop's default.
  const gpu = pcs.length > 0 && pcs.every((m) => m.config.gpu);
  const specs = pcs[0]?.config.sizes || [];
  let kind = "box";
  let size = "medium";
  let boxSize = size; // what Box had, back when Service is left
  let withGPU = false;
  let running = false;
  const seg = (label, items, pick) => {
    const btns = items.map(([id, text]) => h("button", { type: "button", "data-id": id, onclick: () => pick(id) }, text));
    return { el: h("div", { class: "segmented", role: "group", "aria-label": label }, btns), set: (id) => btns.forEach((b) => b.setAttribute("aria-pressed", b.dataset.id === id ? "true" : "false")), btns };
  };
  const sizeAbout = h("span", { class: "row-description" });
  const sizes = seg(
    "Size",
    [["mini", "Mini"], ["small", "Small"], ["medium", "Medium"], ["large", "Large"]],
    (id) => pickSize(id),
  );
  const pickSize = (id) => {
    size = id;
    sizes.set(id);
    const s = specs.find((x) => x.name === id);
    sizeAbout.textContent = s ? plural(s.cpus ?? s.fullCpus, "CPU") + ", " + bytes(s.memory) + " of memory." : "";
  };
  const gpus = seg(
    "GPU",
    [["no", "No"], ["yes", "Yes"]],
    (id) => pickGPU(id),
  );
  const gpuAbout = h("span", { class: "row-description" });
  const pickGPU = (id) => {
    withGPU = id === "yes";
    gpus.set(id);
    gpuAbout.textContent = withGPU ? "At most two boxes share the PC's GPU, and this one keeps its place until it goes. My PC stops it." : "";
    gpuAbout.hidden = !withGPU;
  };
  const gpuField = h("div", { class: "new-field" }, h("span", { class: "row-title" }, "GPU"), gpus.el, gpuAbout);
  const kinds = seg(
    "Kind",
    [["box", "Box"], ["service", "Service"]],
    (id) => pickKind(id),
  );
  const input = (name, label, props = {}) => h("input", { type: "text", name, "aria-label": label, autocomplete: "off", spellcheck: "false", ...props });
  const name = input("name", "Name", { maxlength: 63 });
  const ttl = h("select", { name: "ttl", "aria-label": "Keep it for" }, NEW_TTLS.map(([v, label]) => h("option", { value: v, selected: v === "2h" }, label)));
  const command = input("command", "Command", { placeholder: "docker run --rm -p 8080:8080 my/image" });
  const port = input("port", "Port", { inputmode: "numeric", maxlength: 5, placeholder: "8080" });
  const reason = input("reason", "Why", { maxlength: 300, spellcheck: "true" });
  const field = (label, el, about) => h("label", { class: "new-field" }, h("span", { class: "row-title" }, label), h("span", { class: "field" }, el), about ? h("span", { class: "row-description" }, about) : null);
  const intro = h("p");
  const ttlField = field("Keep it for", ttl);
  const nameAbout = h("span", { class: "row-description" });
  const nameField = h("label", { class: "new-field" }, h("span", { class: "row-title" }, "Name"), h("span", { class: "field" }, name), nameAbout);
  const serviceFields = [field("Command", command, "Stays in the foreground; it is started again whenever it exits or the box starts."), field("Port", port, "Optional: published to your tailnet, as box expose does.")];
  const pickKind = (id) => {
    const was = kind;
    kind = id;
    kinds.set(id);
    const svc = id === "service";
    intro.replaceChildren(
      ...(svc
        ? ["A box that never expires and keeps one command running, as ", h("code", null, "box service add"), " makes one: a small server several devices share."]
        : ["A box on the PC that stays until it expires, as ", h("code", null, "box new"), " makes one. Agents can use it by name."]),
    );
    ttlField.hidden = svc;
    for (const f of serviceFields) f.hidden = !svc;
    name.placeholder = svc ? "like search" : "made up if empty";
    nameAbout.textContent = svc ? "Its address and box rm use it." : "";
    nameAbout.hidden = !svc;
    // A service can't hold the GPU, and is small unless asked.
    gpuField.hidden = svc || !gpu;
    if (svc && was !== "service") boxSize = size;
    pickSize(svc ? (size === "medium" ? "small" : size) : boxSize);
    if (!running) go.replaceChildren(svc ? "Start service" : "Make box");
  };
  const err = h("p", { class: "row-error", role: "alert", tabindex: -1, hidden: true });
  const go = h("button", { class: "btn btn-sm btn-primary", type: "submit" });
  // Cancel and Escape work mid-run too: box goes on, and its answer comes as a toast.
  const cancel = h("button", { class: "btn btn-sm btn-ghost", type: "button", onclick: () => close() }, "Cancel");
  const idle = () => {
    running = false;
    go.disabled = false;
    go.replaceChildren(kind === "service" ? "Start service" : "Make box");
  };
  const fail = (text) => {
    err.textContent = text;
    err.hidden = false;
    err.focus();
  };
  const submit = async (e) => {
    e.preventDefault();
    if (running) return;
    const svc = kind === "service";
    const n = name.value.trim();
    if (n && !/^[a-z][a-z0-9-]{0,62}$/.test(n)) return fail("A name is lowercase letters, digits and hyphens, starting with a letter.");
    if (svc && !n) return fail("A service needs a name.");
    if (svc && !command.value.trim()) return fail("A service needs a command to run.");
    const p = port.value.trim();
    if (svc && p && !(/^[0-9]+$/.test(p) && +p >= 1 && +p <= 65535)) return fail("A port is a number from 1 to 65535.");
    const why = reason.value.trim();
    if (why && why.length < 10) return fail("A reason is 10 to 300 characters, or none.");
    err.hidden = true;
    running = true;
    go.disabled = true;
    go.replaceChildren(icon("retry", "spin"), svc ? "Starting…" : "Making…");
    const values = svc ? { size, command: command.value.trim(), port: p, reason: why } : { size: withGPU ? size + "+gpu" : size, ttl: ttl.value, reason: why };
    try {
      const r = await call(svc ? "service" : "new", { name: n, values });
      if (!r?.ok) throw new Error(r?.error || "box didn't make it.");
      close();
      // A service says where it answers, or that its address is still coming.
      const at = svc ? (r.log || "").split("\n").find((l) => /^https:\/\/|publish/i.test(l)) : "";
      toast((svc ? "Service " : "Box ") + (r.name || n) + (svc ? " is running." : " is up.") + (at ? " " + at : ""));
    } catch (e2) {
      const text = String(e2?.message || e2);
      if (!scrim.isConnected) return toast(text, true);
      idle();
      fail(text);
    }
  };
  const scrim = h(
    "div",
    { class: "scrim", onclick: (e) => e.target === scrim && close() },
    h(
      "form",
      { class: "dialog", role: "dialog", "aria-modal": "true", "aria-labelledby": "dlg-t", novalidate: true, onsubmit: submit },
      h("h2", { id: "dlg-t" }, "New box"),
      kinds.el,
      intro,
      h("div", { class: "new-field" }, h("span", { class: "row-title" }, "Size"), sizes.el, sizeAbout),
      gpuField,
      ttlField,
      nameField,
      serviceFields,
      field("Why", reason, "Optional. The PC's owner sees it."),
      err,
      h("div", { class: "dialog-actions" }, cancel, go),
    ),
  );
  pickGPU("no");
  pickKind("box");
  idle();
  const close = openDialog(scrim, () => true, "");
  kinds.btns[0].focus();
}

// The queue (docs/queue.md): runs that couldn't start yet wait in boxd's line and start when their
// size fits. A waiting job's key is box/id/queuedAt; when it starts, job-gone takes that key and the
// running job comes under its own key with the same box and ID. Controls name the job as box does,
// "<box>.<id>".

const WHY = {
  // Once moved to the front or passed by at least its own CPUs of smaller runs, a job holds the
  // next room (holding), and the jobs behind it wait for it (#847).
  full: (j) => (heldAhead(j) ? "the next room goes to a job ahead of it" : "no room for a " + sizeLabel(j.size, j.gpu) + " box" + (j.holding ? " yet, and it gets the next room" : "")),
  "gpu-busy": () => "the GPU is in use",
  mypc: () => "the PC is in My PC",
};

function jobName(j) {
  return j.box + "." + j.id;
}

function heldAhead(j) {
  return queued().some((o) => o.holding && o.machine === j.machine && o.position < j.position);
}

function whyText(j) {
  return (WHY[j.why] || (() => j.why || "waiting"))(j);
}

function queued() {
  return [...S.jobs.values()].filter((j) => j.state === "queued").sort((a, b) => a.position - b.position);
}

function stillQueued(j) {
  return S.jobs.get(j.key)?.state === "queued";
}

function dequeueJob(j) {
  confirmDialog({
    valid: () => stillQueued(j),
    goneText: "The job left the queue.",
    title: "Take this job out of the queue?",
    body: "It won't run, and its snapshot of the worktree is deleted. The agent that queued it is told it was cancelled.",
    action: "Cancel job",
    run: () => act("dequeue-" + j.key, () => post("/api/queue/" + encodeURIComponent(jobName(j)) + "/cancel", {}, j.machine), () => S.jobs.delete(j.key)),
  });
}

function frontJob(j) {
  act("front-" + j.key, () => post("/api/queue/" + encodeURIComponent(jobName(j)) + "/front", {}, j.machine), (job) => job?.key && S.jobs.set(job.key, job));
}

// What a waiting job's row says, whichever line it is in: a tall row here (waitRow), and one line
// on Overview (overview.js), whose buttons are icons (small).
function jobFacts(j) {
  const why = whyText(j);
  return {
    pos: String(j.position),
    posHint: ["Its place in the queue. A free box goes to jobs moved to the front, then to a waiting job that smaller runs have passed by its own CPUs, then to the oldest job of the session with the fewest jobs running.", "q-" + j.key + "-pos"],
    job: j,
    agent: j.agent,
    size: boxName(j),
    where: [h("span", null, icon("branch"), shortRepo(j.repo), j.branch ? "@" + j.branch : ""), jobHost(j)],
    hosts: hostOf(j.machine).name,
    since: j.queuedAt,
    why,
    whyHint: ["Queued " + stamp(j.queuedAt) + ". It waits because " + why + ", and starts by itself once that clears.", "q-" + j.key + "-wait"],
    badge: j.position === 1 ? h("span", hint(j.holding ? "First in line and holds the next room: no other job gets a new box before it." : "First in line. A smaller job that fits can still go ahead until smaller runs totaling its CPUs have passed it, or you move it to the front; a job whose turn has come in the fleet's line also goes first.", { class: "badge" }, "q-" + j.key + "-next"), "next") : null,
    buttons: (small) => [
      j.position > 1 || (!j.holding && j.why) ? control("front-" + j.key, hint("Puts this job first in line: it gets the next room before every other job.", { host: j.machine, ...waitButton(small, "Move to front", "btn-outline"), onclick: () => frontJob(j) }), icon("front"), small ? null : "Move to front") : null,
      control("dequeue-" + j.key, hint("Takes the job out of the queue, after you confirm. It never runs, and its agent is told.", { host: j.machine, ...waitButton(small, "Cancel", "btn-danger-ghost"), onclick: () => dequeueJob(j) }), small ? icon("x") : "Cancel"),
    ],
  };
}

const waitButton = (small, name, cls) => (small ? { class: "icon-btn", "aria-label": name } : { class: "btn btn-xs " + cls });

function queueSection(q, title = "Queue") {
  return section(title, plural(q.length, "job") + " waiting", h("div", { class: "group" }, q.map(waitRow)));
}

// The fleet's queue (#844): runs that wait for any host, in the controller's line. Their code and
// command stay on the agent's computer, so a row has neither, unless the run waits on its host
// (#850): then that host has it as a job too, and the row shows what the job knows. The controller
// answers these controls itself, whichever host the page comes from.

// A waiting job's facts, from its job or its ticket: the ticket's when it has a place in the fleet's
// line, which orders it.
function waitFacts(x) {
  const t = x.job ? x : x.ticket && S.fleetQueue.find((t) => t.job === x.ticket);
  return t ? ticketFacts(t) : jobFacts(x);
}

function waitRow(x) {
  const f = waitFacts(x);
  const [posTip, posKey] = f.posHint;
  const [whyTip, whyKey] = f.whyHint;
  return h(
    "div",
    { class: "row row-grid", "data-key": f.key },
    h(
      "div",
      { class: "queue-item" },
      h("span", hint(posTip, { class: "queue-pos num" }, posKey), f.pos),
      h(
        "div",
        null,
        f.job ? h("a", { class: "row-title-link", href: jobLink(f.job), "data-key": "qlink-" + f.job.key }, reasonEl(f.job)) : h("p", { class: "row-title" }, f.title),
        h("code", { class: "cmd" }, f.job ? f.job.command : f.id),
        h(
          "div",
          { class: "meta" },
          h("span", null, icon("user"), f.agent?.session || "unknown agent", f.agent?.client ? h("span", { class: "muted" }, "· " + f.agent.client) : null),
          f.where,
          h("span", null, icon("box"), f.size),
          h("span", hint(whyTip, {}, whyKey), icon("hourglass"), untitled(timeEl("elapsed", f.since, "waiting ")), h("span", { class: "muted" }, " · " + f.why)),
        ),
      ),
    ),
    h("div", { class: "row-control" }, f.badge, f.buttons(false)),
  );
}

const FLEET_WHY = {
  full: "no host it may use has room",
  busy: "no host it may use has room",
  "gpu-busy": "the GPU is in use",
  mypc: "the PC is in My PC",
  paused: "cloud launches are paused",
  cap: "the cloud hosts are at their monthly caps",
  offline: "no host it may use has reported lately",
  off: "the hosts it may use are off",
  "queue-wait": "its queue wait for the next host isn't over",
};

function fleetHost(id) {
  const m = [...S.machines.values()].find((x) => (x.controllerId || x.id) === id);
  if (m) return m.name || m.id;
  return [...S.cloudHosts.values()].find((c) => cloudID(c) === id)?.name || S.overflow.get(id)?.name || id;
}

const ticketPath = (t, what) => "/api/fleet/queue/" + encodeURIComponent(t.job) + "/" + what;

// boxd's stream brings the new line by itself; from Cloudflare the page asks for it.
function ticketDone() {
  if (S.cloud) start();
}

function cancelTicket(t) {
  confirmDialog({
    valid: () => S.fleetQueue.some((x) => x.job === t.job),
    goneText: "The job left the queue.",
    title: "Take this job out of the queue?",
    body: "It won't run. The agent that queued it is told it was cancelled.",
    action: "Cancel job",
    run: () =>
      act("ticket-cancel-" + t.job, () => post(ticketPath(t, "cancel")), () => {
        S.fleetQueue = S.fleetQueue.filter((x) => x.job !== t.job);
        for (const j of queued()) if (j.ticket === t.job) S.jobs.delete(j.key);
        ticketDone();
      }),
  });
}

function ticketButton(key, tip, props, ...kids) {
  return h("button", hint(tip, { ...props, "data-key": key, disabled: busy.has(key) }), ...kids);
}

function ticketFacts(t) {
  const key = "ticket-" + t.job;
  const going = t.state === "reserved";
  const j = queued().find((j) => j.ticket === t.job); // it waits on its host
  const why = going ? "starting on " + fleetHost(t.host) : t.asleep ? (j ? fleetHost(t.hosts[0]) : "its computer") + " hasn't asked for a minute" : FLEET_WHY[t.why] || t.why || "about to start";
  const whyTip = going
    ? j
      ? "A place is kept for it on this host, which starts it."
      : "A place is kept for it on this host while its computer sends the code."
    : t.asleep
      ? j
        ? "This host looks off. The job misses its turns until the host is back, and keeps its place."
        : "The code is on the agent's computer, which looks asleep or closed. The job misses its turns until it is back, and keeps its place."
      : "Queued " + stamp(t.at) + ". It starts by itself on the first host it may use that has room.";
  const front = "ticket-front-" + t.job;
  return {
    key,
    pos: t.position ? String(t.position) : "–",
    posHint: ["Its place in line. A free place goes to jobs you moved to the front, then to a waiting job that smaller runs have passed by its own CPUs on a PC, then to the oldest job of the session with the fewest jobs running.", key + "-pos"],
    job: j,
    title: t.job.slice(0, t.job.indexOf(".")),
    id: t.job,
    agent: t.agent,
    size: sizeLabel(t.size, t.gpu),
    where: j
      ? h("span", hint("It can only run on this host, so its code waits there: it starts even while its agent's computer is closed.", {}, key + "-hosts"), icon("monitor"), "waits on " + fleetHost(t.hosts[0]))
      : h("span", hint("The hosts it may use.", {}, key + "-hosts"), icon("cloud"), t.hosts.map(fleetHost).join(", ")),
    hosts: going ? "" : (j ? "waits on " : "") + t.hosts.map(fleetHost).join(", "),
    since: t.at,
    why,
    whyHint: [whyTip, key + "-wait"],
    badge: t.front ? h("span", hint("Moved to the front: it gets the next room.", { class: "badge" }, key + "-first"), "front") : null,
    buttons: (small) => [
      going || (t.front && t.position === 1)
        ? null
        : ticketButton(front, "Puts this job first in line: it gets the next room on a host it may use, before every other job.", { ...waitButton(small, "Move to front", "btn-outline"), onclick: () => act(front, () => post(ticketPath(t, "front")), ticketDone) }, icon("front"), small ? null : "Move to front"),
      ticketButton("ticket-cancel-" + t.job, "Takes the job out of the queue, after you confirm. It never runs, and its agent is told.", { ...waitButton(small, "Cancel", "btn-danger-ghost"), onclick: () => cancelTicket(t) }, small ? icon("x") : "Cancel"),
    ],
  };
}

// Both lines: the fleet's, and what waits in a PC's own (runs sent there while the controller
// didn't answer). The controller's page always has the whole of the first, so there a job whose
// ticket isn't in it has started or been cancelled, and its host hasn't said so yet.
function queueLines(q) {
  const fleet = S.fleetQueue;
  return { fleet, own: q.filter((j) => !j.ticket || (!S.cloud && !fleet.some((t) => t.job === j.ticket))) };
}

function queues(q) {
  const { fleet, own } = queueLines(q);
  return [fleet.length ? queueSection(fleet) : null, own.length ? queueSection(own, fleet.length ? "The PC's own queue" : "Queue") : null];
}

// A host's mode and room (the host's page, and in short on Overview).

// Who applies the mode (dash.Machine.enforcer): the tray while someone is logged on to the PC, or
// the headless enforcer while nobody is. "" is a boxd from before the key, when the tray was the
// only one.
function enforcerName(m) {
  return m.enforcer === "headless" ? "headless enforcer" : "tray";
}

// The switch between modes, or null on a host whose mode is fixed.
function modeSwitch(m, cls = "") {
  if (noTray(m)) return null;
  const req = m.modeRequested;
  return h(
    "div",
    { class: ("segmented " + cls).trim(), role: "group", "aria-label": m.name + "'s mode" },
    MODES.map(([id, label]) => {
      const pending = req?.mode === id;
      const tip = MODE_HINTS[id] + (pending ? " Asked from " + req.by + "; it applies once the " + enforcerName(m) + " picks it up." : "");
      return control("mode-" + m.id + "-" + id, hint(tip, { host: m.id, "aria-pressed": !req && m.mode === id ? "true" : "false", class: pending ? "pending" : null, disabled: busy.has("mode-" + m.id), onclick: () => setMode(m, id) }), label, pending ? h("span", { class: "muted" }, "· pending") : null);
    }),
  );
}

// How many more boxes of each size a new run could get on a PC now, and of any size with the GPU:
// with the kept and idle boxes gone that it may delete (Machine.free), or beside every box there
// is, from a boxd that doesn't send that.
function roomFor(m) {
  const has = m.config?.gpu !== false;
  const f = m.free;
  const specs = m.config?.sizes;
  if (!f || !specs?.length) {
    const r = m.room || {};
    return { ...r, gpu: has ? r.gpuAny ?? r.gpu : 0 }; // a boxd from before a small box could have the GPU (#748) sends no gpuAny
  }
  const times = (free, each) => (free < 0 || !each ? Infinity : Math.floor(free / each)); // -1: no cap
  const room = Object.fromEntries(specs.map((s) => [s.name, Math.min(times(f.cpu, s.cpus), times(f.memory, s.memory), times(f.disk, s.disk), times(f.instances, 1))]));
  return { ...room, gpu: has ? Math.min(f.gpu, room.mini ?? room.small) : 0 };
}

// Whether a job in the host's own queue holds its next room (#847).
const roomHeld = (m) => queued().some((j) => j.holding && j.machine === m.id);
const HELD = { text: "Next room is a waiting job's", tip: "A job waiting in this host's line gets the next room, so no other run gets a new box here until it starts. A run whose repo has its own box here can still use that." };

function machineCard(m) {
  const alive = trayAlive(m);
  const headless = alive && m.enforcer === "headless";
  const fixed = noTray(m);
  const req = fixed ? null : m.modeRequested;
  const state = h("span", { class: "badge " + modeBadge(m.mode) }, modeLabel(m.mode));
  let note = null;
  if (fixed) note = h("p", { class: "mode-note" }, "No tray runs on this host, so its mode stays " + modeLabel(m.mode) + ".");
  else if (req) {
    const what = modeLabel(req.mode);
    if (!alive) note = h("p", { class: "mode-note pending" }, what + " is waiting: nothing is applying requests. The " + enforcerName(m) + " was last seen ", m.trayLastSeen ? timeEl("ago", m.trayLastSeen) : "never", ".");
    else note = h("p", { class: "mode-note pending" }, "Switching to " + what + ": the " + enforcerName(m) + " applies it within a few seconds.");
  } else if (headless) note = h("p", { class: "mode-note" }, "Nobody is logged on to the PC, so the headless enforcer applies the mode. The tray takes over at logon.");
  else if (m.mode === "mypc") note = h("p", { class: "mode-note" }, "Boxes are frozen. Pick Shared or Full to let agents run.");
  else note = h("p", { class: "mode-note" }, m.mode === "full" ? "Boxes may take most of the PC." : "Boxes together may take about a third of what Full allows, so the PC stays smooth.");

  const meter = (label, used, cap, fmt, tip) => {
    const p = pct(used, cap);
    return h("div", null, h("div", { class: "meter-label" }, h("span", hint(tip, {}, true), label), h("strong", { class: "num" }, fmt(used) + " / " + fmt(cap))), h("div", { class: "bar" + (p >= 100 ? " full" : p >= 80 ? " hot" : ""), role: "meter", "aria-label": label, "aria-valuenow": Math.round(p), "aria-valuemin": 0, "aria-valuemax": 100 }, h("i", { "data-w": p })));
  };
  const n = (x) => String(x);
  const r = roomFor(m);
  const gpuRoom = r.gpu;
  const held = roomHeld(m);
  const on = (k) => (k > 0 && !held ? "badge-on" : "");
  const fits = [
    ["mini", r.mini ?? 0], // a boxd from before mini (#606) sends none
    ["small", r.small],
    ["medium", r.medium],
    ["large", r.large],
  ];
  const gpuBox = [...S.boxes.values()].find((b) => b.machine === m.id && b.gpu && b.state !== "stopped");
  return h(
    "div",
    { class: "group" },
    h(
      "div",
      { class: "row" },
      h("div", { class: "machine-head" }, state, modeSwitch(m, "segmented-lg")),
      note,
    ),
    h("div", { class: "row" }, h("div", { class: "meters" }, meter("Box CPUs", m.allocated.cpu, m.caps.cpu, n, "CPUs assigned across existing boxes against the project cap (a limit, not cores set aside). Modes change this cap, not each box's CPU limit."), meter("Box memory", m.allocated.memory, m.caps.memory, bytes, "Memory assigned across existing boxes against the project cap. New boxes start only when their size fits."), meter("Boxes", m.allocated.instances, m.caps.instances, n, "Existing boxes against the maximum allowed at once."), meter("Disk", m.allocated.disk, m.caps.disk, bytes, "Disk used by boxes and base images against the project cap."))),
    h(
      "div",
      { class: "row room" },
      h("span", hint("How many more boxes of each size could start now, with what is left under the limits above and with the idle boxes gone that a run may delete. A run that doesn't fit waits in the queue.", {}, true), "Room now:"),
      fits.map(([size, k]) => h("span", { class: "badge " + on(k) }, (k === Infinity ? "any" : k) + " " + size)),
      h("span", { class: "badge " + on(gpuRoom) }, gpuRoom > 0 ? (gpuBox ? "GPU: " + gpuRoom + " more" : "GPU free") : gpuBox ? "GPU in use" : "no room for GPU"),
      held ? h("span", hint(HELD.tip, { class: "muted" }, "room-held-" + m.id), HELD.text) : null,
      h(
        "span",
        { class: "section-aside room-aside" },
        enforcerLine(m, alive),
        h("span", hint("Memory the Linux that runs the boxes (WSL) holds on the PC now, boxes included.", {}, true), "WSL holds " + bytes(m.wslMemory)),
      ),
    ),
  );
}

// Who applied the mode when boxd last said, beside the room. On Cloudflare a host not heard from
// for 3 minutes says so: the tray's heartbeat is as it was at that report, so a green dot and "seen
// 4m ago" would claim it is checking in now.
function enforcerLine(m, alive) {
  const who = enforcerName(m);
  if (m.stale && m.seenAt && !noTray(m)) {
    const tip = "The controller last heard from this host " + stamp(m.seenAt) + ". " + (alive ? "The " + who + " was applying the mode then" : "Nothing was applying the mode then") + "; what applies it now isn't known.";
    return h("span", hint(tip, { class: "conn" }, "enforcer-" + m.name), h("span", { class: "dot dot-off" }), untitled(timeEl("ago", m.seenAt, (alive ? who + " running" : "nothing enforcing") + " at its last report, ")));
  }
  if (noTray(m)) return h("span", hint("No tray runs on this host, as on a Linux server, so its mode stays as it was set.", { class: "conn" }, "enforcer-" + m.name), h("span", { class: "dot " + (m.stale ? "dot-off" : modeDot(m.mode)) }), "no tray, mode fixed");
  return h(
    "span",
    hint(alive ? "The " + who + " on the PC applies the mode and checks in every 30 seconds." : "Nothing has checked in for 90 seconds, so the mode isn't being applied and mode requests wait.", { class: "conn" }, "enforcer-" + m.name),
    h("span", { class: "dot " + (alive ? "dot-on" : "dot-bad") }),
    alive ? untitled(timeEl("ago", m.trayLastSeen, who + " seen ")) : m.trayLastSeen ? untitled(timeEl("ago", m.trayLastSeen, "nothing enforcing, " + who + " last seen ")) : "nothing enforcing",
  );
}

// A computer whose box setup asks to use this host (#757). The code is on its screen too, so the
// owner can tell it from another one asking.
function askBanner(a, m) {
  const answer = (approve) =>
    act(
      "ask-" + a.code,
      () => post("/api/asks/" + a.code, { approve }),
      (asks) => ((S.asks = asks), toast(approve ? a.name + " may use " + m.name + " now." : "Refused " + a.name + ".")),
    );
  return h(
    "div",
    { class: "banner ask", role: "status" },
    icon("monitor"),
    h("div", { class: "ask-text" }, h("strong", null, a.name + " asks to use " + m.name + ". "), "Its coding agents could then run jobs in boxes here. Approve it only if its box setup shows the code ", h("strong", { class: "ask-code" }, a.code), "."),
    h(
      "div",
      { class: "ask-actions" },
      control("ask-" + a.code, { class: "btn btn-sm btn-primary", type: "button", onclick: () => answer(true) }, "Approve"),
      control("refuse-" + a.code, { class: "btn btn-sm btn-outline", type: "button", disabled: busy.has("ask-" + a.code), onclick: () => answer(false) }, "Refuse"),
    ),
  );
}

// Overview says a host is stale on that host's own line, so it leaves that banner out.
function banners(m, stale = true) {
  const out = S.asks.map((a) => askBanner(a, m));
  // On Cloudflare, a host the controller hasn't heard from for 3 minutes: it is shown as it last
  // reported, not as down, since the controller can't tell asleep from a dropped connection.
  if (stale && m.stale && m.seenAt)
    out.push(
      h(
        "div",
        { class: "banner banner-quiet", role: "status" },
        icon("clock"),
        h("div", null, h("strong", null, timeEl("ago", m.seenAt, "Last heard from " + m.name + " ", ". ")), "It may be asleep or off. Its mode, boxes and jobs are as it last reported them."),
      ),
    );
  if (!trayAlive(m) && !noTray(m))
    out.push(
      h(
        "div",
        { class: "banner banner-bad", role: "status" },
        icon("alert"),
        h("div", null, h("strong", null, "Nothing is enforcing modes on " + m.name + ". "), "Neither the tray (while someone is logged on) nor the headless enforcer (while nobody is) has checked in for 90s, so modes aren't applied, and mode requests wait. Start agent-box's tray on the PC."),
      ),
    );
  return out;
}

// A running job's log shows its last lines, folded to three so several jobs fit on a screen (#293).
// More opens every job's log to twelve, Less folds them again, and this browser remembers which;
// the job's page has the whole log. A box opened on Boxes (fold false) always shows twelve: the
// owner opened it to see what it is doing.
const TAIL_FOLDED = 3;
const TAIL_OPEN = 12;
const TAILS_KEY = "agent-box:tails";
let tailsOpen = false;
try {
  tailsOpen = localStorage.getItem(TAILS_KEY) === "open";
} catch {}

function setTails(open) {
  tailsOpen = open;
  try {
    localStorage.setItem(TAILS_KEY, open ? "open" : "folded");
  } catch {}
  changed();
}

function runningRow(j, fold = true) {
  const open = !fold || tailsOpen;
  const lines = lastLines(j.tail, TAIL_OPEN).split("\n").length;
  const pre = h("pre", { class: "log " + (open ? "log-open" : "log-folded"), id: "tail-" + j.key, "data-stick": "1", "data-key": "tail-" + j.key }, lastLines(j.tail, open ? TAIL_OPEN : TAIL_FOLDED));
  return h(
    "div",
    null,
    h("a", { class: "row row-link", href: jobLink(j), "data-key": "run-" + j.key }, h("div", { class: "row-grid" }, h("div", null, reasonEl(j), h("code", { class: "cmd" }, j.command), jobMeta(j)), h("div", { class: "row-control" }, jobBadge(j)))),
    j.tail
      ? h(
          "div",
          { class: "tail" },
          pre,
          fold && lines > TAIL_FOLDED
            ? h(
                "div",
                { class: "tail-foot" },
                h(
                  "button",
                  {
                    class: "btn btn-xs btn-ghost tail-more",
                    type: "button",
                    "aria-expanded": open ? "true" : "false",
                    "aria-controls": pre.id,
                    "aria-label": (open ? "Show less of the log of " : "Show more of the log of ") + (j.reason || j.command),
                    "data-key": "tail-more-" + j.key,
                    onclick: () => setTails(!open),
                  },
                  open ? "Less" : "More",
                ),
              )
            : null,
        )
      : null,
  );
}

// A box's size sets its memory and CPUs, the same in every mode (internal/mode/size.go). The
// figures are the box's own, so the hint holds for any host's sizes.
function sizeHint(b) {
  return "Its size: up to " + bytes(b.memLimit) + " of memory and " + plural(b.cpus, "CPU") + ", in every mode." + (b.gpu ? " It has the PC's GPU." : "");
}

// A time whose hint gives the time: without its title, which would show a second tooltip.
function untitled(el) {
  el.removeAttribute("title");
  return el;
}

// When the reaper deletes the box (user.expires). A job's setup takes the expiry away, and once
// the job ends the reaper sets one: 2h, 30 minutes for a throwaway, or 5 on an overflow host,
// never before an extend's hold (user.box.hold-until, mode.Held).
function expiry(b) {
  if (!b.expiresAt) return h("span", hint("Nothing deletes this box on a timer; delete it when it's no longer needed.", {}, "box-" + b.name + "-expiry"), "no expiry");
  const due = Date.parse(b.expiresAt) <= clock.now();
  const tip = (due ? "Due to be deleted " + stamp(b.expiresAt) + ", with anything on it. " : "Deleted " + stamp(b.expiresAt) + ", with anything on it. ") + "A box has no expiry while a job runs in it; when the job ends it usually gets 2 hours from then (30 minutes for a throwaway, 5 for either on an overflow host). An extend holds the box until the time it sets, whatever its jobs do.";
  return h("span", hint(tip, {}, "box-" + b.name + "-expiry"), untitled(timeEl("expires", b.expiresAt)));
}

function boxRow(b, full) {
  const job = jobsOf((j) => (j.state === "running" || j.state === "paused") && ranOn(j, b))[0];
  const open = full && opened.has(boxKey(b));
  // A reconnect replaces the jobs the stream held, so what the history gave may have missed some.
  const seen = open && boxJobs.get(boxKey(b));
  if (seen && seen.state !== "loading" && seen.gen !== S.gen) loadBoxJobs(b);
  const controls = full
    ? h(
        "div",
        { class: "row-control" },
        h(
          "div",
          { class: "menu", role: "group", "aria-label": "Extend " + b.name },
          [1, 4, 24].map((hours) => {
            const tip = b.expiresAt
              ? "Pushes this box's expiry back " + plural(hours, "hour") + " and holds it until then: a job ending, or another run that needs the room, won't delete it sooner."
              : "This box has no expiry: this gives it one, " + plural(hours, "hour") + " from now, when it is deleted.";
            return control(boxKeyOf("ext", b) + "-" + hours, hint(tip, { host: b.machine, class: "btn btn-xs btn-outline", disabled: busy.has(boxKeyOf("ext", b)), onclick: () => extendBox(b, hours) }), "+" + hours + "h");
          }),
        ),
        control(boxKeyOf("del", b), hint("Deletes the box now. It asks first if a job is running or ran recently: that job is lost (it stays listed in Jobs), and anything on the box that wasn't pushed is gone.", { host: b.machine, class: "btn btn-xs btn-danger-ghost", onclick: () => deleteBox(b) }), "Delete"),
      )
    : h("div", { class: "row-control" }, boxBadge(b));
  const row = h(
    "div",
    { class: "row row-grid" + (full ? " box-row" : ""), onclick: full ? (e) => rowClick(e, b) : null },
    h(
      "div",
      null,
      h("p", { class: "row-title" }, full ? boxToggle(b, open) : b.name, full ? boxBadge(b) : null, h("span", hint(sizeHint(b), { class: "badge badge-outline" }, "box-" + b.name + "-size"), sizeLabel(b.size, b.gpu, " · ")), b.throwaway ? h("span", hint("Made for one run. It is usually deleted 30 minutes after that run ends, or sooner if another run needs the room. An extend holds it until the time it sets.", { class: "badge" }, "box-" + b.name + "-throwaway"), "throwaway") : null),
      h(
        "div",
        { class: "meta" },
        hostEl(b.machine, "The host this box is on.", "box-" + b.name + "-host"),
        h("span", null, icon("branch"), shortRepo(b.repo)),
        h("span", hint("Memory the box uses now, of the most its size allows.", { class: "num" }, "box-" + b.name + "-mem"), "mem " + bytes(b.memUsed) + " / " + bytes(b.memLimit)),
        h("span", hint(b.state === "running" ? "How busy the box's CPUs are: 100% is all " + plural(b.cpus, "CPU") + " it may use, its size's." : "The CPUs the box may use, its size's.", { class: "num" }, "box-" + b.name + "-cpu"), b.state === "running" ? "CPU " + Math.round(b.cpuPct) + "% of " + plural(b.cpus, "CPU") : plural(b.cpus, "CPU")),
        expiry(b),
        published(b),
        full ? timeEl("ago", b.createdAt, "made ") : null,
      ),
      job && !open ? h("a", { class: "meta", href: jobLink(job) }, h("span", null, "running: ", job.reason || job.command)) : null,
      full ? h("div", hint("Memory in use, as a share of what the box's size allows.", { class: "bar" }, "box-" + b.name + "-membar"), h("i", { "data-w": pct(b.memUsed, b.memLimit) })) : null,
    ),
    controls,
  );
  return open ? [row, boxDetail(b, job)] : row;
}

// A box's published port (#190, docs/ports.md): the address on this host's tailnet name, which
// only the PC's owner can open. On Cloudflare the page isn't on the box's host, so it says the port
// is published without a link. The box's row, opened on Boxes, publishes and closes it (#460).
function published(b) {
  if (!b.publicPort || !b.port) return null;
  const tip = "Port " + b.port + " of this box, published to the tailnet. Only the PC's owner can open it. " + (S.cloud ? "The PC's own dashboard closes it." : "Open the box's row on Boxes to close it.");
  const key = "box-" + b.name + "-port";
  if (S.cloud) return h("span", hint(tip, { class: "num" }, key), "port " + b.port + " published");
  return h("a", hint(tip, { class: "num", href: portAddress(b), target: "_blank", rel: "noopener noreferrer" }, key), "port " + b.port + " published");
}

function portAddress(b) {
  return "https://" + location.hostname + ":" + b.publicPort + "/";
}

// A box's published port in its opened row (#460, docs/ports.md): where it answers and Close, or
// Publish a port. On Cloudflare the controls show, disabled, as the PC's own (control()).
function portLine(b) {
  const key = boxKeyOf("port", b);
  const host = S.cloud ? undefined : b.machine;
  let what;
  let btn = null;
  if (b.port && b.publicPort) {
    const down = b.state === "running" ? "" : " It answers once the box runs again.";
    what = S.cloud
      ? ["Port " + b.port + " is published on the PC's tailnet name." + down]
      : ["Port " + b.port + (down ? " is published at " : " answers at "), h("a", { href: portAddress(b), target: "_blank", rel: "noopener noreferrer", class: "num", "data-key": key + "-link" }, portAddress(b)), ", for the owners' tailnet logins only." + down];
  } else if (b.port) {
    what = ["Port " + b.port + " is being published" + (b.state === "running" ? "…" : "; it answers once the box runs.")];
  } else if (b.publicPort) {
    what = ["Closing its port…"];
  } else {
    what = ["None. A port of this box, such as a dev server's, can answer at an https address on the tailnet."];
    btn = control(key, hint("Asks for the port, then publishes it as box expose does.", { host, class: "btn btn-xs btn-outline", onclick: () => portDialog(b) }), "Publish a port");
  }
  if (b.port) btn = control(key, hint("Closes the address now; open requests are cut. Publishing again gives a new address.", { host, class: "btn btn-xs btn-outline", onclick: () => setPort(b, 0) }), "Close");
  return h("div", { class: "box-port" }, h("p", null, ...what), btn);
}

// Boxes: a row opens in place (#184) to show what its box is doing, from the jobs the page already
// has and the box's finished jobs from history (/api/jobs?box=&uid=), matched by its uid. A box is
// one generation of its name, so what is open is keyed by its createdAt too.
const opened = new Set();
// by boxKey: { state: loading|ok|error, jobs, more, error, gen, shown }. shown is what the row
// listed when last drawn.
const boxJobs = new Map();
const BOX_JOBS = 20;

function boxKey(b) {
  return b.machine + "/" + b.name + "/" + b.createdAt;
}

function toggleBox(b) {
  const k = boxKey(b);
  if (opened.delete(k)) return changed();
  opened.add(k);
  if (boxJobs.get(k)?.state !== "ok" || boxJobs.get(k).gen !== S.gen) loadBoxJobs(b);
  changed();
}

// A click anywhere on the row opens it, except on its own controls, links and hints, and except
// the end of a drag that selected text.
function rowClick(e, b) {
  const own = e.target.closest("a, button, [tabindex]");
  if ((own && e.currentTarget.contains(own)) || String(window.getSelection?.() || "")) return;
  toggleBox(b);
}

function loadBoxJobs(b) {
  const k = boxKey(b);
  const prev = boxJobs.get(k);
  // The controller has no history: only the jobs in the state, which boxDone adds.
  if (S.cloud) return boxJobs.set(k, { state: "pc", jobs: [], more: false, gen: S.gen });
  // Until boxd answers, the row keeps what it showed: after a reconnect the stream holds a new
  // snapshot, which may lack jobs the old one had.
  const mine = { state: "loading", jobs: prev?.shown || prev?.jobs || [], more: prev?.more || false, gen: S.gen };
  boxJobs.set(k, mine);
  const p = new URLSearchParams({ box: b.name, machine: b.machine, uid: b.uid || "", created: b.createdAt, limit: String(BOX_JOBS) }); // created is for boxd 0.2.0
  api("/api/jobs?" + p)
    .then((page) => {
      if (boxJobs.get(k) !== mine) return;
      Object.assign(mine, { state: "ok", jobs: page.jobs || [], more: !!page.more, shown: null });
    })
    .catch((e) => {
      if (boxJobs.get(k) !== mine) return;
      Object.assign(mine, { state: "error", error: e.message });
    })
    .finally(changed);
}

function boxToggle(b, open) {
  return h(
    "button",
    hint(open ? "Hides this box's jobs." : "Shows what this box is running now, or since when it has been idle, and the jobs it ran before.", {
      class: "box-toggle",
      "aria-expanded": open ? "true" : "false",
      "aria-controls": open ? "box-detail-" + b.name : null,
      "data-key": "open-" + b.name,
      onclick: () => toggleBox(b),
    }),
    icon("chevron"),
    b.name,
  );
}

function exitText(j) {
  if (j.state === "lost") return "was lost";
  return j.exit == null ? "ended" : "exited " + j.exit;
}

function ended(j) {
  return j.state === "done" || j.state === "lost";
}

// The box's finished jobs: history's, with the stream's newer copies and the ones that ended since.
function boxDone(b) {
  const by = new Map();
  for (const j of boxJobs.get(boxKey(b))?.jobs || []) by.set(j.key, j);
  for (const j of S.jobs.values()) if (ended(j) && ranOn(j, b)) by.set(j.key, j);
  return [...by.values()].sort((a, c) => Date.parse(c.startedAt) - Date.parse(a.startedAt));
}

function endedMs(j) {
  return Date.parse(j.endedAt || j.startedAt);
}

function lastEnded(js) {
  return js.reduce((m, j) => (j && (!m || endedMs(j) > endedMs(m)) ? j : m), null);
}

function boxJobRow(j) {
  return h(
    "a",
    { class: "box-job", href: jobLink(j), "data-key": "bjob-" + j.key },
    jobBadge(j),
    h("span", { class: "box-job-title" }, j.reason || j.command),
    h("span", { class: "box-job-when" }, untitled(timeEl("ago", j.endedAt || j.startedAt)), " · " + elapsed(j)),
  );
}

function boxDetail(b, job) {
  const load = boxJobs.get(boxKey(b));
  const all = boxDone(b);
  if (load) load.shown = all;
  const done = all.slice(0, BOX_JOBS);
  // Jobs overlap, so the one that ended last, not the one that started last, says since when the
  // box is idle.
  const last = lastEnded(all);
  // Without its history, an idle time is stated only from a job of this box that is known.
  const known = load?.state === "ok" || all.length > 0;
  let now;
  if (job) now = runningRow(job, false);
  else if (!known) {
    const why = load?.state === "error" ? " Its job history couldn't load, so since when isn't known." : load?.state === "pc" ? " Its job history is on the PC's dashboard." : "";
    now = h("p", { class: "box-idle" }, h("span", { class: "dot dot-off" }), h("span", null, "Idle." + why));
  } else {
    const since = last ? last.endedAt || last.startedAt : b.createdAt;
    const tail = last
      ? [", last job ", h("a", { href: jobLink(last), "data-key": "blast-" + last.key }, last.id), " " + exitText(last) + "."]
      : ", when it was made. It hasn't run a job yet.";
    now = h("p", { class: "box-idle" }, h("span", { class: "dot dot-off" }), h("span", null, "Idle since ", h("span", { title: stamp(since) }, hhmm(since)), tail));
  }
  let before = null;
  if (done.length) before = [done.map(boxJobRow), load?.state === "pc" ? h("p", { class: "row-empty" }, "Jobs before these are on the PC's dashboard.") : load?.more || all.length > BOX_JOBS ? h("p", { class: "row-empty" }, "Its last " + BOX_JOBS + " jobs; Jobs has the rest.") : null];
  else if (load?.state === "pc") before = h("p", { class: "row-empty" }, "Its finished jobs are on the PC's dashboard.");
  else if (load?.state === "loading") before = h("p", { class: "row-empty" }, "Loading its jobs…");
  else if (load?.state !== "error") before = h("p", { class: "row-empty" }, "No finished jobs on this box yet.");
  const err =
    load?.state === "error"
      ? h("p", { class: "row-empty row-error" }, "Couldn't load its earlier jobs: " + load.error + " ", control("bjobs-retry-" + b.name, { class: "btn btn-xs btn-outline", onclick: () => (loadBoxJobs(b), changed()) }, "Try again"))
      : null;
  return h(
    "div",
    { class: "box-detail", id: "box-detail-" + b.name, role: "region", "aria-label": b.name + ": its jobs" },
    h("p", { class: "box-detail-label" }, job ? "Running now" : "Now"),
    now,
    h("p", { class: "box-detail-label" }, "Ran before"),
    before,
    err,
    h("p", { class: "box-detail-label" }, "Published port"),
    portLine(b),
  );
}

// Boxes: every box with its full state, and the controls on it.

const boxes = {
  mount(el) {
    this.update(el);
  },
  update(el) {
    const bx = [...S.boxes.values()].sort((a, b) => a.name.localeCompare(b.name));
    // A box that went closes, and its jobs are let go.
    const live = new Set(bx.map(boxKey));
    for (const k of opened) if (!live.has(k)) opened.delete(k);
    for (const k of boxJobs.keys()) if (!live.has(k)) boxJobs.delete(k);
    el.replaceChildren(
      h(
        "div",
        { class: "page" },
        h(
          "div",
          // conn-head: the intro beside a button, as on Connections.
          { class: "page-head conn-head" },
          h("p", null, "Disposable Linux boxes for agent tests and builds. Boxes delete on expiry unless extended. Click a row to view its jobs and published port."),
          inApp() ? h("button", hint("Make a box by hand, as box new does, to hold room for an agent or to get the GPU; or a service box that keeps a small server running.", { class: "btn btn-sm btn-outline", type: "button", "data-key": "box-new", onclick: newBoxDialog }), icon("plus"), "New box") : null,
        ),
        bx.length ? h("div", { class: "group" }, bx.map((b) => boxRow(b, true))) : empty("box", "No boxes", "Agents make them with box run or box new. Nothing is using the PC now."),
      ),
    );
  },
};

function finishedRow(j) {
  return h("a", { class: "row row-link", href: jobLink(j), "data-key": "job-" + j.key }, h("div", { class: "row-grid" }, h("div", null, reasonEl(j), h("code", { class: "cmd" }, j.command), jobMeta(j)), h("div", { class: "row-control" }, jobBadge(j))));
}

// Jobs: running and finished, with filters. Finished jobs come from /api/jobs with the filters;
// the state's own jobs (running and the last 50) are merged in, so a job that just ended shows
// before the next fetch.

// since and until (ISO times) keep the jobs that started in [since, until): a span History's
// charts open (#292). agent comes from a job's page: there are too many agents for a menu, and the
// search finds them (#845). Neither has a select; a chip shows it and clears it.
const F = { q: "", repo: "", agent: "", kind: "", machine: "", result: "", since: "", until: "" };
const list = { jobs: [], repos: [], more: false, loading: false, error: "", seq: 0 };

function matches(j) {
  const q = F.q.trim().toLowerCase();
  if (q && ![j.reason, j.command, j.branch, j.agent?.session].some((v) => (v || "").toLowerCase().includes(q))) return false;
  if (F.repo && shortRepo(j.repo) !== F.repo) return false;
  if (F.agent && j.agent?.session !== F.agent) return false;
  if (F.kind && j.kind !== F.kind) return false;
  if (F.machine && j.machine !== F.machine && !(j.machine === "" && S.machines.size === 1 && S.machines.has(F.machine))) return false;
  if (F.result && result(j) !== F.result) return false;
  const t = Date.parse(j.startedAt);
  if ((F.since && !(t >= Date.parse(F.since))) || (F.until && !(t < Date.parse(F.until)))) return false;
  return true;
}

async function fetchJobs(more = false) {
  if (!more) {
    filtersToHash();
    list.more = false; // it was the last filters'
  }
  // The controller has no history: Jobs lists the state's jobs, filtered here.
  if (S.cloud) return changed();
  const seq = ++list.seq;
  list.loading = true;
  list.error = "";
  changed();
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(F)) if (v) p.set(k, v.trim());
  if (more && list.jobs.length) p.set("before", list.jobs[list.jobs.length - 1].key);
  p.set("limit", "50");
  try {
    const page = await api("/api/jobs?" + p);
    if (seq !== list.seq) return;
    list.jobs = more ? list.jobs.concat(page.jobs || []) : page.jobs || [];
    list.more = !!page.more;
    list.repos = page.repos || [];
  } catch (e) {
    if (seq !== list.seq) return;
    list.error = e.message;
  }
  list.loading = false;
  changed();
}

function allJobs() {
  const by = new Map();
  for (const j of list.jobs) by.set(j.key, j);
  for (const j of S.jobs.values()) by.set(j.key, j); // the stream's copy is the newer one
  return [...by.values()];
}

// A filter's select is built once and only its options change, so one held open survives the
// stream's events. A value is its own label, or a pair of the two.
const selects = {};
function options(label, key, values) {
  values = values.map((v) => [].concat(v, v).slice(0, 2));
  let f = selects[key];
  if (!f) {
    const sel = h("select", { "aria-label": label });
    sel.addEventListener("change", () => {
      F[key] = sel.value;
      fetchJobs();
    });
    f = selects[key] = { el: h("label", { class: "field" }, sel), sel, seen: null };
  }
  if (F[key] && !values.some(([v]) => v === F[key])) values = [...values, [F[key], key === "machine" ? hostOf(F[key]).name : F[key]]];
  const sig = values.join("|");
  if (sig !== f.seen) {
    f.seen = sig;
    f.sel.replaceChildren(h("option", { value: "" }, label), ...values.map(([v, text]) => h("option", { value: v }, text)));
  }
  f.sel.value = F[key];
  f.el.classList.toggle("on", !!F[key]);
  return f.el;
}

const jobs = {
  mount(el) {
    filtersFromHash();
    const search = h("input", { type: "search", placeholder: "Search reasons, commands, branches, agents", "aria-label": "Search jobs", value: F.q });
    search.addEventListener("input", () => {
      F.q = search.value;
      clearTimeout(this.typing);
      this.typing = setTimeout(() => fetchJobs(), 250);
      this.update(el);
    });
    this.filters = h("div", { class: "filters" });
    this.clear = h("button", { class: "btn btn-sm btn-ghost", type: "button", onclick: clearFilters }, icon("x"), "Clear");
    this.search = h("label", { class: "field search" }, icon("search"), search);
    this.listEl = h("div", { class: "job-list" });
    this.finished = null;
    const about = S.cloud ? "Runs from your agents: each host's active jobs and last 50 finished. Older jobs live on each host's own dashboard." : "Active and finished runs from your agents.";
    el.replaceChildren(h("div", { class: "page" }, h("div", { class: "page-head" }, h("p", null, about)), h("div", { class: "section" }, this.filters, this.listEl)));
    fetchJobs();
    this.update(el);
  },
  leave() {
    clearTimeout(this.typing); // its fetch would put the filters in the next page's address
    address = null; // the next visit reads its filters from the address, not a search dropped here
  },
  update() {
    // Back, a bookmark or the sidebar's Jobs changed the address: its filters are the page's.
    if (filtersFromHash()) {
      clearTimeout(this.typing);
      this.search.querySelector("input").value = F.q;
      fetchJobs();
    }
    const known = allJobs();
    const hosts = hostChoices();
    const repos = [...new Set([...list.repos, ...known.map((j) => (j.repo ? shortRepo(j.repo) : ""))])].filter(Boolean).sort();
    const filtered = Object.values(F).some(Boolean);
    this.search.classList.toggle("on", !!F.q);
    const fs = [
      this.search,
      options("Repo", "repo", repos),
      options("Kind", "kind", KINDS),
      hosts.length > 1 || F.machine ? options("Host", "machine", hosts) : null,
      options("Result", "result", RESULTS),
      F.agent ? filterChip("agent", F.agent, "user", F.agent, "Clear the agent filter", ["agent"]) : null,
      spanChip(),
      filtered ? this.clear : null,
    ].filter(Boolean);
    // Only what comes or goes is touched: a held-open select closes, and the search loses the focus,
    // when taken out and put back.
    for (const el of [...this.filters.children]) if (!fs.includes(el)) el.remove();
    fs.forEach((f, i) => this.filters.children[i] !== f && this.filters.insertBefore(f, this.filters.children[i] || null));
    const shown = known.filter(matches).sort((a, b) => Date.parse(b.startedAt) - Date.parse(a.startedAt));
    const live = shown.filter((j) => j.state === "running" || j.state === "paused");
    const waiting = shown.filter((j) => j.state === "queued").sort((a, b) => a.position - b.position);
    // The state has 50 of the PC's jobs and 50 of the cloud's, which can go further back than the
    // jobs loaded: those wait for Show older, as the jobs before them do (#846).
    const oldest = list.more ? Date.parse(list.jobs.at(-1).startedAt) : -Infinity;
    const done = shown.filter((j) => (j.state === "done" || j.state === "lost") && Date.parse(j.startedAt) >= oldest);
    const kids = [];
    if (list.error) kids.push(h("div", { class: "banner banner-bad" }, icon("alert"), h("div", null, "Couldn't load finished jobs: " + list.error + " ", h("button", { class: "btn btn-xs btn-outline", onclick: () => fetchJobs() }, "Try again"))));
    if (live.length) kids.push(section("Running", String(live.length), h("div", { class: "group" }, live.map(finishedRow))));
    kids.push(...(filtered ? [waiting.length ? queueSection(waiting) : null] : queues(waiting)).filter(Boolean));
    // Most events are a box's, and leave the finished jobs, nearly all of this page, as they were.
    // A finished row shows only its job, which the stream replaces rather than changes, its host's
    // name and times that tick by themselves: so the section stays while its jobs are the same
    // objects and the hosts keep their names (#667).
    const shows = [filtered, list.more, list.loading, hosts.join("|"), ...done];
    if (!done.length) this.finished = null;
    else if (this.finished?.shows.length !== shows.length || shows.some((v, i) => v !== this.finished.shows[i])) {
      const moreBtn = list.more ? h("button", { class: "btn btn-sm btn-outline", disabled: list.loading, onclick: () => fetchJobs(true) }, list.loading ? "Loading…" : "Show older") : null;
      this.finished = { shows, el: section("Finished", filtered ? list.more ? done.length + "+ matches" : plural(done.length, "match", "matches") : null, h("div", { class: "group" }, done.map(finishedRow)), moreBtn) };
    }
    if (!live.length && !waiting.length && !done.length) {
      if (list.loading) kids.push(empty("retry", "Loading jobs…", null));
      else if (filtered) kids.push(empty("search", "No jobs match", "Try another search, or clear the filters.", h("button", { class: "btn btn-sm btn-outline", onclick: clearFilters }, "Clear filters")));
      else kids.push(empty("list", "No jobs yet", "When an agent runs something with box run, it shows here with its reason."));
    }
    // Taking the finished section out and back in would lay it all out again, so what is above it
    // is swapped around it.
    const last = this.finished?.el;
    if (last?.parentNode !== this.listEl) return this.listEl.replaceChildren(...kids, ...(last ? [last] : []));
    while (this.listEl.firstChild !== last) this.listEl.firstChild.remove();
    last.before(...kids);
  },
};

// A mode's badge and dot: its own color, the same on every page (#292).
function modeBadge(mode) {
  return mode === "full" ? "badge-full" : mode === "shared" ? "badge-shared" : "";
}
function modeDot(mode) {
  return mode === "full" ? "dot-full" : mode === "shared" ? "dot-shared" : "dot-mypc";
}

// A link to Jobs filtered to f: #jobs?kind=go-test. Jobs keeps its filters in its address, so a
// reload, a bookmark or a copied link shows the same jobs (#845). address is the one the filters
// were last read from or written to: any other one is a navigation.
let address = null;
function jobsHref(f) {
  const set = Object.entries(f).map(([k, v]) => [k, v.trim()]).filter(([, v]) => v);
  return "#jobs" + (set.length ? "?" + new URLSearchParams(set) : "");
}
function filtersFromHash() {
  if (location.hash === address) return false;
  address = location.hash;
  const p = new URLSearchParams(address.split("?")[1]);
  for (const k of Object.keys(F)) F[k] = p.get(k) || "";
  return true;
}
function filtersToHash() {
  // Replaced, not pushed: Back leaves Jobs rather than undoing a search letter by letter.
  history.replaceState(null, "", location.pathname + location.search + jobsHref(F));
  address = location.hash;
}

// A chip for a filter with no select, built once per value so the filter row isn't redrawn under a
// held select.
const chips = {};
function filterChip(id, sig, glyph, text, label, keys) {
  if (chips[id]?.sig === sig) return chips[id].el;
  const clear = () => {
    for (const k of keys) F[k] = "";
    fetchJobs();
    focusSearch(); // the button goes with the chip
  };
  const el = h("span", { class: "chip" }, icon(glyph), h("span", { title: text }, text), h("button", { class: "icon-btn chip-x", type: "button", "aria-label": label, onclick: clear }, icon("x")));
  chips[id] = { sig, el };
  return el;
}
function spanChip() {
  if (!F.since && !F.until) return null;
  const a = new Date(F.since), b = new Date(F.until);
  const time = (d) => d.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });
  // A day of History's week or month is a UTC day: the chip names it. An hour shows its times.
  let what = F.since ? "Started after " + stamp(a) : "Started before " + stamp(b);
  if (F.since && F.until && b - a === 86400e3) what = "Started on " + a.toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric", timeZone: "UTC" }) + " (UTC)";
  else if (F.since && F.until) what = "Started " + stamp(a) + " – " + (a.toDateString() === b.toDateString() ? time(b) : stamp(b));
  return filterChip("span", F.since + "|" + F.until, "clock", what, "Clear the time filter", ["since", "until"]);
}
function focusSearch() {
  document.querySelector(".filters input[type=search]")?.focus();
}

function clearFilters() {
  for (const k of Object.keys(F)) F[k] = "";
  clearTimeout(jobs.typing);
  jobs.search.querySelector("input").value = "";
  fetchJobs();
  focusSearch();
}

// A job: its reason, what ran, who asked, and its log. The log tails with offset from the box, and
// once that is gone from the copy boxd kept when the job ended (#591). With neither, tailer.gone:
// the page shows the job's own tail.

const tailer = { key: "", pre: null, offset: 0, cut: false, timer: 0, status: "", gone: false, seq: 0, abort: null };

function stopTail() {
  clearTimeout(tailer.timer);
  tailer.abort?.abort();
  tailer.abort = null;
  tailer.seq++;
  tailer.key = "";
}

async function pull(j, seq) {
  if (seq !== tailer.seq) return;
  const cur = S.jobs.get(j.key) || j;
  const was = tailer.status + "|" + tailer.gone;
  let next = 0;
  try {
    tailer.abort = new AbortController();
    const c = await api("/api/jobs/" + encodeURIComponent(j.key) + "/log?offset=" + tailer.offset, { signal: tailer.abort.signal });
    if (seq !== tailer.seq) return;
    const pre = tailer.pre;
    const stick = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 24;
    if (tailer.offset === 0) {
      pre.textContent = "";
      // A kept copy of a long log is its end, so its first page (64KiB at most) ends further on.
      tailer.cut = !!c.stopped && c.offset > 64 << 10;
    }
    if (c.data) pre.append(c.data);
    tailer.offset = c.offset;
    if (stick) pre.scrollTop = pre.scrollHeight;
    if (c.paused) {
      tailer.status = "Paused: the box is frozen, so its log can't be read until it resumes.";
      next = 5000;
    } else if (!c.eof) {
      tailer.status = "Loading…";
      next = 10;
    } else if (cur.state === "running" || cur.state === "paused") {
      tailer.status = "Following the log";
      next = 2000;
    } else tailer.status = tailer.cut ? "The end of the log: it was too long to keep whole" : "The whole log";
  } catch (e) {
    if (seq !== tailer.seq) return;
    if (e.status === 404 && tailer.offset > 0) {
      tailer.status = "The rest of the log can't be read any more.";
    } else if (e.status === 404) {
      tailer.gone = true;
      tailer.status = "";
      tailer.pre.textContent = cur.tail || "";
    } else {
      tailer.status = "Couldn't read the log: " + e.message + " Trying again.";
      next = 5000;
    }
  }
  // New lines went straight into the <pre>; the page redraws only when the line above it changes.
  if (tailer.status + "|" + tailer.gone !== was) changed();
  if (next) tailer.timer = setTimeout(() => pull(j, seq), next);
}

// Jobs the detail page has seen, by key, and its lookups of jobs it hadn't.
const seen = new Map();
const lookups = new Map();

// A waiting job's page: where it is in line and why, or, once it has left the line, where it went.
// The running job keeps the box and ID, so it is found by them.
function waitingPage(j) {
  const now = S.jobs.get(j.key);
  const ran = now ? null : [...S.jobs.values()].find((x) => x.box === j.box && x.id === j.id && x.state !== "queued");
  const back = h("a", { class: "btn btn-sm btn-ghost back", href: jobsHref(F) }, icon("back"), "Jobs");
  if (!now) {
    const body = ran
      ? empty("list", "It has started", "This job left the queue and runs as " + jobName(ran) + ".", h("a", { class: "btn btn-sm btn-outline", href: jobLink(ran), "data-key": "ran-" + ran.key }, "Open the running job"))
      : empty("list", "The job left the queue", "It was cancelled, or it started and has since left the page's list. Look for " + jobName(j) + " in Jobs.", h("a", { class: "btn btn-sm btn-outline", href: "#jobs" }, "Back to Jobs"));
    return h("div", { class: "page" }, back, body);
  }
  return h("div", { class: "page" }, back, h("div", { class: "group" }, waitRow(now)));
}

// A job's files (#461): its checkout in its box, a folder at a time, each file a download. What
// box pull reaches, from the page, while the box is there; boxd refuses once a later job replaced
// the checkout. Folded until asked for, so a job's page reads as before and boxd reads the box only
// when someone looks. Not on Cloudflare: the controller doesn't carry the box's files.
const browse = { key: "", path: "", state: "", list: null, error: "", seq: 0 };

function openFolder(j, p) {
  const seq = ++browse.seq;
  // Another job's list never shows under this one's name, even for a moment.
  if (browse.key !== j.key) browse.list = null;
  Object.assign(browse, { key: j.key, path: p, state: "loading", error: "" });
  changed();
  api("/api/jobs/" + encodeURIComponent(j.key) + "/files?path=" + encodeURIComponent(p))
    .then((list) => {
      if (seq !== browse.seq) return;
      Object.assign(browse, { state: "ok", list });
      // The button that opened the folder is gone: the focus goes to where the list now is.
      requestAnimationFrame(() => document.querySelector(".crumbs .crumb-here, .crumbs [data-key='files-crumb-root']")?.focus({ preventScroll: true }));
    })
    .catch((e) => seq === browse.seq && Object.assign(browse, { state: "error", error: e.message || "Couldn't read the box." }))
    .finally(changed);
}

// A file's size as a file browser says it: 812 B, 184 KB, 1.2 MB (powers of 1024, as bytes() does).
function fileSize(n) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) (n /= 1024), i++;
  return (i === 0 || n >= 10 ? Math.round(n) : n.toFixed(1)) + " " + units[i];
}

function fileHref(j, p) {
  return "/api/jobs/" + encodeURIComponent(j.key) + "/file?path=" + encodeURIComponent(p);
}

function filesSection(j) {
  if (S.cloud || !jobBox(j)) return null;
  const open = browse.key === j.key && browse.state;
  if (!open) {
    return section(
      "Files",
      null,
      h(
        "div",
        { class: "group" },
        h(
          "div",
          { class: "row files-closed" },
          h("p", { class: "muted" }, "Its checkout on " + j.box + ", while the box is there: reports, coverage, what it built."),
          h("button", { class: "btn btn-sm btn-outline", type: "button", "data-key": "files-open", onclick: () => openFolder(j, "") }, icon("folder"), "Browse files"),
        ),
      ),
    );
  }
  const join = (p, name) => (p ? p + "/" + name : name);
  const parts = browse.path ? browse.path.split("/") : [];
  const crumbs = [h("button", { class: "crumb", type: "button", "data-key": "files-crumb-root", onclick: () => openFolder(j, "") }, j.repo ? shortRepo(j.repo) : "checkout")];
  parts.forEach((part, i) => {
    const to = parts.slice(0, i + 1).join("/");
    crumbs.push(h("span", { class: "crumb-sep", "aria-hidden": "true" }, "/"), i === parts.length - 1 ? h("span", { class: "crumb crumb-here", "aria-current": "location", tabindex: "-1", "data-key": "files-here" }, part) : h("button", { class: "crumb", type: "button", "data-key": "files-crumb-" + to, onclick: () => openFolder(j, to) }, part));
  });
  let rows;
  if (browse.state === "loading" && !browse.list) rows = h("p", { class: "row-empty" }, "Reading the box…");
  else if (browse.state === "error") rows = h("p", { class: "row-empty row-error", role: "alert" }, browse.error + " ", h("button", { class: "btn btn-xs btn-outline", type: "button", "data-key": "files-retry", onclick: () => openFolder(j, browse.path) }, "Try again"));
  else {
    // Folders first, then by name.
    const es = [...(browse.list?.entries || [])];
    es.sort((a, b) => (b.type === "dir") - (a.type === "dir") || a.name.localeCompare(b.name));
    rows = es.length
      ? es.map((e) => {
          // From the folder the list is of: while the next loads, the old one shows, dimmed.
          const p = join(browse.list.path, e.name);
          if (e.type === "dir") return h("button", { class: "file-row", type: "button", "data-key": "files-dir-" + p, onclick: () => openFolder(j, p) }, icon("folder"), h("span", { class: "file-name" }, e.name));
          if (e.type === "file")
            return h("a", { class: "file-row", href: fileHref(j, p), download: e.name, "data-key": "files-file-" + p }, icon("file"), h("span", { class: "file-name" }, e.name), h("span", { class: "file-size num" }, fileSize(e.size || 0)), icon("download", "file-get"));
          return h("span", hint(e.type === "link" ? "A link. Open what it points to from its own folder." : "Not a file or a folder, so it can't be downloaded.", { class: "file-row file-off" }, "files-off-" + p), icon("file"), h("span", { class: "file-name" }, e.name), h("span", { class: "file-size" }, e.type === "link" ? "link" : ""));
        })
      : h("p", { class: "row-empty" }, "This folder is empty.");
  }
  const more = browse.state === "ok" && browse.list?.more ? h("p", { class: "row-empty" }, "The first " + browse.list.entries.length + " entries; box pull reaches the rest.") : null;
  return section(
    "Files",
    h("button", { class: "btn btn-xs btn-ghost", type: "button", "data-key": "files-close", onclick: () => (browse.seq++, Object.assign(browse, { key: "", state: "" }), changed()) }, "Hide"),
    h("div", { class: "group" }, h("nav", { class: "row crumbs", "aria-label": "Folder" }, crumbs), h("div", { class: "file-list" + (browse.state === "loading" ? " is-loading" : "") }, rows), more),
  );
}

const jobDetail = {
  mount(el, key) {
    stopTail();
    this.key = key;
    this.head = h("div", { class: "section" });
    this.logHead = h("div", { class: "log-head" });
    tailer.pre = h("pre", { class: "log log-tall", tabindex: "0", "aria-label": "Log" });
    this.logBox = h("div", { class: "group" }, this.logHead, tailer.pre);
    this.details = h("div", { class: "section" });
    this.files = h("div");
    this.body = h("div", { class: "page" }, h("a", { class: "btn btn-sm btn-ghost back", href: jobsHref(F) }, icon("back"), "Jobs"), this.head, this.logBox, this.files, this.details);
    el.replaceChildren(this.body);
    this.update(el);
  },
  update(el) {
    // The stream's copy is the newest; a job the stream let go (job-gone, or older than the state's
    // last 50) keeps the last copy seen, by key, and one never seen is asked for.
    const key = this.key;
    const j = S.jobs.get(key) || list.jobs.find((x) => x.key === key) || seen.get(key);
    if (j) seen.set(key, j);
    if (!j) {
      stopTail();
      const look = lookups.get(key);
      if (!look || look.state === "retry") {
        const mine = { state: "loading" };
        lookups.set(key, mine);
        api("/api/jobs/" + encodeURIComponent(key))
          .then((job) => {
            // Only this request's answer counts, and it is filed under its own key, so a late
            // answer for another job can't overwrite the one on screen.
            if (lookups.get(key) !== mine) return;
            seen.set(key, job);
            lookups.delete(key);
          })
          .catch((e) => {
            if (lookups.get(key) !== mine) return;
            mine.state = e.status === 404 ? "missing" : "error";
            mine.error = e.message;
          })
          .finally(changed);
      }
      const now = lookups.get(key);
      let body = empty("retry", "Loading the job…", null);
      const gone = S.cloud ? "The controller has no job with this key: it keeps each host's running jobs and its last 50 finished. Older jobs are on the PC's dashboard." : "boxd has no job with this key. Its history may no longer keep it: Settings says how long it does.";
      if (now?.state === "missing") body = empty("search", "Job not found", gone, h("a", { class: "btn btn-sm btn-outline", href: "#jobs" }, "Back to Jobs"));
      if (now?.state === "error")
        body = empty("alert", "Couldn't load the job", now.error, h("button", { class: "btn btn-sm btn-outline", onclick: () => ((now.state = "retry"), changed()) }, "Try again"));
      el.replaceChildren(h("div", { class: "page" }, body));
      return;
    }
    if (j.state === "queued") {
      stopTail();
      el.replaceChildren(waitingPage(j));
      return;
    }
    if (!this.body.isConnected) el.replaceChildren(this.body);
    const cloud = isCloud(j.machine);
    if (tailer.key !== j.key) {
      stopTail();
      tailer.key = j.key;
      tailer.offset = 0;
      tailer.cut = false;
      // On Cloudflare there are no logs (docs/dashboard-cloud.md): the tail the host last reported is
      // all the page has.
      // Nor has boxd a cloud host's: only the tail box reported when the job ended.
      tailer.gone = S.cloud || cloud;
      tailer.status = "";
      // The first page clears the tail.
      tailer.pre.textContent = tailer.gone || !jobBox(j) ? j.tail || "" : "";
      if (!tailer.gone) pull(j, tailer.seq);
    }
    if (tailer.gone && tailer.pre.textContent !== (j.tail || "")) tailer.pre.textContent = j.tail || "";
    const live = j.state === "running" || j.state === "paused";
    // boxd can't stop a cloud host's job: that takes the runner's token, which stays on the laptop.
    // A paused job's box is frozen, so boxd refuses the kill (409): the button shows only while
    // it runs, and the paused badge says why it's gone.
    const cancel = j.state === "running" && !cloud ? control("cancel-" + j.key, hint("Kills the command, after you confirm. The job ends with exit 130, and its agent hears it was cancelled.", { host: j.machine, class: "btn btn-sm btn-danger-ghost", onclick: () => cancelJob(j) }), "Cancel job") : null;
    const kv = (k, v, tip) => h("dl", { class: "kv" }, h("dt", tip ? hint(tip, {}, "kv-" + k) : null, k), h("dd", null, v || "—"));
    this.head.replaceChildren(h("div", { class: "group" }, h("div", { class: "row row-grid" }, h("div", null, reasonEl(j, "headline"), h("code", { class: "cmd" }, j.command), jobMeta(j, true)), h("div", { class: "row-control" }, jobBadge(j, "job-state"), cancel))));
    this.details.replaceChildren(
      section(
        "Details",
        null,
        h(
          "div",
          { class: "group detail-grid" },
          kv("Agent", (j.agent?.session || "unknown") + (j.agent?.client ? " · " + j.agent.client : "")),
          kv("Repo", j.repo),
          kv("Branch", j.branch),
          kv("Commit", (j.commit || "").slice(0, 10)),
          kv("Kind", j.kind, "What sort of run it is, read from the command: go-test, js-test, build and so on, or other."),
          kv(live ? "Runs on" : "Ran on", hostLinkEl(j.machine)),
          kv(cloud ? "Size" : "Box", boxName(j)),
          kv("Started", stamp(j.startedAt)),
          kv(live ? "Running for" : "Took", elapsed(j)),
          kv("Exit", j.exit == null ? (j.state === "lost" ? "never read" : "—") : String(j.exit), j.exit == null ? (j.state === "lost" ? RESULT_HINTS.lost : null) : exitHint(j.exit)),
          jobUse(j.usage).map((r) => kv(...r)),
          kv("Agent's machine", j.agent?.host, "Where the agent that asked for this run works, and its worktree is."),
          kv("Worktree", j.agent?.worktree),
        ),
      ),
    );
    const note = cloud
      ? live
        ? "The log is on the cloud host while the job runs. Its end shows here once the job is done."
        : j.tail
          ? "The end of the log, its last 2 KiB."
          : "No log was reported."
      : S.cloud
      ? j.tail
        ? "The whole log is on the PC's dashboard. This is its last 2 KiB, as the host last reported it."
        : "The log is on the PC's dashboard."
      : tailer.gone
        ? "The box is gone and boxd has no copy of the log. This is its last 2 KiB."
        : tailer.status;
    this.logHead.replaceChildren(h("span", null, live && !tailer.gone ? h("span", { class: "dot dot-on" }) : null), h("span", null, note || "Log"));
    this.files.replaceChildren(...[filesSection(j)].filter(Boolean));
    if (tailer.gone && !S.cloud && !cloud && j.state === "lost" && !j.tail) tailer.pre.textContent = "No log was kept: the box went before boxd could read it.";
    tailer.pre.hidden = (S.cloud || cloud) && !j.tail;
  },
  leave() {
    stopTail();
  },
};
