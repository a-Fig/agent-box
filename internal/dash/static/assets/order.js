// The fleet's tier list (#539): hosts grouped in the order box tries them, which the owner changes
// by dragging a host, or with its arrows (a keyboard, a touch screen). Connections draws it in box
// app and on the fleet controller's own page; each saves the whole list its own way.
//
// A host is dropped into a tier, or between two tiers to get one of its own. The arrows take the
// same steps one at a time: a host that shares its tier leaves it, and one alone joins the next.

import { h, icon } from "./dom.js";

export { tiersOf, numbers, step, place, orderList, orderBusy, orderSaver };

// tiersOf groups items ({ id, priority }) by priority, highest first; a tier is its hosts' IDs.
function tiersOf(items) {
  const by = new Map();
  for (const { id, priority } of items) {
    if (!by.has(priority)) by.set(priority, new Set());
    by.get(priority).add(id);
  }
  return [...by].sort((a, b) => b[0] - a[0]).map(([, ids]) => [...ids]);
}

// The numbers the controller keeps. A host the order doesn't name has its own: 0 for a PC, -1 for
// an overflow host, -2 for a cloud one. So the first tier with a cloud host is -1, and no PC left
// out waits behind a paid host; with none, the last tier is 1.
function numbers(tiers, cloud) {
  const paid = tiers.findIndex((ids) => ids.some((id) => cloud.has(id)));
  const top = paid < 0 ? tiers.length : paid - 1;
  return Object.fromEntries(tiers.flatMap((ids, i) => ids.map((id) => [id, top - i])));
}

// place puts id in a slot: { tier: i } joins tier i, { gap: i } makes a tier before tier i.
function place(tiers, id, slot) {
  const out = [];
  for (let i = 0; i <= tiers.length; i++) {
    if (slot.gap === i) out.push([id]);
    if (i === tiers.length) break;
    const ids = tiers[i].filter((x) => x !== id);
    if (slot.tier === i) ids.push(id);
    if (ids.length) out.push(ids);
  }
  return out;
}

// step is the slot one up (-1) or down (1) from where id is, or null at the end. A host in no tier
// yet goes last.
function step(tiers, id, dir) {
  const at = tiers.findIndex((ids) => ids.includes(id));
  if (at < 0) return { gap: tiers.length };
  if (tiers[at].length > 1) return { gap: dir < 0 ? at : at + 1 };
  const to = at + dir;
  return to >= 0 && to < tiers.length ? { tier: to } : null;
}

function same(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const x = a[i], y = b[i];
    if (x.length !== y.length) return false;
    if (x.length === 1) {
      if (x[0] !== y[0]) return false;
    } else {
      const xs = [...x].sort(), ys = [...y].sort();
      for (let j = 0; j < xs.length; j++) if (xs[j] !== ys[j]) return false;
    }
  }
  return true;
}

let dragged = null; // the host being dragged
let grip = null; // what it is dragged by, whose dragend doesn't come if the page has gone
const orderBusy = () => dragged != null && grip.isConnected; // a redraw now would drop it

// orderSaver saves one list at a time and shows each at once, so a second arrow press needn't wait
// for the first's answer: what is saved next is the newest list. A failure shows the last list the
// controller took.
function orderSaver({ current, show, send, failed }) {
  let next = null;
  let running = false;
  return async (hosts) => {
    const was = running ? null : current();
    next = hosts;
    show({ ...current(), hosts });
    if (running) return;
    running = true;
    let kept = was;
    try {
      while (next) {
        const now = next;
        next = null;
        kept = await send(now);
      }
      show(kept);
    } catch (e) {
      next = null;
      show(kept);
      failed("The order wasn't saved: " + String(e?.message || e));
    } finally {
      running = false;
    }
  };
}

// orderList draws the tiers. render(id, handle, arrows) is a host's row, with handle before its
// name and arrows among its controls (both null when the list can't be changed here). save(tiers)
// is called with a list that differs, and is null when it can't be changed.
function orderList({ tiers, render, save, loose = [] }) {
  const go = (id, slot) => {
    const next = slot && place(tiers, id, slot);
    if (next && !same(next, tiers)) save(next);
  };
  const el = h("div", { class: "tiers" });
  const drop = (slot, node) => {
    if (!save) return node;
    node.addEventListener("dragover", (e) => {
      if (dragged == null) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
      node.classList.add("drop-here");
    });
    node.addEventListener("dragleave", (e) => node.contains(e.relatedTarget) || node.classList.remove("drop-here"));
    node.addEventListener("drop", (e) => {
      if (dragged == null) return;
      e.preventDefault();
      const id = dragged;
      dragged = null;
      go(id, slot);
    });
    return node;
  };
  const host = (id, name = id) => {
    if (!save) return render(id, null, null);
    const placed = tiers.some((ids) => ids.includes(id));
    const handle = h(
      "span",
      {
        class: "tier-grip",
        draggable: "true",
        title: "Drag to another tier",
        "aria-hidden": "true",
        ondragstart: (e) => {
          dragged = id;
          grip = e.currentTarget;
          e.dataTransfer.effectAllowed = "move";
          e.dataTransfer.setData("text/plain", name);
          e.dataTransfer.setDragImage(e.currentTarget.closest(".row"), 16, 16);
          // Not at once: Chromium ends a drag whose start moves the page under it.
          setTimeout(() => el.classList.add("dragging"));
        },
        ondragend: () => {
          if (dragged === id) dragged = null;
          el.classList.remove("dragging");
          el.querySelectorAll(".drop-here").forEach((x) => x.classList.remove("drop-here"));
        },
      },
      icon("grip"),
    );
    const arrow = (dir) => {
      const slot = step(tiers, id, dir);
      const what = !placed ? "Put in the order, last" : !slot ? (dir < 0 ? "Already first" : "Already last") : slot.gap != null ? "Give it a tier of its own, " + (dir < 0 ? "earlier" : "later") : "Join tier " + (slot.tier + 1);
      return h("button", { class: "icon-btn tier-move", type: "button", "aria-disabled": slot ? null : "true", title: what, "aria-label": name + ": " + what, "data-key": "tier-" + (dir < 0 ? "up-" : "down-") + id, onclick: () => go(id, slot) }, icon(dir < 0 ? "up" : "down"));
    };
    return render(id, handle, h("span", { class: "tier-moves" }, placed ? [arrow(-1), arrow(1)] : arrow(-1)));
  };
  const gap = (i) => (save ? drop({ gap: i }, h("div", { class: "tier-gap", "data-gap": String(i) }, h("span", null, "New tier"))) : null);
  tiers.forEach((ids, i) => {
    el.append(
      ...[
        gap(i),
        drop({ tier: i }, h("div", { class: "tier", role: "group", "aria-label": "Tier " + (i + 1), "data-tier": String(i + 1) }, h("div", { class: "tier-rank" }, h("span", { class: "tier-number" }, String(i + 1))), h("div", { class: "group tier-hosts" }, ids.map((id) => host(id))))),
      ].filter(Boolean),
    );
  });
  const last = gap(tiers.length);
  if (last) el.append(last);
  if (loose.length) el.append(h("div", { class: "tier tier-loose", role: "group", "aria-label": "Not placed" }, h("div", { class: "tier-rank" }, h("span", { class: "tier-number" }, "–")), h("div", { class: "group tier-hosts" }, loose.map((id) => host(id)))));
  return el;
}
