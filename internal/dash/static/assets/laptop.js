// This laptop's box, as box app's window answers for it: window.boxConnections(op, arg) runs
// connectionsCall (cmd/box/connections.go). The hosts in this laptop's hosts.json are read from its
// files at once, and each is then asked how it is on its own, so a slow one (Modal starts a
// container for the first question after a quiet spell) holds up no other. The sidebar and the
// Connections page share the answers.

import { S, changed } from "./store.js";

export { inApp, call, configured, probe, forget, askCloud, ours };

const inApp = () => typeof window.boxConnections === "function";

async function call(op, arg) {
  return window.boxConnections(op, JSON.stringify(arg || {}));
}

// The cloud hosts in hosts.json by name: { name, kind }, and state and line once the host has
// answered. boxd keeps what box reports of a cloud host only until it restarts, so the sidebar
// shows these where boxd has no report.
let cloud = new Map();
const ours = () => cloud;

// The connections as this laptop's files have them. It throws with a box from before op hosts.
async function configured() {
  const got = await call("hosts");
  const next = new Map();
  for (const c of got.connections) if (c.id && c.kind !== "pc") next.set(c.name, cloud.get(c.name) || { name: c.name, kind: c.kind });
  cloud = next;
  changed();
  return got;
}

const probing = new Map(); // host name → the probe on its way, which a second asker shares

function probe(name) {
  let p = probing.get(name);
  if (p) return p;
  p = call("probe", { name })
    .catch((e) => ({ name, state: "down", line: "Not answering: " + String(e?.message || e) }))
    .then((c) => {
      if (probing.get(name) !== p) return c; // forgotten: a later one says how the host is now
      probing.delete(name);
      const h = cloud.get(name);
      if (h) cloud.set(name, { ...h, state: c.state, line: c.line });
      changed();
      return c;
    });
  probing.set(name, p);
  return p;
}

// A probe that began before a host was changed says how it was.
const forget = () => probing.clear();

// Each time the page gets its whole state (it opens, or the PC comes back): ask the cloud hosts boxd
// has no report of, and all of them the first time. box reports each answer to boxd, whose event
// then updates the page. The controller's page gets its state every few seconds, and box's reports
// don't reach it, so it asks once.
let gen = null;
async function askCloud() {
  if (!inApp() || gen === S.gen) return;
  const first = gen === null;
  if (S.cloud && !first) return;
  gen = S.gen;
  try {
    await configured();
  } catch {
    return; // a box from before op hosts: the sidebar has what boxd knows
  }
  for (const name of cloud.keys()) if (first || !S.cloudHosts.has(name)) probe(name);
}
