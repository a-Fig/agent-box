// The fleet's one queue (#844, docs/queue.md): the same rules as internal/controller/queue.go,
// which boxd's manager applies. Both are tested against
// docs/protocol/controller-v1/queue-scenario.json.
//
// Nothing runs between requests: each one that asks for a place works the whole line out again.
// Times here are Unix milliseconds; answers have them as RFC 3339.
import { HOST_ID_RE, TICKET_JOB_RE, isPlainObject, jsonError, jsonResponse, toRFC3339 } from "./http.js";
import { MAX_PRIORITIES_BY, MAX_PRIORITY } from "./priorities.js";
import { Spend, checkReport, oldBoxCost } from "./spend.js";

const SEC = 1000;
const HOUR = 3600 * SEC;
// How long a reservation lasts unless box asks again, and how long after its computer last asked
// a ticket still takes turns: one asleep misses its turn and keeps its place.
export const TICKET_TTL_MS = 60 * SEC;
// How old a ticket's saved time of asking may get before a check writes it again. box checks every
// 15 seconds, so a ticket somebody asks about stays well inside TICKET_TTL_MS after a reload.
const ASKED_SAVE_MS = 30 * SEC;
export const MAX_TICKETS = 200;
const MAX_TICKET_HOSTS = 16;
const MAX_CHECK_JOBS = 100;
const MAX_TICKET_AGENT = 100; // characters
const MAX_TICKET_TIMEOUT_SEC = 7 * 24 * 3600;
const QUEUE_MAX_AGE_MS = 24 * HOUR;
const DEFAULT_RETRY_MS = 2 * 60 * SEC;
const MAX_RETRY_MS = HOUR;
const STARTED_SLACK_MS = 10 * 60 * SEC; // past its timeout, a started ticket nobody ended is dropped
const BOOT_SETTLE_MS = 10 * SEC; // a host's state this long after a start shows the run's box
const BOX_CLOCK_SLACK_MS = 5 * SEC; // between a host's clock and this one
const MARK_LASTS_MS = 5 * SEC; // a host's state this long after it refused a run is news
const STALE_AFTER_MS = 180 * SEC;

const NAME_RE = /^[a-z][a-z-]{0,15}$/;

const list = (v) => (Array.isArray(v) ? v : []);
const repoOf = (t) => t.job.slice(0, t.job.indexOf("."));
// Who takes turns: the agent's session, else its computer.
const sessionOf = (t) => t.agent.session || "@" + (t.agent.host ?? "");
const markKey = (host, gpu) => (gpu ? host + "/gpu" : host);
// A size's place among box's sizes, smallest first, or -1 for one this manager doesn't know.
const sizeRank = (size) => ["mini", "small", "medium", "large"].indexOf(size);
// Whether a refusal says anything of t: one for room on an overflow host leaves out the smaller runs (#910).
const covers = (mark, t) => sizeRank(t.size) < 0 || sizeRank(t.size) >= mark.from;

function toWaiting(t) {
  t.state = "waiting";
  delete t.host;
  delete t.since;
  delete t.until;
  delete t.startedAt;
  delete t.spend;
  delete t.passedJobs;
  delete t.passedCPU;
}

// What the scheduler needs of a host's last state, seen at seenMs.
export function roomOf(state, seenMs) {
  const m = list(state?.machines)[0] ?? {};
  return {
    seen: seenMs,
    mode: m.mode,
    free: m.free ?? null, // null from a boxd that doesn't report them: box finds out
    most: m.mostFree ?? null,
    sizes: new Map(list(m.config?.sizes).map((s) => [s.name, s])),
    boxes: list(state?.boxes).map((b) => ({
      name: String(b.name),
      size: b.size,
      state: b.state,
      gpu: b.gpu === true,
      throwaway: b.throwaway === true,
      createdAt: Date.parse(b.createdAt),
    })),
    // The host's own queue gives its next room to a job of its own.
    holding: list(state?.jobs).some((j) => j.state === "queued" && j.holding === true),
  };
}

// Why a host can't run a ticket, however long it waits there.
const CANT_RUN = new Set(["off", "paused", "cap", "offline", "mypc"]);

const NONE = { cpu: 0, memory: 0, instances: 0, disk: 0, gpu: 0 };
const FIGURES = Object.keys(NONE);
const plus = (a, b) => Object.fromEntries(FIGURES.map((k) => [k, a[k] + b[k]]));
// Whether taken fits in s, where a negative figure is no limit.
const fits = (s, taken) => FIGURES.every((k) => s[k] < 0 || taken[k] <= s[k]);

// What a new box for t takes on a host, and whether the host has such a size.
function need(room, t) {
  const s = room.sizes.get(t.size);
  return {
    ok: s !== undefined,
    n: { cpu: s?.cpus ?? 0, memory: s?.memory ?? 0, instances: 1, disk: s?.disk ?? 0, gpu: t.gpu || s?.gpu ? 1 : 0 },
  };
}

// The repo's own box on a host, when t can run in it. noReuse is the hosts that refused t although
// that box is there: a new one's room counts.
function ownBox(room, t, host) {
  if (!t.reuse || t.noReuse?.includes(host)) return undefined;
  return room.boxes.find((b) => b.name === repoOf(t) && !b.throwaway && (!t.sizeSet || b.size === t.size));
}

// Whether a takes strictly less CPU or memory than b, and no more of either.
const smaller = (a, b) => a.cpu > 0 && a.cpu <= b.cpu && a.memory <= b.memory && (a.cpu < b.cpu || a.memory < b.memory);

// Gives the waiting tickets their turns, in order: those the owner moved to the front, the last
// moved first, then those passed by at least their own CPUs on a user-managed host (#847), then
// the oldest of the session with the fewest runs. One of the first two kinds that finds no room
// holds the next room of its best eligible user-managed host: no other run gets a new box there.
// Returns [{t, host, why, passed, passedCPU}].
function planLine({ now, tickets, live, prio, off, limits, paused, rooms, marks, refuses }) {
  const leased = new Map();
  const held = new Set();
  const holdingTickets = new Set();
  const running = new Map();
  const used = new Set();
  const sent = new Set(); // by markKey: a run is on its way there
  const vPassed = new Map(); // ticket -> Map(host -> added CPUs in this plan)
  const joinIdx = new Map();
  const runs = (t) => running.get(sessionOf(t)) ?? 0;
  const lease = (host, n) => leased.set(host, plus(leased.get(host) ?? NONE, n));
  const passedOn = (t, host) =>
    (t.passed && Object.hasOwn(t.passed, host) ? t.passed[host] : 0) + (vPassed.get(t)?.get(host) ?? 0);

  // A run whose box the host's last state doesn't show yet: one reserved, or started just before.
  const leaseRun = (t) => {
    const r = rooms.get(t.host);
    if (!r || ownBox(r, t, t.host)) return;
    if (t.startedAt !== undefined && r.seen >= t.startedAt + BOOT_SETTLE_MS) return;
    const repo = repoOf(t);
    for (const b of r.boxes) {
      const key = `${t.host}/${b.name}`;
      if (!used.has(key) && (b.name === repo || b.name.startsWith(repo + "-")) && b.createdAt >= t.since - BOX_CLOCK_SLACK_MS) {
        used.add(key);
        return;
      }
    }
    lease(t.host, need(r, t).n);
  };

  // Why host can't take t now, "" when it can, before the queue wait. mayHold: only room is missing
  // there, and enough of it comes free by itself.
  const check = (t, h) => {
    const no = (why, mayHold = false) => ({ why, mayHold });
    if (Object.hasOwn(off, h.id)) return no("off");
    if (h.cloud && paused) return no("paused");
    if (h.cloud && refuses(h.id)) return no(refuses(h.id));
    const refused = marks.get(markKey(h.id, t.gpu));
    const mark = refused && covers(refused, t) ? refused : undefined;
    if (mark && now < mark.until) return no(mark.why);
    const r = rooms.get(h.id);
    const stale = r !== undefined && now - r.seen > STALE_AFTER_MS;
    // box asks such a host itself, and hands the ticket back if it can't take the run.
    // For a while after it refused one, it gets one at a time, so that the first in line gets the room.
    if (h.cloud || !r || (stale && h.overflow)) {
      return no(mark && now - mark.until < DEFAULT_RETRY_MS && sent.has(markKey(h.id, t.gpu)) ? mark.why : "");
    }
    if (stale) return no("offline");
    if (r.mode === "mypc") return no("mypc");
    const own = ownBox(r, t, h.id);
    if (own) return no(own.state === "frozen" ? "mypc" : "");
    const { ok, n } = need(r, t);
    const kept = held.has(h.id) || r.holding;
    if (!r.free || !ok) return no(kept ? "full" : "");
    const after = plus(leased.get(h.id) ?? NONE, n);
    if (n.gpu > 0 && r.free.gpu >= 0 && after.gpu > r.free.gpu) return no("gpu-busy");
    if (kept || !fits(r.free, after)) {
      // A GPU run beside another GPU box may wait hours for it, so it holds nothing (#745).
      const gpuTaken = n.gpu > 0 && r.boxes.some((b) => b.gpu && b.state !== "stopped");
      return no("full", !gpuTaken && r.most !== null && fits(r.most, n));
    }
    return no("");
  };

  // Whether h could run t now or once other runs there end.
  const canRun = (t, h) => {
    if (CANT_RUN.has(check(t, h).why)) return false;
    const r = rooms.get(h.id);
    if (h.cloud || !r || r.most === null || ownBox(r, t, h.id)) return true;
    const { ok, n } = need(r, t);
    return !ok || fits(r.most, n);
  };

  // How long t waits in line before h may take it: what the owner set for h, less the least set for
  // any host that can run t, so a run never waits for a host that isn't coming. One that is only full
  // counts as able to run it. A run that can't wait goes at once.
  const waitSet = (h) => (Object.hasOwn(limits, h.id) ? (limits[h.id].queueWaitSec ?? 0) : 0);
  const queueWait = (t, h) => {
    const own = waitSet(h);
    if (own === 0 || t.noWait) return 0;
    let least = own;
    for (const o of t.hosts) if (waitSet(o) < least && canRun(t, o)) least = waitSet(o);
    return (own - least) * SEC;
  };

  // check, and whether t has waited long enough for h. Until it has, h holds no room for it either.
  const attempt = (t, h) => {
    const { why, mayHold } = check(t, h);
    if ((why === "" || mayHold) && now < t.at + queueWait(t, h)) return { why: why || "queue-wait", mayHold: false };
    return { why, mayHold };
  };

  // Whether t has reached its 1x-CPU pass budget on user-managed host h and room alone can start
  // it there (or it already fits for a new box).
  const earnedHold = (t, h) => {
    if (h.cloud || passedOn(t, h.id) === 0) return false;
    const r = rooms.get(h.id);
    if (!r || ownBox(r, t, h.id)) return false;
    const { ok, n } = need(r, t);
    if (!ok || n.cpu <= 0 || passedOn(t, h.id) < n.cpu) return false;
    const { why, mayHold } = attempt(t, h);
    return why === "" || (why === "full" && mayHold);
  };

  const rank = (t) => {
    if (t.front !== undefined) return 0;
    if ((t.passed || vPassed.has(t)) && t.hosts.some((h) => earnedHold(t, h))) return 1;
    return 2;
  };
  // Whether a goes before b, which joined the line earlier or is a.
  const before = (a, b) => {
    const ra = rank(a);
    const rb = rank(b);
    if (ra !== rb) return ra < rb;
    if (ra === 0) return a.front > b.front;
    return ra === 2 && runs(a) < runs(b);
  };

  const wait = [];
  for (let i = 0; i < tickets.length; i++) {
    const t = tickets[i];
    joinIdx.set(t, i);
    if (t.state !== "waiting") {
      running.set(sessionOf(t), runs(t) + 1);
      leaseRun(t);
      if (t.state === "reserved") sent.add(markKey(t.host, t.gpu));
    } else if (live(t)) {
      wait.push(t);
    }
  }
  const out = [];
  const unplaced = [];
  while (wait.length > 0) {
    let best = 0;
    for (let i = 1; i < wait.length; i++) if (before(wait[i], wait[best])) best = i;
    const [t] = wait.splice(best, 1);
    const rk = rank(t);
    const p = { t, host: "", why: "", passed: [], passedCPU: 0 };
    let holds = "";
    const priority = (h) => (Object.hasOwn(prio, h.id) ? prio[h.id] : (h.priority ?? 0));
    for (const h of [...t.hosts].sort((a, b) => priority(b) - priority(a))) {
      const { why, mayHold } = attempt(t, h);
      if (why === "") {
        p.host = h.id;
        p.why = "";
        break;
      }
      // A host held back only by its queue wait would take the run, so that wait is the reason.
      if (p.why === "" || p.why === "off" || why === "queue-wait") p.why = why;
      if (mayHold && !held.has(h.id) && !holdingTickets.has(t) && holds === "") {
        if (rk === 0) {
          holds = h.id;
        } else if (rk === 1) {
          const r = rooms.get(h.id);
          const nd = r ? need(r, t) : { ok: false, n: NONE };
          if (nd.ok && nd.n.cpu > 0 && passedOn(t, h.id) >= nd.n.cpu) holds = h.id;
        }
      }
    }
    if (p.host !== "") {
      running.set(sessionOf(t), runs(t) + 1);
      sent.add(markKey(p.host, t.gpu));
      const r = rooms.get(p.host);
      if (r && !ownBox(r, t, p.host)) {
        const { ok, n } = need(r, t);
        lease(p.host, n);
        if (ok && n.cpu > 0) {
          // Credit older live waiting tickets (wherever they sort in fair order) that need strictly
          // more and are blocked only by room on p.host, at most one waiting ticket per session.
          const cands = [];
          const tIdx = joinIdx.get(t);
          for (const w of unplaced) if (joinIdx.get(w) < tIdx) cands.push(w);
          for (const w of wait) if (joinIdx.get(w) < tIdx) cands.push(w);
          cands.sort((a, b) => joinIdx.get(a) - joinIdx.get(b));
          const creditedSession = new Set();
          for (const w of cands) {
            const wh = w.hosts.find((h) => h.id === p.host && !h.cloud);
            if (!wh || ownBox(r, w, p.host)) continue;
            const wd = need(r, w);
            if (!wd.ok || !smaller(n, wd.n)) continue;
            const { why: wwhy, mayHold: wMayHold } = attempt(w, wh);
            if (wwhy !== "full" || !wMayHold) continue;
            const sess = sessionOf(w);
            if (creditedSession.has(sess)) continue;
            creditedSession.add(sess);
            if (passedOn(w, p.host) >= wd.n.cpu) continue;
            p.passed.push(w);
            p.passedCPU = n.cpu;
            let byHost = vPassed.get(w);
            if (!byHost) vPassed.set(w, (byHost = new Map()));
            byHost.set(p.host, (byHost.get(p.host) ?? 0) + n.cpu);
            if (passedOn(w, p.host) >= wd.n.cpu && !held.has(p.host) && !holdingTickets.has(w)) {
              held.add(p.host);
              holdingTickets.add(w);
            }
          }
        }
      }
    } else {
      if (holds !== "") {
        held.add(holds);
        holdingTickets.add(t);
      }
      unplaced.push(t);
    }
    out.push(p);
  }
  return out;
}

const isCount = (v) => v === undefined || (Number.isSafeInteger(v) && v >= 0);
const isFlag = (v) => v === undefined || typeof v === "boolean";

// Checks a ticket. Returns { ticket } with only what the queue keeps, or { error } with the
// message for a 400.
function checkTicket(b) {
  const error = (msg) => ({ error: msg });
  if (!isPlainObject(b)) return error("Malformed JSON body.");
  if (typeof b.job !== "string" || !TICKET_JOB_RE.test(b.job)) return error("job must be <box>.<id>.");
  if (typeof b.size !== "string" || !NAME_RE.test(b.size)) return error("size must be a box size.");
  if (!isCount(b.timeoutSec) || b.timeoutSec > MAX_TICKET_TIMEOUT_SEC) return error("timeoutSec must be from 0 to a week.");
  if (![b.sizeSet, b.gpu, b.reuse, b.noWait].every(isFlag)) return error("Malformed JSON body.");
  const agent = {};
  for (const k of ["client", "session", "host"]) {
    const v = (isPlainObject(b.agent) ? b.agent : {})[k] ?? "";
    if (typeof v !== "string" || [...v].length > MAX_TICKET_AGENT) {
      return error("agent's client, session and host are at most 100 characters each.");
    }
    agent[k] = v;
  }
  if (!Array.isArray(b.hosts) || b.hosts.length === 0 || b.hosts.length > MAX_TICKET_HOSTS) {
    return error("hosts must name from 1 to 16 hosts.");
  }
  const hosts = [];
  for (const h of b.hosts) {
    const priority = h?.priority ?? 0;
    if (typeof h?.id !== "string" || !HOST_ID_RE.test(h.id) || !Number.isInteger(priority) || Math.abs(priority) > MAX_PRIORITY) {
      return error("each host needs a valid id and priority.");
    }
    if (hosts.some((o) => o.id === h.id)) return error("hosts must name each host once.");
    hosts.push({ id: h.id, priority, cloud: h.cloud === true, overflow: h.overflow === true });
  }
  return {
    ticket: {
      job: b.job,
      size: b.size,
      sizeSet: b.sizeSet === true,
      gpu: b.gpu === true,
      reuse: b.reuse === true,
      timeoutSec: b.timeoutSec ?? 0,
      noWait: b.noWait === true,
      agent,
      hosts,
    },
  };
}

const rfc = (ms) => toRFC3339(new Date(ms));

export class Queue {
  #sql;
  #tickets = null; // in the order they joined; the table's copy, loaded once
  #saved = new Map(); // each ticket's row as last written
  // When each ticket's computer last asked. Cloudflare drops this object whenever it likes, so the
  // ticket keeps the time too (t.asked), up to ASKED_SAVE_MS old: without it a ticket nobody asks
  // about came back to life with each reload, and took the turns of runs that could go (#866).
  #asked = new Map();
  #marks = new Map(); // hosts that refused a run: {at, until, why, from}, from being the least sizeRank turned away
  #spend = null; // the cloud hosts' months (spend.js), loaded and saved with the tickets
  #savedSpend = "{}";

  constructor(sql) {
    this.#sql = sql;
  }

  static ensureSchema(sql) {
    // One row a ticket, its rowid the order they joined in, doc the ticket.
    sql.exec("CREATE TABLE IF NOT EXISTS tickets (job TEXT PRIMARY KEY, doc TEXT NOT NULL)");
    // One row: what each cloud host has spent this month, as spend.js keeps it (#874).
    sql.exec("CREATE TABLE IF NOT EXISTS spend (id INTEGER PRIMARY KEY CHECK (id = 1), doc TEXT NOT NULL)");
  }

  #revertPassed(t) {
    if (t.host && t.passedCPU > 0 && Array.isArray(t.passedJobs)) {
      for (const job of t.passedJobs) {
        const w = this.#ticket(job);
        if (!w?.passed || !Object.hasOwn(w.passed, t.host)) continue;
        w.passed[t.host] -= t.passedCPU;
        if (w.passed[t.host] <= 0) {
          delete w.passed[t.host];
          if (Object.keys(w.passed).length === 0) delete w.passed;
        }
      }
    }
    delete t.passedJobs;
    delete t.passedCPU;
  }

  #load(now) {
    if (this.#tickets === null) {
      const rows = this.#sql.exec("SELECT job, doc FROM tickets ORDER BY rowid").toArray();
      this.#tickets = rows.map((r) => JSON.parse(r.doc));
      this.#saved = new Map(rows.map((r) => [r.job, r.doc]));
      this.#savedSpend = this.#sql.exec("SELECT doc FROM spend").toArray()[0]?.doc ?? "{}";
      this.#spend = new Spend(JSON.parse(this.#savedSpend));
    }
    // Reservations that ran out, started runs nobody ended, and tickets a day old.
    for (const t of this.#tickets) {
      if (t.state === "reserved" && now >= t.until) {
        this.#revertPassed(t);
        toWaiting(t);
      }
      // Its laptop went away: the job counts for as long as it could have run.
      if (t.state === "started" && now >= t.until && t.spend) this.#spend.owe(t, t.until, now);
    }
    this.#tickets = this.#tickets.filter(
      (t) => !(t.state === "started" && now >= t.until) && !(t.state === "waiting" && now - t.at >= QUEUE_MAX_AGE_MS)
    );
  }

  // Writes the rows that changed; a check that changed nothing writes none, but for t.asked.
  #save() {
    const keep = new Set();
    for (const t of this.#tickets) {
      keep.add(t.job);
      const doc = JSON.stringify(t);
      if (this.#saved.get(t.job) === doc) continue;
      this.#sql.exec("INSERT INTO tickets (job, doc) VALUES (?, ?) ON CONFLICT(job) DO UPDATE SET doc = excluded.doc", t.job, doc);
      this.#saved.set(t.job, doc);
    }
    for (const job of this.#saved.keys()) {
      if (keep.has(job)) continue;
      this.#sql.exec("DELETE FROM tickets WHERE job = ?", job);
      this.#saved.delete(job);
    }
    const spend = JSON.stringify(this.#spend);
    if (spend !== this.#savedSpend) {
      this.#sql.exec("INSERT INTO spend (id, doc) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET doc = excluded.doc", spend);
      this.#savedSpend = spend;
    }
  }

  #ticket(job) {
    return this.#tickets.find((t) => t.job === job);
  }

  #drop(job) {
    this.#tickets = this.#tickets.filter((t) => t.job !== job);
    this.#asked.delete(job);
  }

  #plan(now, fleet) {
    const why = new Map();
    return planLine({
      refuses: (id) => {
        if (!why.has(id)) why.set(id, this.#spend.leavesOut(id, this.#tickets, fleet.limits[id], now));
        return why.get(id);
      },
      ...fleet,
      now,
      tickets: this.#tickets,
      marks: this.#marks,
      live: (t) => now - (this.#asked.get(t.job) ?? t.asked ?? t.at) <= TICKET_TTL_MS,
    });
  }

  // Gives the asked jobs their turns and says where each stands.
  #answer(now, fleet, jobs) {
    for (const job of jobs) {
      this.#asked.set(job, now);
      const t = this.#ticket(job);
      if (t && now - (t.asked ?? t.at) >= ASKED_SAVE_MS) t.asked = now;
    }
    const plan = this.#plan(now, fleet);
    const out = jobs.map((job) => {
      const t = this.#ticket(job);
      if (!t) {
        this.#asked.delete(job);
        return { job, state: "gone" };
      }
      const a = { job, state: t.state, at: rfc(t.at) };
      if (t.state === "waiting") {
        const i = plan.findIndex((p) => p.t === t);
        if (plan[i].host === "") {
          a.position = i + 1;
          a.why = plan[i].why;
          if (t.noWait) this.#drop(job);
          return a;
        }
        t.state = "reserved";
        t.host = plan[i].host;
        t.since = now;
        if (plan[i].passedCPU > 0 && plan[i].passed.length > 0) {
          t.passedCPU = plan[i].passedCPU;
          t.passedJobs = [];
          for (const w of plan[i].passed) {
            if (!w.passed) w.passed = {};
            const prev = Object.hasOwn(w.passed, t.host) ? w.passed[t.host] : 0;
            w.passed[t.host] = prev + t.passedCPU;
            t.passedJobs.push(w.job);
          }
        }
      }
      a.state = t.state;
      a.host = t.host;
      if (t.state === "reserved") {
        t.until = now + TICKET_TTL_MS;
        a.until = rfc(t.until);
      }
      return a;
    });
    this.#save();
    return out;
  }

  // A host pushed its state: what it refused a while ago it may take now.
  sawHost(id, now) {
    for (const gpu of [false, true]) {
      const key = markKey(id, gpu);
      if (this.#marks.has(key) && now - this.#marks.get(key).at >= MARK_LASTS_MS) this.#marks.delete(key);
    }
  }

  // The line as pages and box list it: runs being sent, those that take turns in that order, then
  // those whose computer doesn't answer. A started ticket isn't in it.
  view(now, fleet) {
    this.#load(now);
    const show = (t, more) => {
      const v = { job: t.job, at: rfc(t.at), size: t.size, agent: t.agent, hosts: t.hosts.map((h) => h.id), state: t.state, ...more };
      if (t.gpu) v.gpu = true;
      if (t.host) v.host = t.host;
      if (t.front !== undefined) v.front = true;
      return v;
    };
    const plan = this.#plan(now, fleet);
    const placed = new Set(plan.map((p) => p.t));
    return [
      ...this.#tickets.filter((t) => t.state === "reserved").map((t) => show(t)),
      ...plan.map((p, i) => show(p.t, p.why ? { position: i + 1, why: p.why } : { position: i + 1 })),
      ...this.#tickets.filter((t) => t.state === "waiting" && !placed.has(t)).map((t) => show(t, { asleep: true })),
    ];
  }

  // GET /v1/fleet's spend: each cloud host's month.
  spend(now, fleet) {
    this.#load(now);
    return this.#spend.all(this.#tickets, fleet.limits, now);
  }

  // POST /v1/hosts/{id}/spend: box reports what it or the runner has counted, and gets the month.
  report(id, body, now, fleet) {
    this.#load(now);
    if (!HOST_ID_RE.test(id)) return jsonError(400, "bad_request", "Invalid host ID.");
    const { report, error } = checkReport(body, false);
    const refused = error ?? this.#spend.report(id, report, false, now);
    if (refused) return jsonError(400, "bad_request", refused);
    // A job that is counted has ended, even if the request that said so was lost.
    for (const job of report.jobs) {
      const t = this.#ticket(job);
      if (t?.state === "started" && t.host === id) this.#drop(job);
    }
    this.#save();
    return jsonResponse(200, this.#spend.view(id, this.#tickets, fleet.limits[id], now));
  }

  // Answers a queue route. fleet is {prio, off, paused, rooms, limits}; body the request's JSON, undefined
  // when it had none; asHost whether it came with the host's token or from the owner's page, which
  // can't end a run that started.
  handle(route, job, body, asHost, now, fleet) {
    this.#load(now);
    const bad = (msg) => jsonError(400, "bad_request", msg);
    const one = (j) => jsonResponse(200, this.#answer(now, fleet, [j])[0]);
    const t = job === undefined ? undefined : this.#ticket(job);
    switch (route) {
      case "queue": {
        const { ticket, error } = checkTicket(body);
        if (error) return bad(error);
        if (!this.#ticket(ticket.job)) {
          if (this.#tickets.length >= MAX_TICKETS) return jsonError(503, "queue_full", "The queue is full.");
          this.#tickets.push({ ...ticket, at: now, state: "waiting" });
        }
        return one(ticket.job);
      }
      case "queue_check": {
        const jobs = body?.jobs;
        if (!Array.isArray(jobs) || jobs.length === 0 || jobs.length > MAX_CHECK_JOBS || !jobs.every((j) => typeof j === "string")) {
          return bad("The body needs jobs, a list of 1 to 100 job IDs.");
        }
        return jsonResponse(200, { tickets: this.#answer(now, fleet, jobs) });
      }
      case "queue_drop": {
        if (!t) return jsonResponse(200, { job, state: "gone" });
        if (t.state === "started" && asHost) {
          return jsonError(409, "started", "It started already, so cancel the job on its host.");
        }
        const a = { job, state: t.state };
        if (t.state === "reserved") this.#revertPassed(t);
        if (t.host) {
          a.host = t.host;
          this.#endMarks(t.host, now); // a run that ended leaves room there
        }
        if (t.state === "started" && t.spend) this.#spend.owe(t, now, now);
        this.#drop(job);
        this.#save();
        return jsonResponse(200, a);
      }
      case "queue_front": {
        const by = body?.by ?? "";
        if (!isPlainObject(body) || typeof by !== "string" || [...by].length > MAX_PRIORITIES_BY) {
          return bad("The body needs a string by of at most 100 characters.");
        }
        if (t?.state !== "waiting") return jsonError(404, "not_queued", "No such job is waiting.");
        t.front = now;
        t.frontBy = by.trim();
        this.#save();
        return jsonResponse(200, { job, state: t.state, position: 1 });
      }
      case "queue_start": {
        if (typeof body?.host !== "string" || !HOST_ID_RE.test(body.host)) return bad("The body needs the host it starts on.");
        if (!t || t.host !== body.host) {
          return jsonError(409, "not_reserved", "The reservation ran out, so another run may have that room.");
        }
        if (t.state === "reserved") {
          let until = now + (t.timeoutSec > 0 ? t.timeoutSec * SEC + STARTED_SLACK_MS : QUEUE_MAX_AGE_MS);
          if (t.hosts.some((h) => h.id === t.host && h.cloud)) {
            // The cap and the jobs at once are checked and the job recorded in this one request, so
            // two laptops can't both take the last place (#874).
            const limits = fleet.limits[t.host];
            let cost = oldBoxCost(t, limits);
            if (body.spend !== undefined) {
              const { report, error } = checkReport(body.spend, true);
              const refused = error ?? this.#spend.report(t.host, report, true, now);
              if (refused) return bad(refused);
              cost = { source: report.source, laptop: report.laptop, rateUSD: report.rateUSD, maxSec: report.maxSec };
            }
            const { why, message } = this.#spend.refuses(t.host, this.#tickets, limits, now);
            if (why) {
              this.#spend.refused(t.host, now);
              this.#revertPassed(t);
              toWaiting(t);
              this.#save();
              return jsonError(409, why, message);
            }
            t.spend = cost;
            until = now + cost.maxSec * SEC;
          }
          t.state = "started";
          t.startedAt = now;
          t.until = until;
          delete t.passedJobs;
          delete t.passedCPU;
          this.#save();
        }
        return jsonResponse(200, { job, state: t.state, host: t.host, at: rfc(t.at) });
      }
      case "queue_release":
        return this.#release(t, job, body, now) ?? one(job);
    }
    return jsonError(404, "not_found", "Unknown route.");
  }

  // Lets runs go to host again.
  #endMarks(host, now) {
    for (const gpu of [false, true]) {
      const mark = this.#marks.get(markKey(host, gpu));
      if (mark && now < mark.until) mark.until = now;
    }
  }

  // A host didn't take the run; undefined when the ticket is still in the line.
  #release(t, job, b, now) {
    if (
      typeof b?.host !== "string" || !HOST_ID_RE.test(b.host) || typeof b.why !== "string" || !NAME_RE.test(b.why) ||
      !isFlag(b.unfit) || !isCount(b.retrySec)
    ) {
      return jsonError(400, "bad_request", "The body needs host, why and, optionally, unfit and retrySec.");
    }
    if (!t) return jsonResponse(200, { job, state: "gone" });
    if (t.host !== b.host && t.state !== "waiting") return undefined;
    this.#revertPassed(t);
    toWaiting(t);
    if (!b.unfit) {
      const retry = Math.min((b.retrySec ?? 0) * SEC, MAX_RETRY_MS) || DEFAULT_RETRY_MS;
      const room = b.why === "busy" && t.hosts.some((h) => h.id === b.host && h.overflow);
      const old = this.#marks.get(markKey(b.host, t.gpu));
      const from = room ? Math.max(sizeRank(t.size), 0) : 0;
      // A larger run already on its way there says nothing new of a smaller one refused before.
      this.#marks.set(markKey(b.host, t.gpu), { at: now, until: now + retry, why: b.why, from: old && now < old.until ? Math.min(from, old.from) : from });
      t.noReuse = [...(t.noReuse ?? []).filter((h) => h !== b.host), b.host];
      return undefined;
    }
    t.hosts = t.hosts.filter((h) => h.id !== b.host);
    if (t.hosts.length > 0) return undefined;
    this.#drop(job);
    this.#save();
    return jsonResponse(200, { job, state: "gone", why: "unfit" });
  }
}
