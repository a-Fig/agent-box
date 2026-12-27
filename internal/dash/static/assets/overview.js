// Overview: the whole fleet's work on one page. Each host, a PC or a cloud one, is a lane with the
// room it has and the jobs running on it; under the lanes come the jobs that wait and the last ones
// that ended. A fact is said once: a host's caps, memory, disk and tray are on its page, and a
// job's command and log on the job's.

import { h, icon, plural, shortRepo, stamp, timeEl } from "./dom.js";
import { S, cloudID, jobsOf, noTray, trayAlive } from "./store.js";
import { hint } from "./tip.js";
import { fleetLine } from "./use.js";
import { hostKind, hostLink } from "./host.js";
import { cloudLink, cloudStatus, spendLine, spendText } from "./cloud.js";
import { banners, cancelJob, control, elapsed, enforcerName, hostOf, isCloud, jobLink, modeLabel, modeSwitch, queued, queueLines, ranOn, result, section, sizeLabel, untitled, waitFacts, RESULT_HINTS } from "./views.js";

export { overview };

const FINISHED = 8;
const endedAt = (j) => j.endedAt || j.startedAt;
const live = (j) => j.state === "running" || j.state === "paused";

const overview = {
  mount(el) {
    this.update(el);
  },
  update(el) {
    const ms = [...S.machines.values()];
    const running = jobsOf(live);
    const { fleet, own } = queueLines(queued());
    const done = jobsOf((j) => j.state === "done" || j.state === "lost")
      .sort((a, b) => Date.parse(endedAt(b)) - Date.parse(endedAt(a)))
      .slice(0, FINISHED);
    el.replaceChildren(
      h(
        "div",
        { class: "page board" },
        ms.flatMap((m) => banners(m, false)),
        h("div", { class: "board-head" }, headline(running, fleet.length + own.length), fleetLine(ms)),
        h("div", { class: "board-hosts" }, lanes(ms, running)),
        fleet.length ? waiting("Waiting", fleet) : null,
        own.length ? waiting(fleet.length ? "Waiting in the PC's own queue" : "Waiting", own) : null,
        done.length
          ? section("Finished", h("a", { href: "#jobs", "data-key": "all-jobs" }, "All jobs →"), h("div", null, done.map(finishedLine)))
          : running.length || fleet.length || own.length ? null : h("p", { class: "row-empty" }, "No jobs yet. Agents start them with box run, and they show here as they start."),
      ),
    );
  },
};

function headline(running, waits) {
  const paused = running.filter((j) => j.state === "paused").length;
  const n = running.length - paused;
  const parts = [n || !paused ? (n ? plural(n, "job") + " running" : "Nothing running") : null, paused ? plural(paused, "job") + " paused" : null].filter(Boolean);
  return h("h2", null, parts.join(", "), waits ? h("span", { class: "muted" }, ", " + waits + " waiting") : null);
}

// The hosts in the sidebar's order, then any host that only has jobs: boxd forgets the cloud hosts
// when it restarts, but not their jobs (#846).
function lanes(ms, running) {
  const left = new Set(running);
  const mine = (own) => {
    const js = running.filter((j) => left.has(j) && own(j));
    js.forEach((j) => left.delete(j));
    return js;
  };
  const out = [
    ...ms.map((m) => lane(pcHead(m), mine((j) => j.machine === m.id || (!j.machine && ms.length === 1)))),
    ...[...S.cloudHosts.values()].map((c) => {
      const js = mine((j) => j.machine === "cloud/" + c.name);
      return lane(cloudHead(c, js.length), js);
    }),
  ];
  for (const id of new Set([...left].map((j) => j.machine))) {
    const o = hostOf(id);
    out.push(lane(laneHead({ icon: o.icon, name: o.name, href: o.href, key: id }), mine((j) => j.machine === id)));
  }
  return out;
}

function lane(head, js) {
  return h("section", { class: "lane" }, head, js.map(runningLine));
}

function laneHead({ icon: ico, name, href, key, state, cls = "", tip, use, end }) {
  return h(
    "div",
    { class: "lane-head" },
    icon(ico),
    h(
      "div",
      { class: "lane-name" },
      h("h3", null, href ? h("a", { href, "data-key": "lane-" + key }, name) : name),
      state ? h("span", hint(tip, { class: ("lane-state " + cls).trim() }, "lane-" + key + "-state"), state) : null,
    ),
    use ? h("div", { class: "lane-use" }, use) : null,
    end ? h("div", { class: "lane-end" }, end) : null,
  );
}

const isOff = (id) => id in (S.hostsOff || {});
const OFF = { state: "Turned off", tip: "Turned off on Connections, so box sends it no new runs." };

const SIZES = ["large", "medium", "small", "mini"];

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

// What an agent would find on a PC now, in a few words: the largest box that still fits, or why
// none starts.
function pcState(m) {
  if (m.stale && m.seenAt) return { state: untitled(timeEl("ago", m.seenAt, "Last heard from ")), cls: "warn", tip: "The controller last heard from it " + stamp(m.seenAt) + ". It may be asleep or off; its mode, boxes and jobs are as it last reported them." };
  if (!m.reachable) return { state: "Not answering", cls: "bad", tip: "boxd can't reach Incus on this host." };
  if (isOff(m.controllerId || m.id)) return OFF;
  const req = noTray(m) ? null : m.modeRequested;
  if (req) return trayAlive(m)
    ? { state: "Switching to " + modeLabel(req.mode), cls: "warn", tip: "The " + enforcerName(m) + " applies it within a few seconds." }
    : { state: modeLabel(req.mode) + " is waiting", cls: "warn", tip: "Nothing is applying mode requests on this PC now." };
  if (m.mode === "mypc") return { state: "Boxes paused, the PC is yours", tip: "In My PC every box is frozen and no new one starts. Pick Shared or Full to let agents run." };
  const r = roomFor(m);
  const fits = SIZES.filter((s) => r[s] > 0 && r[s] < Infinity);
  const all = fits.length ? "Any one of these could start now, some in place of idle boxes: " + fits.map((s) => r[s] + " " + s).join(", ") + "." : r.small > 0 ? "The project has no caps, so any size fits." : "No box of any size fits now, so new runs wait.";
  return {
    state: (fits.length ? "Room for " + r[fits[0]] + " " + fits[0] : r.small > 0 ? "Room for any size" : "No room") + (r.gpu > 0 ? ", GPU free" : ""),
    tip: all + (noTray(m) ? " No tray runs on this host, so its mode stays " + modeLabel(m.mode) + "." : ""),
  };
}

function pcHead(m) {
  const cap = m.caps?.cpu || 0;
  const used = m.allocated?.cpu || 0;
  const bx = [...S.boxes.values()].filter((b) => b.machine === m.id && b.cpus > 0).sort((a, b) => a.name.localeCompare(b.name));
  const blocks = bx.map((b) => {
    const job = jobsOf((j) => live(j) && ranOn(j, b))[0];
    const kind = b.state === "frozen" ? "frozen" : job ? "busy" : "idle";
    const doing = job ? (kind === "frozen" ? "Paused: " : "Running: ") + (job.reason || job.command) : b.state === "stopped" ? "Stopped" : b.service ? "A service box" : "Idle";
    return h("i", hint(b.name + ", " + sizeLabel(b.size, b.gpu) + ", " + plural(b.cpus, "CPU") + "\n" + doing, { class: "occ-" + kind, "data-w": (b.cpus / Math.max(cap, used)) * 100 }));
  });
  const text = used + " of " + cap + " CPUs";
  return laneHead({
    icon: hostKind(m).icon,
    name: m.name,
    href: hostLink(m),
    key: m.id,
    ...pcState(m),
    use: cap ? [h("div", { class: "occ", role: "img", "aria-label": plural(bx.length, "box", "boxes") + " holding " + text }, blocks), h("span", { class: "num" }, text)] : null,
    end: modeSwitch(m) || modeLabel(m.mode) + ", fixed",
  });
}

// live is how many of its jobs the page knows run: box reports the runner's own count when it asks
// it, before a launch, so that one is short until it asks again.
function cloudHead(c, live) {
  const max = c.maxConcurrent || 0;
  const n = Math.max(c.running || 0, live);
  const st = cloudStatus({ ...c, running: n });
  const free = Math.max(0, max - n);
  const state = isOff(cloudID(c))
    ? OFF
    : ["ready", "busy", "warn"].includes(st.key)
      ? { state: (free || !max ? "Room for " + (max ? plural(free, "job") : "jobs") : "No room") + (st.key === "warn" ? ", near its cap" : ""), cls: st.key === "warn" ? "warn" : "", tip: st.why }
      : { state: st.label, cls: st.key === "capped" ? "bad" : "", tip: st.why };
  const text = n + " of " + plural(max, "job");
  return laneHead({
    icon: hostKind(c).icon,
    name: c.name,
    href: cloudLink(c),
    key: "cloud-" + c.name,
    ...state,
    use: max ? [h("div", { class: "occ", role: "img", "aria-label": text + " running" }, Array.from({ length: max }, (_, i) => h("i", { class: i < n ? "occ-busy" : "occ-free", "data-w": 100 / max }))), h("span", { class: "num" }, text)] : null,
    end: c.budget ? h("span", { class: "num" }, spendText(spendLine(c), "lane-" + c.name + "-spend"), " this month") : null,
  });
}

// A line: what leads it, the job, who runs it, its size and time, and what can be done or was.
function line({ key, cls = "", lead, leadCls = "", title, sub, who, size, time, end }) {
  return h(
    "div",
    { class: ("row line " + cls).trim(), "data-key": key },
    h("span", { class: ("line-lead num " + leadCls).trim() }, lead),
    h("div", { class: "line-main" }, h("p", { class: "line-title" }, title), sub),
    h("div", { class: "line-facts" }, h("div", { class: "line-who" }, who), h("span", { class: "line-size" }, size), h("span", { class: "line-time num" }, time)),
    h("div", { class: "line-end" }, end),
  );
}

// The reason is the job's headline; a job from before box run asked has its command there.
const titleLink = (j, key) => h("a", { href: jobLink(j), "data-key": key }, j.reason || j.command);
const agent = (a) => a?.session || "unknown agent";
const source = (j) => shortRepo(j.repo) + (j.branch ? "@" + j.branch : "");

// The last line its log wrote, or its command until there is one (a cloud job's log stays there).
// A progress bar redraws its line after a \r, so what follows the last one is what it shows now.
const lastLine = (j) => (j.tail || "").trimEnd().split(/[\r\n]+/).pop().trim() || j.command;

function runningLine(j) {
  const paused = j.state === "paused";
  return line({
    lead: paused ? icon("pause") : h("i", { class: "line-live" }),
    title: titleLink(j, "run-" + j.key),
    sub: h("p", { class: "line-sub mono" }, lastLine(j)),
    who: [h("p", null, agent(j.agent)), h("p", null, source(j))],
    size: sizeLabel(j.size, j.gpu),
    time: elapsed(j),
    end: paused
      ? h("span", hint("Its box is paused because the PC is in My PC. It carries on if the mode goes back to Shared or Full in time.", { class: "warn" }, "run-" + j.key + "-paused"), "paused")
      : isCloud(j.machine) ? null : control("cancel-" + j.key, hint("Kills the command, after you confirm. The job ends with exit 130, and its agent hears it was cancelled.", { host: j.machine, class: "icon-btn", "aria-label": "Cancel job", onclick: () => cancelJob(j) }), icon("x")),
  });
}

function waiting(title, xs) {
  return section(title, null, h("div", null, xs.map(waitingLine)));
}

function waitingLine(x) {
  const f = waitFacts(x);
  const [posTip, posKey] = f.posHint;
  const [whyTip, whyKey] = f.whyHint;
  return line({
    key: f.key,
    lead: h("span", hint(posTip, { class: "queue-place" }, posKey), f.pos),
    title: [f.job ? titleLink(f.job, "qlink-" + f.job.key) : f.title, f.badge],
    sub: h("p", { class: "line-sub" }, h("span", hint(whyTip, {}, whyKey), f.why), f.hosts ? " · " + f.hosts : null),
    who: [h("p", null, agent(f.agent)), h("p", null, f.job ? source(f.job) : f.agent?.client)],
    size: f.job ? sizeLabel(f.job.size, f.job.gpu) : f.size,
    time: untitled(timeEl("elapsed", f.since)),
    end: f.buttons(true),
  });
}

function finishedLine(j) {
  const r = result(j);
  const bad = r === "fail" || r === "lost";
  const text = r === "fail" ? "exit " + j.exit : r === "pass" ? "passed" : r || "ended";
  return line({
    cls: "line-short",
    lead: icon(r === "pass" ? "check" : "x"),
    leadCls: bad ? "bad" : "",
    title: titleLink(j, "job-" + j.key),
    who: h("p", null, agent(j.agent) + " · " + shortRepo(j.repo)),
    size: h("span", { class: "num" }, "took ", elapsed(j)),
    time: timeEl("ago", endedAt(j)),
    end: h("span", r === "lost" ? hint(RESULT_HINTS.lost, { class: "bad" }, "job-" + j.key + "-lost") : { class: bad ? "bad" : "muted" }, text),
  });
}
