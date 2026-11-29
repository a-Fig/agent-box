// The Settings page, laid out as Murmur's: sections, and a row per setting with a line under it
// saying what it does. It holds only what the owner can change here (#290): each host's name and
// mode, kept on the host so every device sees them, then what this browser remembers (#325). What a
// host reports about itself (its builds, sizes, caps, expiry and GPU) is on its page (host.js).

import { h, icon } from "./dom.js";
import { S, post, changed, toast, trayAlive } from "./store.js";
import { hint } from "./tip.js";
import { section, modeLabel, modeSwitch, modeNote, tailsOpen, setTails } from "./views.js";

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

// Each host's group, by host ID: its elements, and draft (what was typed and not saved, or null when
// the field follows the host's name), saving and err. A redraw changes what is around the name
// field and never takes the field off the page: moving it, even the same element, would break off
// an IME's composition and drop the undo history. The host's page has a rename of its own (host.js),
// through the same request.
const MAX_NAME = 40; // dash.MaxMachineName
const hosts = new Map();

function makeHost(id) {
  const n = { draft: null, saving: false, err: "" };
  n.input = h("input", {
    type: "text",
    maxlength: MAX_NAME,
    placeholder: "Name from the host's setup",
    "data-key": "set-name-" + id,
    spellcheck: "false",
    autocomplete: "off",
    oninput: () => (n.draft = n.input.value),
    onkeydown: (e) => {
      if (e.key !== "Escape" || e.isComposing || n.saving) return;
      n.draft = null;
      n.err = "";
      changed();
    },
  });
  n.save = h("button", { class: "btn btn-sm btn-outline", type: "submit", "data-key": "set-name-save-" + id }, "Save");
  n.feedback = h("div");
  n.head = h("div");
  n.mode = h("div");
  const form = h("form", { class: "settings-name", onsubmit: (e) => (e.preventDefault(), saveName(id, n)) }, h("label", { class: "field" }, n.input), n.save);
  const name = row("Name", "Only a label: agents keep using the host's ID, " + id + ". Leave it empty for the name from the host's setup.", form, n.feedback);
  n.el = h("section", { class: "section" }, n.head, group([name, n.mode]));
  return n;
}

function swap(n, key, el) {
  n[key].replaceWith(el);
  n[key] = el;
}

function updateHost(m, n) {
  // The name asked for arrived, though its reply may have been lost.
  if (n.err && n.draft?.trim() === m.name) n.err = "";
  if (n.draft === m.name) n.draft = null;
  if (n.draft == null && n.input.value !== m.name) n.input.value = m.name;
  // Read-only while saving, not disabled, which would take the focus away.
  n.input.readOnly = n.saving;
  n.input.setAttribute("aria-label", "Name of " + m.name);
  n.save.textContent = n.saving ? "Saving…" : "Save";
  n.save.setAttribute("aria-disabled", String(n.saving));
  if (n.feedback.textContent !== n.err) n.feedback.replaceChildren(...(n.err ? [h("p", { class: "row-error settings-error", role: "alert" }, n.err)] : []));
  const link = h("a", { class: "settings-link", href: "#fleet/" + encodeURIComponent(m.id), "data-key": "set-host-" + m.id }, "Builds and limits", icon("chevron"));
  const off = m.reachable ? null : h("span", { class: "badge badge-warn" }, "Not answering");
  swap(n, "head", section(m.name, h("span", { class: "settings-aside" }, off, link)).firstChild);
  // The note says what the mode does now or, while a change is pending, which mode was asked for;
  // the switch then marks only that one, so the badge says the mode in force.
  const now = m.modeRequested ? h("span", { class: "badge" }, "now " + modeLabel(m.mode)) : null;
  swap(n, "mode", row(["Mode", now], trayAlive(m) || m.modeRequested ? null : "Nothing is enforcing modes on this host, so a change waits.", modeSwitch(m), modeNote(m)));
}

async function saveName(id, n) {
  const m = S.machines.get(id);
  if (n.saving || !m) return;
  const name = n.input.value.trim();
  n.err = "";
  // Another device may have renamed the host meanwhile: what was typed is compared with the name as
  // it is now, and an untouched field, which may not show that name yet, sends nothing.
  if (n.draft != null && name !== m.name) {
    n.saving = true;
    changed();
    try {
      S.machines.set(id, await post("/api/machine/name", { name }));
    } catch (e) {
      // A reply can be lost after the host took the name, which the stream then brings.
      if (S.machines.get(id)?.name !== name) n.err = e.message || "Couldn't rename the host.";
      // Settings was left while it saved, so the row can't say it.
      if (n.err && hosts.get(id) !== n) toast(n.err, true);
    }
    n.saving = false;
  }
  if (!n.err) n.draft = null;
  changed();
}

function browserSection() {
  return section(
    "This browser",
    null,
    group([
      row("Theme", "Dim is the default.", themeSwitch()),
      row("Running job logs", "How much of each running job's log Overview and a host's page show. More and Less on a log change this too.", choice("Running job logs", "tails", TAILS, tailsOpen ? "open" : "folded", (v) => setTails(v === "open"))),
    ]),
  );
}

const settings = {
  mount(el) {
    this.browser = browserSection();
    el.replaceChildren(h("div", { class: "page" }, h("div", { class: "page-head" }, h("p", null, "A host's settings are the same on every device. The rest are saved in this browser only.")), this.browser));
    this.update();
  },
  leave() {
    hosts.clear();
  },
  update() {
    for (const [id, n] of hosts) {
      if (S.machines.has(id)) continue;
      n.el.remove();
      hosts.delete(id);
    }
    swap(this, "browser", browserSection());
    for (const m of S.machines.values()) {
      if (!hosts.has(m.id)) {
        hosts.set(m.id, makeHost(m.id));
        this.browser.before(hosts.get(m.id).el);
      }
      updateHost(m, hosts.get(m.id));
    }
  },
};
