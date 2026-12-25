import { findJob, mergeStates } from "./dash.js";
import {
  COMMAND_ID_RE,
  HOST_ID_RE,
  MAX_BODY_BYTES,
  MAX_RESULT_BODY_BYTES,
  isApiPath,
  jsonError,
  jsonResponse,
  matchApiRoute,
  matchRoute,
  readLimitedBody,
  requiredRole,
  toRFC3339,
} from "./http.js";
import { checkHostOff, withHostOff } from "./hostoff.js";
import { checkPriorities, prioritiesJSON } from "./priorities.js";
import { NOTES_HISTORY, NoteError, applyAppend, applyPut, notesJSON } from "./notes.js";

export const DAILY_LIMIT = 100000;
export const STALE_MS = 180 * 1000;
// A control nobody collected expires this long after it was queued.
export const COMMAND_TTL_MS = 60 * 1000;
// Controls and their results are deleted this long after they were queued or answered.
export const COMMAND_KEEP_MS = 10 * 60 * 1000;
// Hosts poll for controls every FAST_POLL_SEC while an owner was seen this recently, else SLOW_POLL_SEC.
export const VIEWER_WINDOW_MS = 5 * 60 * 1000;
export const FAST_POLL_SEC = 3;
export const SLOW_POLL_SEC = 30;

const RFC3339_RE = /^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$/;
const utf8Decoder = new TextDecoder("utf-8", { fatal: true });
const utf8Encoder = new TextEncoder();

function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function newCommandId() {
  const bytes = crypto.getRandomValues(new Uint8Array(6));
  return "c-" + Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

// Parses a JSON body; undefined when it is empty, isn't UTF-8 or isn't JSON.
function parseJSON(bytes) {
  try {
    const text = utf8Decoder.decode(bytes);
    return text.trim() === "" ? undefined : JSON.parse(text);
  } catch {
    return undefined;
  }
}

async function readJSON(request) {
  return parseJSON(new Uint8Array(await request.arrayBuffer()));
}

// cloud-pause.json: paused, then who set it and when, once someone has.
function pauseJSON(p) {
  const out = { paused: p.paused };
  if (p.by) out.by = p.by;
  if (p.at) out.at = p.at;
  return out;
}

export class Fleet {
  #sql;
  #now;
  #initialized = false;
  // Requests not yet added to the usage table, by day: a control poll that finds nothing
  // writes no row, and is counted with the next request that writes one.
  #pendingUsage = new Map();

  /**
   * @param {{ storage: { sql: { exec: (query: string, ...bindings: unknown[]) => any } } }} ctx
   * @param {Record<string, unknown>} env
   * @param {{ now?: () => Date | number | string }} [options]
   */
  constructor(ctx, env, options = {}) {
    this.#sql = ctx.storage.sql;
    this.#now = options.now ?? (() => new Date());
    void env;
  }

  #currentDate() {
    const val = this.#now();
    return val instanceof Date ? val : new Date(val);
  }

  #ensureSchema() {
    if (this.#initialized) return;
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS hosts (
        id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        seq INTEGER NOT NULL,
        state TEXT NOT NULL,
        seen_at TEXT NOT NULL
      )`
    );
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS usage (
        day TEXT PRIMARY KEY,
        requests INTEGER NOT NULL
      )`
    );
    // Small settings and marks: "viewer_seen_at" is when an owner last made an /api/* request,
    // "cloud_pause" the pause on cloud launches as cloud-pause.json, "priorities" the tier list
    // as priorities.json (#537), "hosts_off" the hosts turned off, {id: {by, at}} (#567).
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS meta (
        key TEXT PRIMARY KEY,
        value TEXT NOT NULL
      )`
    );
    // The page's controls, queued per host (docs/dashboard-cloud.md, "Phase B"). Times are
    // Unix milliseconds; collected_at and result_at stay null until they happen. body and
    // result_body are JSON text.
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS commands (
        id TEXT PRIMARY KEY,
        host_id TEXT NOT NULL,
        method TEXT NOT NULL,
        path TEXT NOT NULL,
        body TEXT,
        by TEXT NOT NULL,
        created_at INTEGER NOT NULL,
        collected_at INTEGER,
        result_status INTEGER,
        result_body TEXT,
        result_at INTEGER
      )`
    );
    // Host notes (#478), one row a host, doc the notes as GET answers them; notes_history
    // holds the last NOTES_HISTORY versions each change replaced.
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS notes (
        id TEXT PRIMARY KEY,
        rev INTEGER NOT NULL,
        doc TEXT NOT NULL
      )`
    );
    this.#sql.exec(
      `CREATE TABLE IF NOT EXISTS notes_history (
        id TEXT NOT NULL,
        rev INTEGER NOT NULL,
        doc TEXT NOT NULL,
        PRIMARY KEY (id, rev)
      )`
    );
    this.#initialized = true;
  }

  // A host's notes; rev 0 and nothing else when it has none.
  #notes(id) {
    const rows = this.#sql.exec("SELECT doc FROM notes WHERE id = ?", id).toArray();
    return rows.length ? JSON.parse(rows[0].doc) : { id, rev: 0 };
  }

  // GET /v1/hosts/{id}/notes, or with ?rev=N an earlier version kept in notes_history.
  #getNotes(id, url) {
    const cur = this.#notes(id);
    const raw = url.searchParams.get("rev");
    if (raw === null || raw === "") return jsonResponse(200, cur);
    const rev = /^[0-9]{1,15}$/.test(raw) ? Number(raw) : 0;
    if (rev < 1) return jsonError(400, "bad_request", "rev must be a revision number.");
    if (rev === cur.rev) return jsonResponse(200, cur);
    const rows = this.#sql.exec("SELECT doc FROM notes_history WHERE id = ? AND rev = ?", id, rev).toArray();
    if (rows.length) return jsonResponse(200, JSON.parse(rows[0].doc));
    return jsonError(404, "not_found", `Revision ${rev} isn't kept; the last ${NOTES_HISTORY + 1} are.`);
  }

  // PUT /v1/hosts/{id}/notes or POST .../notes/log: the change applied, the version it
  // replaces kept, and the notes as they now are.
  // body is the request's JSON, undefined when it wasn't JSON.
  #writeNotes(body, id, appendOnly, nowIso) {
    if (body === undefined) return jsonError(400, "bad_request", "Malformed JSON body.");
    const cur = this.#notes(id);
    let next;
    try {
      next = appendOnly ? applyAppend(cur, body, nowIso) : applyPut(cur, body, nowIso);
    } catch (err) {
      if (err instanceof NoteError) return jsonError(err.status, err.code, err.message);
      throw err;
    }
    if (cur.rev > 0) {
      this.#sql.exec("INSERT OR REPLACE INTO notes_history (id, rev, doc) VALUES (?, ?, ?)", id, cur.rev, JSON.stringify(cur));
      this.#sql.exec(
        "DELETE FROM notes_history WHERE id = ? AND rev <= (SELECT max(rev) FROM notes_history WHERE id = ?) - ?",
        id,
        id,
        NOTES_HISTORY
      );
    }
    this.#sql.exec(
      `INSERT INTO notes (id, rev, doc) VALUES (?, ?, ?)
       ON CONFLICT(id) DO UPDATE SET rev = excluded.rev, doc = excluded.doc`,
      id,
      next.rev,
      JSON.stringify(next)
    );
    return jsonResponse(200, next);
  }

  #setMeta(key, value) {
    this.#sql.exec(
      `INSERT INTO meta (key, value) VALUES (?, ?)
       ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
      key,
      value
    );
  }

  /**
   * When an owner last made an /api/* request (RFC 3339), or null if none has. The control
   * poll interval reads it.
   * @returns {string | null}
   */
  viewerSeenAt() {
    this.#ensureSchema();
    const rows = this.#sql.exec("SELECT value FROM meta WHERE key = 'viewer_seen_at'").toArray();
    return rows.length ? rows[0].value : null;
  }

  /**
   * The pause on cloud launches, as cloud-pause.json; unpaused if nobody has set it.
   * @returns {{ paused: boolean, by?: string, at?: string }}
   */
  cloudPause() {
    return this.#readCloudPause() ?? { paused: false }; // a bad row reads as never set
  }

  /** The saved pause, unpaused if never set, or null if its row can't be read. */
  #readCloudPause() {
    this.#ensureSchema();
    const rows = this.#sql.exec("SELECT value FROM meta WHERE key = 'cloud_pause'").toArray();
    if (rows.length === 0) return { paused: false };
    try {
      const p = JSON.parse(rows[0].value);
      if (isPlainObject(p) && typeof p.paused === "boolean") return pauseJSON(p);
    } catch {
      // falls through to null
    }
    return null;
  }

  #setCloudPause(paused, by, nowIso) {
    const p = pauseJSON({ paused, by, at: nowIso });
    this.#setMeta("cloud_pause", JSON.stringify(p));
    return p;
  }

  /**
   * The tier list as priorities.json, {hosts: {}} if nobody has set it; null if its row can't be
   * read, which is an error rather than "no priorities".
   * @returns {{ hosts: Record<string, number>, by?: string, at?: string } | null}
   */
  priorities() {
    this.#ensureSchema();
    const rows = this.#sql.exec("SELECT value FROM meta WHERE key = 'priorities'").toArray();
    if (rows.length === 0) return { hosts: {} };
    try {
      const p = JSON.parse(rows[0].value);
      if (isPlainObject(p) && isPlainObject(p.hosts)) return prioritiesJSON(p);
    } catch {
      // falls through to null
    }
    return null;
  }

  // Replaces the whole list with body's; by is who set it.
  #setPriorities(body, nowIso) {
    const checked = checkPriorities(body);
    if (checked.error) return jsonError(400, "bad_request", checked.error);
    const p = prioritiesJSON({ hosts: checked.hosts, by: checked.by, at: nowIso });
    this.#setMeta("priorities", JSON.stringify(p));
    return jsonResponse(200, p);
  }

  /**
   * The hosts turned off, by ID, {} if none is; null if the row can't be read, which is an error
   * rather than "every host is on".
   * @returns {Record<string, { by?: string, at: string }> | null}
   */
  hostsOff() {
    this.#ensureSchema();
    const rows = this.#sql.exec("SELECT value FROM meta WHERE key = 'hosts_off'").toArray();
    if (rows.length === 0) return {};
    try {
      const off = JSON.parse(rows[0].value);
      if (isPlainObject(off)) return off;
    } catch {
      // falls through to null
    }
    return null;
  }

  // Turns one host off or on; by is who did.
  #setHostOff(id, body, nowIso) {
    const change = checkHostOff(body);
    if (change.error) return jsonError(400, "bad_request", change.error);
    const now = this.hostsOff();
    if (now === null) return jsonError(500, "internal", "Can't read which hosts are off, so nothing changed.");
    const next = withHostOff(now, id, change, nowIso);
    if (next.error) return jsonError(400, "bad_request", next.error);
    this.#setMeta("hosts_off", JSON.stringify(next.hosts));
    return jsonResponse(200, change.by ? { off: change.off, by: change.by, at: nowIso } : { off: change.off, at: nowIso });
  }

  #pollSec(nowMs) {
    const seen = Date.parse(this.viewerSeenAt() ?? "");
    return Number.isFinite(seen) && nowMs - seen <= VIEWER_WINDOW_MS ? FAST_POLL_SEC : SLOW_POLL_SEC;
  }

  // The dashboard's /api/*, for an owner the Worker has checked with Cloudflare Access. The
  // Worker sets x-controller-by to the verified Access email.
  async #api(request, url) {
    const by = request.headers.get("x-controller-by") ?? "";
    if (request.headers.get("x-controller-role") !== "owner" || by === "") {
      return jsonError(403, "forbidden", "Token lacks permission for this endpoint.");
    }
    this.#ensureSchema();
    const now = this.#currentDate();
    const nowIso = toRFC3339(now);
    this.#recordUsage(nowIso.slice(0, 10));
    this.#setMeta("viewer_seen_at", nowIso);

    const matched = matchApiRoute(url.pathname, request.method);
    if (!matched) {
      return jsonError(404, "not_on_controller", "This is on the host's own dashboard, not the controller's.");
    }
    if (!matched.methods.includes(request.method)) {
      return jsonError(405, "method_not_allowed", "Method not allowed.", { Allow: matched.methods.join(", ") });
    }
    if (matched.route === "state") {
      const rows = this.#sql.exec("SELECT id, state, seen_at FROM hosts").toArray();
      const state = mergeStates(rows, now, STALE_MS, toRFC3339);
      const pause = this.cloudPause();
      state.cloudPaused = pause.paused;
      if (pause.by) state.cloudPausedBy = pause.by;
      if (pause.at) state.cloudPausedAt = pause.at;
      const priorities = this.priorities();
      if (priorities) state.priorities = priorities; // left out when it can't be read
      const off = this.hostsOff();
      if (off && Object.keys(off).length) state.hostsOff = off;
      return jsonResponse(200, state);
    }
    if (matched.route === "job") {
      const rows = this.#sql.exec("SELECT state, seen_at FROM hosts").toArray();
      const job = findJob(rows, matched.key);
      if (job) return jsonResponse(200, job);
      return jsonError(404, "not_on_controller", "The controller has only the jobs hosts last reported; older ones are on the host's own dashboard.");
    }
    if (matched.route === "command") {
      return this.#pageCommand(matched.id, now.getTime());
    }
    if (matched.route === "notes") {
      // A host page's notes (#499), the host named as controls name it. The Worker changes them
      // itself, by the owner's Access email; they are never queued for the host.
      const host = request.headers.get("x-agent-box-host") ?? "";
      if (!HOST_ID_RE.test(host)) {
        return jsonError(400, "bad_request", "X-Agent-Box-Host must name the host whose notes these are.");
      }
      if (request.method === "GET") return jsonResponse(200, { notes: this.#notes(host), editable: true });
      if (request.headers.get("x-agent-box") !== "1") {
        return jsonError(403, "forbidden", "Changing notes needs the X-Agent-Box: 1 header.");
      }
      const body = await readJSON(request);
      if (!isPlainObject(body)) return jsonError(400, "bad_request", "Malformed JSON body.");
      const res = this.#writeNotes({ ...body, by }, host, false, nowIso);
      if (res.status !== 200) return res;
      return jsonResponse(200, { notes: await res.json(), editable: true });
    }

    // A control or the cloud pause: a POST the page sends as it does to boxd.
    if (request.headers.get("x-agent-box") !== "1") {
      return jsonError(403, "forbidden", "A control needs the X-Agent-Box: 1 header.");
    }
    const body = await readJSON(request);
    if (body === undefined) {
      return jsonError(400, "bad_request", "A control needs a JSON body.");
    }
    if (matched.route === "cloud_pause") {
      if (!isPlainObject(body) || typeof body.paused !== "boolean") {
        return jsonError(400, "bad_request", "The body needs a boolean paused.");
      }
      return jsonResponse(200, this.#setCloudPause(body.paused, by, nowIso));
    }
    if (matched.route === "priorities") {
      // by is the Access email, whatever the body says.
      return this.#setPriorities(isPlainObject(body) ? { ...body, by } : body, nowIso);
    }
    if (matched.route === "host_off") {
      if (!HOST_ID_RE.test(matched.id)) return jsonError(400, "bad_request", "Invalid host ID.");
      return this.#setHostOff(matched.id, isPlainObject(body) ? { ...body, by } : body, nowIso);
    }
    return this.#queueControl(request.headers.get("x-agent-box-host") ?? "", matched.path, body, by, now.getTime());
  }

  // POST of a control: queued for its host, answered 202 page-command-queued.json.
  #queueControl(host, path, body, by, nowMs) {
    if (!HOST_ID_RE.test(host)) {
      return jsonError(400, "bad_request", "X-Agent-Box-Host must name the host the control is for.");
    }
    if (this.#sql.exec("SELECT id FROM hosts WHERE id = ?", host).toArray().length === 0) {
      return jsonError(400, "bad_request", "X-Agent-Box-Host names a host the controller hasn't heard from.");
    }
    // Queueing is the only thing that adds rows, so old ones go here: an unanswered control
    // ten minutes after it was queued, an answered one ten minutes after its result.
    this.#sql.exec("DELETE FROM commands WHERE coalesce(result_at, created_at) < ?", nowMs - COMMAND_KEEP_MS);
    const id = newCommandId();
    this.#sql.exec(
      "INSERT INTO commands (id, host_id, method, path, body, by, created_at) VALUES (?, ?, 'POST', ?, ?, ?, ?)",
      id,
      host,
      path,
      JSON.stringify(body),
      by,
      nowMs
    );
    return jsonResponse(202, { id, status: "queued" });
  }

  // GET /api/commands/{id}: page-command.json.
  #pageCommand(id, nowMs) {
    const rows = COMMAND_ID_RE.test(id)
      ? this.#sql
          .exec("SELECT id, host_id, created_at, collected_at, result_status, result_body, result_at FROM commands WHERE id = ?", id)
          .toArray()
      : [];
    if (rows.length === 0) {
      return jsonError(404, "not_found", "No such control: it was never queued, or is over 10 minutes old.");
    }
    const row = rows[0];
    let status = "queued";
    if (row.result_at !== null) status = "done";
    else if (row.collected_at !== null) status = "running";
    else if (nowMs - row.created_at > COMMAND_TTL_MS) status = "expired";
    const out = { id: row.id, host: row.host_id, status, createdAt: toRFC3339(new Date(row.created_at)) };
    if (status === "done") {
      out.result = { status: row.result_status };
      if (row.result_body !== null) out.result.body = JSON.parse(row.result_body);
    }
    return jsonResponse(200, out);
  }

  // GET /v1/hosts/{id}/commands: the host's waiting controls, marked collected. A poll that
  // finds none writes no row.
  #collect(hostId, now) {
    const nowMs = now.getTime();
    const day = toRFC3339(now).slice(0, 10);
    const rows = this.#sql
      .exec(
        `UPDATE commands SET collected_at = ?
         WHERE host_id = ? AND collected_at IS NULL AND created_at >= ?
         RETURNING rowid AS seq, id, method, path, body, by, created_at`,
        nowMs,
        hostId,
        nowMs - COMMAND_TTL_MS
      )
      .toArray();
    if (rows.length === 0) {
      this.#pendingUsage.set(day, (this.#pendingUsage.get(day) ?? 0) + 1);
    } else {
      this.#recordUsage(day);
    }
    rows.sort((a, b) => a.seq - b.seq); // queue order
    const commands = rows.map((row) => {
      const c = { id: row.id, method: row.method, path: row.path };
      if (row.body !== null) c.body = JSON.parse(row.body);
      c.by = row.by;
      c.createdAt = toRFC3339(new Date(row.created_at));
      return c;
    });
    return jsonResponse(200, { pollSec: this.#pollSec(nowMs), commands });
  }

  // POST /v1/hosts/{id}/commands/{cid}/result, for a control this host collected.
  async #result(request, hostId, cid, nowMs) {
    const rows = COMMAND_ID_RE.test(cid)
      ? this.#sql.exec("SELECT host_id, collected_at FROM commands WHERE id = ?", cid).toArray()
      : [];
    if (rows.length === 0 || rows[0].host_id !== hostId || rows[0].collected_at === null) {
      return jsonError(404, "not_found", "This host collected no control with that ID.");
    }
    const res = await readJSON(request);
    if (!isPlainObject(res) || !Number.isInteger(res.status) || res.status < 100 || res.status > 599) {
      return jsonError(400, "bad_request", "A result needs an HTTP status and, optionally, a JSON body.");
    }
    let body = null;
    if (res.body !== undefined && res.body !== null) {
      body = JSON.stringify(res.body);
      if (utf8Encoder.encode(body).byteLength > MAX_RESULT_BODY_BYTES) {
        return jsonError(413, "too_large", `The result's body exceeds the ${MAX_RESULT_BODY_BYTES}-byte limit.`);
      }
    }
    this.#sql.exec(
      "UPDATE commands SET result_status = ?, result_body = ?, result_at = ? WHERE id = ?",
      res.status,
      body,
      nowMs,
      cid
    );
    return new Response(null, { status: 204 });
  }

  // PUT /v1/cloud/pause: boxd's own pause button, {paused, by}.
  async #putCloudPause(request, nowIso) {
    const body = await readJSON(request);
    if (!isPlainObject(body) || typeof body.paused !== "boolean" || (body.by !== undefined && typeof body.by !== "string")) {
      return jsonError(400, "bad_request", "The body needs a boolean paused and, optionally, a string by.");
    }
    return jsonResponse(200, this.#setCloudPause(body.paused, (body.by ?? "").trim(), nowIso));
  }

  // Adds this request, and any that empty polls left pending, to their days' counts.
  #recordUsage(day) {
    this.#pendingUsage.set(day, (this.#pendingUsage.get(day) ?? 0) + 1);
    for (const [d, n] of this.#pendingUsage) {
      this.#sql.exec(
        `INSERT INTO usage (day, requests) VALUES (?, ?)
         ON CONFLICT(day) DO UPDATE SET requests = requests + excluded.requests`,
        d,
        n
      );
    }
    this.#pendingUsage.clear();
  }

  /**
   * Handles controller-v1 and dashboard /api/* requests routed to the singleton Fleet Durable Object.
   * @param {Request} request
   * @returns {Promise<Response>}
   */
  async fetch(request) {
    const url = new URL(request.url);
    if (isApiPath(url.pathname)) {
      return this.#api(request, url);
    }
    const matched = matchRoute(url.pathname);
    if (!matched) {
      return jsonError(404, "not_found", "Unknown route.");
    }
    if (!matched.methods.includes(request.method)) {
      return jsonError(405, "method_not_allowed", "Method not allowed.", { Allow: matched.methods.join(", ") });
    }

    const role = request.headers.get("x-controller-role");
    const expectedRole = requiredRole(matched, request.method);
    if (expectedRole === "any" ? role !== "host" && role !== "client" : role !== expectedRole) {
      return jsonError(403, "forbidden", "Token lacks permission for this endpoint.");
    }
    if (matched.rawId !== undefined && !HOST_ID_RE.test(matched.rawId)) {
      return jsonError(400, "bad_request", "Invalid host ID.");
    }

    this.#ensureSchema();
    const now = this.#currentDate();
    const nowIso = toRFC3339(now);
    const day = nowIso.slice(0, 10);
    if (matched.route === "commands") {
      return this.#collect(matched.rawId, now);
    }
    this.#recordUsage(day);

    if (matched.route === "command_result") {
      return this.#result(request, matched.rawId, matched.rawCid, now.getTime());
    }

    if (matched.route === "cloud_pause") {
      if (request.method === "GET") return jsonResponse(200, this.cloudPause());
      return this.#putCloudPause(request, nowIso);
    }

    if (matched.route === "fleet") {
      // Any one unreadable is a 500, as boxd's manager answers: box takes it as paused.
      const priorities = this.priorities();
      if (priorities === null) return jsonError(500, "internal", "Can't read the saved priorities.");
      const cloudPause = this.#readCloudPause();
      if (cloudPause === null) return jsonError(500, "internal", "Can't read the saved cloud pause.");
      const off = this.hostsOff();
      if (off === null) return jsonError(500, "internal", "Can't read which hosts are off.");
      return jsonResponse(200, Object.keys(off).length ? { cloudPause, priorities, off } : { cloudPause, priorities });
    }
    if (matched.route === "priorities") {
      return this.#setPriorities(await readJSON(request), nowIso);
    }
    if (matched.route === "host_off") {
      return this.#setHostOff(matched.rawId, await readJSON(request), nowIso);
    }

    if (matched.route === "notes") {
      const rows = this.#sql.exec("SELECT doc FROM notes ORDER BY id").toArray();
      return jsonResponse(200, { notes: rows.map((row) => notesJSON(JSON.parse(row.doc))) });
    }
    if (matched.route === "host_notes" && request.method === "GET") {
      return this.#getNotes(matched.rawId, url);
    }
    if (matched.route === "host_notes" || matched.route === "note_log") {
      return this.#writeNotes(await readJSON(request), matched.rawId, matched.route === "note_log", nowIso);
    }

    if (matched.route === "usage") {
      const row = this.#sql.exec("SELECT requests FROM usage WHERE day = ?", day).one();
      return jsonResponse(200, { day, requests: row.requests, limit: DAILY_LIMIT });
    }

    if (matched.route === "hosts") {
      const nowMs = now.getTime();
      const rows = this.#sql
        .exec("SELECT id, name, state, seen_at FROM hosts ORDER BY seen_at DESC, id ASC")
        .toArray();
      const items = rows.map((row) => {
        const seenMs = Date.parse(row.seen_at);
        const stale = Number.isFinite(seenMs) ? nowMs - seenMs > STALE_MS : true;
        return `{"id":${JSON.stringify(row.id)},"name":${JSON.stringify(row.name)},"seenAt":${JSON.stringify(row.seen_at)},"stale":${stale},"state":${row.state}}`;
      });
      return new Response(`{"now":${JSON.stringify(nowIso)},"hosts":[${items.join(",")}]}`, {
        status: 200,
        headers: { "content-type": "application/json; charset=utf-8" },
      });
    }

    if (matched.route === "host_state") {
      const hostId = matched.rawId;
      const limited = await readLimitedBody(request, MAX_BODY_BYTES);
      if (limited.tooLarge) {
        return jsonError(413, "too_large", "Request body exceeds the 262144-byte limit.");
      }

      let body;
      try {
        body = JSON.parse(utf8Decoder.decode(limited.bytes));
      } catch {
        return jsonError(400, "bad_request", "Malformed JSON request body.");
      }

      if (
        !isPlainObject(body) ||
        body.id !== hostId ||
        typeof body.name !== "string" ||
        body.name.length === 0 ||
        !Number.isSafeInteger(body.seq) ||
        body.seq < 0 ||
        typeof body.sentAt !== "string" ||
        !RFC3339_RE.test(body.sentAt) ||
        !Number.isFinite(Date.parse(body.sentAt)) ||
        !isPlainObject(body.state)
      ) {
        return jsonError(400, "bad_request", "Missing or invalid state envelope fields.");
      }

      this.#sql.exec(
        `INSERT INTO hosts (id, name, seq, state, seen_at)
         VALUES (?, ?, ?, ?, ?)
         ON CONFLICT(id) DO UPDATE SET
           name = excluded.name,
           seq = excluded.seq,
           state = excluded.state,
           seen_at = excluded.seen_at`,
        hostId,
        body.name,
        body.seq,
        JSON.stringify(body.state),
        nowIso
      );
      return new Response(null, { status: 204 });
    }

    return jsonError(404, "not_found", "Unknown route.");
  }
}
