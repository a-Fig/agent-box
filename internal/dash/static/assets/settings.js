// The Settings page, laid out as Murmur's: a row per setting with a line under it saying what it
// does, saved at once. It holds only what can be changed here (#290): each host's Updates, saved on
// the host (#329, updates.js), how long it keeps its history (#337, keep.js), and what this browser remembers (#325). A host's name, mode and what
// it reports are on its page (host.js).

import { h } from "./dom.js";
import { S, changed } from "./store.js";
import { hint } from "./tip.js";
import { section, tailsOpen, setTails } from "./views.js";
import { updatesRow, laptopRow, laptopReset, updatesSig } from "./updates.js";
import { keepRow, keepSig } from "./keep.js";

export { settings, themeSwitch, row, group };

// A choice as a segmented radio group; each option is [value, label, hint].
function choice(label, key, options, current, set) {
  return h(
    "div",
    { class: "segmented", role: "radiogroup", "aria-label": label },
    options.map(([id, text, tip], i) =>
      h(
        "button",
        hint(tip, {
          role: "radio",
          "aria-checked": current === id ? "true" : "false",
          tabindex: current === id ? 0 : -1,
          "data-key": key + "-" + id,
          onclick: () => set(id),
          onkeydown: (e) => {
            // One Tab stop; the arrow keys move the choice (WCAG 4.1.2).
            const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
            if (!step) return;
            e.preventDefault();
            const next = options[(i + step + options.length) % options.length][0];
            set(next);
            document.querySelector(`[data-key="${key}-${next}"]`)?.focus();
          },
        }),
        text,
      ),
    ),
  );
}

// The theme, as Murmur's: Dim by default, Dark and Light as options. theme.js applied the saved
// one before the page painted.
const THEMES = [
  ["dark", "Dark", "A black page."],
  ["dim", "Dim", "A soft dark-grey page, lighter than Dark."],
  ["light", "Light", "A white page with dark text."],
];
const THEME_KEY = "agent-box:theme";
function theme() {
  return document.documentElement.dataset.theme || "dim";
}
function setTheme(t) {
  document.documentElement.dataset.theme = t;
  try {
    localStorage.setItem(THEME_KEY, t);
  } catch {}
  changed();
}

function themeSwitch() {
  return choice("Theme", "theme", THEMES, theme(), setTheme);
}

const TAILS = [
  ["folded", "Folded", "Show each log's last three lines."],
  ["open", "Open", "Show each log's last twelve lines."],
];

// A row: its title, one line saying what it is, and its value or control on the right.
function row(title, description, control, feedback) {
  return h(
    "div",
    { class: "row" },
    h("div", { class: "row-grid" }, h("div", null, h("div", { class: "row-title" }, title), description && h("p", { class: "row-description" }, description), feedback), control && h("div", { class: "row-control" }, control)),
  );
}

const group = (rows) => h("div", { class: "group" }, rows);

let settingsSig = "";

const settings = {
  mount(el) {
    settingsSig = "";
    laptopReset();
    this.update(el);
  },
  leave() {
    settingsSig = "";
  },
  update(el) {
    const ms = [...S.machines.values()];
    const sig = JSON.stringify([
      theme(),
      tailsOpen,
      S.cloud,
      updatesSig(),
      keepSig(),
      ms.map((m) => [m.id, m.name, m.stale, m.historyDays, m.updates, m.boxd, m.tray]),
    ]);
    if (el.firstElementChild && sig === settingsSig) return false;
    settingsSig = sig;
    // One row per host, under its name.
    const updates = ms.map((m) => updatesRow(m, row, m.name)).concat(laptopRow(row)).filter(Boolean);
    const keeps = ms.map((m) => keepRow(m, row, m.name)).filter(Boolean);
    el.replaceChildren(
      h(
        "div",
        { class: "page" },
        h("div", { class: "page-head" }, h("p", null, "Changes save as you make them. Updates and History are saved on the host, for every device; the rest in this browser only. A host's name and mode are on its page under Fleet.")),
        updates.length ? section("Updates", null, group(updates)) : null,
        keeps.length ? section("History", null, group(keeps)) : null,
        section(
          "This browser",
          null,
          group([
            row("Theme", "Dim is the default.", themeSwitch()),
            row("Running job logs", "How much of each running job's log Overview and a host's page show. More and Less on a log change this too.", choice("Running job logs", "tails", TAILS, tailsOpen ? "open" : "folded", (v) => setTails(v === "open"))),
          ]),
        ),
      ),
    );
  },
};
