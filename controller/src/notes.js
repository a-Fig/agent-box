// Host notes (#478): the same rules as internal/controller/notes.go, which boxd's manager
// applies. Both are tested against docs/protocol/controller-v1/notes-scenario.json.

export const MAX_NOTES_BYTES = 16384; // prose, spec keys and values, log entries and every by
export const MAX_NOTES_REQUEST_BYTES = 32768;
export const MAX_NOTE_LOG = 50;
export const MAX_NOTE_ENTRY = 500; // characters
export const MAX_NOTE_SPECS = 32;
export const MAX_NOTE_SPEC_VALUE = 200; // characters
export const MAX_NOTE_BY = 100; // characters
export const NOTES_HISTORY = 20;

const SPEC_KEY_RE = /^[a-z0-9-]{1,32}$/;
const encoder = new TextEncoder();

const chars = (s) => [...s].length;
const bytes = (s) => encoder.encode(s).byteLength;

function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function isText(value) {
  return typeof value === "string" && value.isWellFormed();
}

class NoteError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

const bad = (message) => new NoteError(400, "bad_request", message);

function checkBy(by) {
  if (!isText(by) || by === "" || chars(by) > MAX_NOTE_BY) {
    throw bad(`by must name who made the change, in at most ${MAX_NOTE_BY} characters.`);
  }
}

function checkSpecs(specs, allowEmpty) {
  if (specs === undefined || specs === null) return {};
  if (!isPlainObject(specs)) throw bad("specs must be an object of names to values.");
  const out = {};
  for (let [k, v] of Object.entries(specs)) {
    if (v === null) v = ""; // as Go decodes it
    if (!SPEC_KEY_RE.test(k)) throw bad("A spec's name must match ^[a-z0-9-]{1,32}$.");
    if (!isText(v) || (v === "" && !allowEmpty) || chars(v) > MAX_NOTE_SPEC_VALUE) {
      throw bad(`A spec's value must be 1 to ${MAX_NOTE_SPEC_VALUE} characters.`);
    }
    out[k] = v;
  }
  return out;
}

function notesBytes(n) {
  let total = 0;
  if (n.prose) total += bytes(n.prose.text) + bytes(n.prose.by);
  for (const [k, s] of Object.entries(n.specs ?? {})) total += bytes(k) + bytes(s.value) + bytes(s.by);
  for (const e of n.log ?? []) total += bytes(e.text) + bytes(e.by);
  return total;
}

/**
 * A host's notes as GET answers them: id, rev, then prose, specs (by name) and log when set.
 * @param {{ id: string, rev: number, prose?: object, specs?: Record<string, object>, log?: object[] }} n
 */
export function notesJSON(n) {
  const out = { id: n.id, rev: n.rev };
  if (n.prose) out.prose = n.prose;
  const keys = Object.keys(n.specs ?? {}).sort();
  if (keys.length) out.specs = Object.fromEntries(keys.map((k) => [k, n.specs[k]]));
  if (n.log && n.log.length) out.log = n.log;
  return out;
}

/** keep is how many of the newest log entries must stay: an append's own entry gets 413, not a 200 that dropped it. */
function finish(n, keep = 0) {
  const specs = n.specs ?? {};
  if (Object.keys(specs).length > MAX_NOTE_SPECS) throw bad(`A host has at most ${MAX_NOTE_SPECS} specs.`);
  let log = n.log ?? [];
  if (log.length > MAX_NOTE_LOG) log = log.slice(log.length - MAX_NOTE_LOG);
  const next = { ...n, specs, log };
  // The log gives way to the cap, oldest first, so it can't fill the notes and lock out the
  // owner's prose and newer observations.
  while (next.log.length > keep && notesBytes(next) > MAX_NOTES_BYTES) next.log = next.log.slice(1);
  if (notesBytes(next) > MAX_NOTES_BYTES) {
    throw new NoteError(413, "too_large", `A host's notes are at most ${MAX_NOTES_BYTES} bytes.`);
  }
  next.rev = n.rev + 1;
  return notesJSON(next);
}

/**
 * PUT /v1/hosts/{id}/notes: cur with the body's prose and specs. A field that changed is
 * recorded as by the body's by at nowIso; one that didn't keeps who set it.
 */
export function applyPut(cur, body, nowIso) {
  if (!isPlainObject(body)) throw bad("Malformed JSON body.");
  checkBy(body.by);
  const prose = body.prose ?? "";
  if (!isText(prose)) throw bad("The prose must be a string.");
  const specs = checkSpecs(body.specs, false);
  if (!Number.isSafeInteger(body.rev ?? 0)) throw bad("rev must be a revision number.");
  if ((body.rev ?? 0) !== cur.rev) {
    throw new NoteError(409, "conflict", `The notes are at revision ${cur.rev}, not ${body.rev ?? 0}: read them again.`);
  }
  const next = { id: cur.id, rev: cur.rev, log: cur.log };
  if (prose !== "") {
    next.prose = cur.prose && cur.prose.text === prose ? cur.prose : { text: prose, by: body.by, at: nowIso };
  }
  next.specs = {};
  for (const [k, v] of Object.entries(specs)) {
    const old = cur.specs?.[k];
    next.specs[k] = old && old.value === v ? old : { value: v, by: body.by, at: nowIso };
  }
  return finish(next);
}

/** POST /v1/hosts/{id}/notes/log: cur with the body's entry logged and its specs set. */
export function applyAppend(cur, body, nowIso) {
  if (!isPlainObject(body)) throw bad("Malformed JSON body.");
  checkBy(body.by);
  const text = body.text ?? "";
  const specs = checkSpecs(body.specs, true);
  if (text === "" && Object.keys(specs).length === 0) throw bad("An observation needs text, specs, or both.");
  if (!isText(text) || chars(text) > MAX_NOTE_ENTRY) throw bad(`An observation is at most ${MAX_NOTE_ENTRY} characters.`);
  const next = { id: cur.id, rev: cur.rev, prose: cur.prose, specs: { ...(cur.specs ?? {}) }, log: [...(cur.log ?? [])] };
  for (const [k, v] of Object.entries(specs)) {
    if (v === "") delete next.specs[k];
    else if (next.specs[k]?.value !== v) next.specs[k] = { value: v, by: body.by, at: nowIso };
  }
  if (text !== "") next.log.push({ text, by: body.by, at: nowIso });
  return finish(next, text !== "" ? 1 : 0);
}

export { NoteError };
