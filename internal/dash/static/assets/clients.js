// The computers whose agents may use this host, on its page (#757): those Incus trusts for the
// boxes' project, and taking one out. A new one asks with box setup, and the banner above the page
// answers it (views.js askBanner). boxd reads its own Incus, so Cloudflare's page has none of this.

import { h, icon } from "./dom.js";
import { S, api, post, changed, toast } from "./store.js";
import { section, confirmDialog } from "./views.js";

export { clientsSection, clientsLeave };

let seen = null; // { loading, err, list }
let asks = 0; // the requests on the page when it was read: once one is answered, it is read again

async function load() {
  seen = { ...seen, loading: true, err: "" };
  asks = S.asks.length;
  try {
    seen = { list: await api("/api/clients") };
  } catch (e) {
    seen = { list: seen?.list, err: e.message || "Couldn't read them." };
  }
  changed();
}

function clientsLeave() {
  seen = null;
}

// An approved computer is trusted a few seconds later, once its box setup has used its token.
let again = 0;
function reread() {
  clearTimeout(again);
  again = setTimeout(() => seen && load(), 6000);
}

async function remove(c) {
  try {
    seen = { list: await post("/api/clients/" + c.fingerprint + "/remove") };
  } catch (e) {
    toast(e.message || "That didn't work.", true);
  }
  changed();
}

function clientsSection(m) {
  if (S.cloud) return null;
  if (!seen) load(), reread(); // twice: one approved a moment ago isn't trusted yet
  else if (S.asks.length !== asks) (asks = S.asks.length), reread();
  const { list, err } = seen;
  const rows = (list || []).map((c) => {
    const who = c.name || "the computer with certificate " + c.fingerprint.slice(0, 12);
    return h(
      "div",
      { class: "row" },
      h(
        "div",
        { class: "row-grid" },
        h("div", null, h("span", { class: "row-title" }, c.name || "Added with a pasted line"), h("p", { class: "row-description" }, "Certificate ", h("code", null, c.fingerprint.slice(0, 12)))),
        h(
          "div",
          { class: "row-control" },
          h(
            "button",
            {
              class: "btn btn-sm btn-outline",
              type: "button",
              "data-key": "client-" + c.fingerprint,
              "aria-label": "Remove " + (c.name || "certificate " + c.fingerprint.slice(0, 12)),
              onclick: () =>
                confirmDialog({
                  title: "Remove " + who + "?",
                  body: "Its coding agents can't use " + m.name + " after this. A job of theirs that is running goes on. To let it in again, run there: incus remote remove " + m.id + ", then box setup send --connect " + m.id + ".",
                  action: "Remove",
                  run: () => remove(c),
                }),
            },
            "Remove",
          ),
        ),
      ),
    );
  });
  let body = rows;
  if (err && !list) body = h("div", { class: "row notes-error" }, h("p", { class: "row-error", role: "alert" }, err), h("button", { class: "btn btn-sm btn-outline", type: "button", onclick: () => (load(), changed()) }, icon("retry"), "Try again"));
  else if (!list) body = h("p", { class: "row-empty" }, "Reading them…");
  else if (!rows.length) body = h("p", { class: "row-empty" }, "None yet. Run box setup on a computer whose coding agents should use " + m.name + ".");
  return section("Computers that may use it", rows.length ? String(rows.length) : null, h("div", { class: "group" }, body));
}
