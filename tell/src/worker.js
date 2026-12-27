export const MAX_BODY_BYTES = 32768;
export const MAX_TEXT = 8000; // box cuts a note to this many bytes before it sends it

function json(status, payload) {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { "content-type": "application/json; charset=utf-8", "cache-control": "no-store", "x-content-type-options": "nosniff" },
  });
}

const isObject = (v) => v !== null && typeof v === "object" && !Array.isArray(v);

// The body's text, or null once it passes MAX_BODY_BYTES, whatever Content-Length says.
async function readBody(request) {
  if (Number(request.headers.get("content-length")) > MAX_BODY_BYTES) return null;
  if (!request.body) return "";
  const decoder = new TextDecoder();
  let size = 0;
  let text = "";
  for await (const chunk of request.body) {
    size += chunk.byteLength;
    if (size > MAX_BODY_BYTES) return null;
    text += decoder.decode(chunk, { stream: true });
  }
  return text + decoder.decode();
}

// A short plain word, or undefined, which JSON leaves out.
const word = (v) => (typeof v === "string" && /^[\w.+-]{1,40}$/.test(v) ? v : undefined);

// What is kept of a sent note: these fields and no others, so a box that sent more by mistake
// would still have it dropped here. Null when there is no text.
export function cleanNote(body) {
  if (!isObject(body) || typeof body.text !== "string") return null;
  const text = body.text.trim().slice(0, MAX_TEXT);
  if (!text) return null;
  const note = { text, version: word(body.version), os: word(body.os) };
  if (isObject(body.lastJob)) {
    const { host, size, state, exit } = body.lastJob;
    note.lastJob = { host: word(host), size: word(size), state: word(state), exit: Number.isSafeInteger(exit) ? exit : undefined };
  }
  return note;
}

// Compares hashes, so neither the time taken nor the length says anything about the secret.
async function sameSecret(given, secret) {
  const hash = async (s) => new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(s)));
  const [a, b] = await Promise.all([hash(given), hash(secret)]);
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}

async function mayRead(request, env) {
  const given = /^Bearer (.+)$/.exec(request.headers.get("authorization") ?? "")?.[1];
  return Boolean(given && env.READ_TOKEN) && (await sameSecret(given, env.READ_TOKEN));
}

// A note's number in a query, or null.
function id(value) {
  return /^\d{1,15}$/.test(value ?? "") ? Number(value) : null;
}

export function makeWorker() {
  return {
    async fetch(request, env) {
      const url = new URL(request.url);
      if (url.pathname !== "/v1/notes") return json(404, { error: "not_found" });
      const inbox = () => env.INBOX.get(env.INBOX.idFromName("inbox"));

      if (request.method === "POST") {
        // The address is only this counter's key. It is never stored with a note.
        const { success } = await env.PER_SENDER.limit({ key: request.headers.get("cf-connecting-ip") ?? "" });
        if (!success) return json(429, { error: "busy" });
        const text = await readBody(request);
        if (text === null) return json(413, { error: "too_large" });
        let body;
        try {
          body = JSON.parse(text);
        } catch {
          return json(400, { error: "bad_note" });
        }
        const note = cleanNote(body);
        if (!note) return json(400, { error: "bad_note" });
        const kept = await inbox().add(note);
        if (kept !== "ok") return json(kept === "full" ? 503 : 429, { error: kept });
        return json(202, { ok: true });
      }

      if (request.method !== "GET" && request.method !== "DELETE") return json(405, { error: "method_not_allowed" });
      if (!(await mayRead(request, env))) return json(401, { error: "unauthorized" });
      if (request.method === "GET") {
        const after = id(url.searchParams.get("after") ?? "0");
        if (after === null) return json(400, { error: "bad_after" });
        return json(200, { notes: await inbox().list(after) });
      }
      const through = id(url.searchParams.get("through"));
      if (through === null) return json(400, { error: "bad_through" });
      await inbox().deleteThrough(through);
      return json(200, { ok: true });
    },
  };
}
