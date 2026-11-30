// A host's row in Settings' History group (#337): how long its boxd keeps jobs and samples. boxd
// saves it in the project (user.agent-box.history-days). A shorter time deletes what is older, so
// it asks first.

import { h } from "./dom.js";
import { S, post, changed } from "./store.js";
import { hint } from "./tip.js";
import { confirmDialog } from "./views.js";

export { keepRow };

const DAYS = [30, 90, 180, 365]; // dash.HistoryDays

const busy = new Set(); // host IDs with a change on its way
const errs = new Map(); // host ID → what the last change said went wrong

async function send(m, days) {
  if (busy.has(m.id)) return;
  busy.add(m.id);
  errs.delete(m.id);
  changed();
  try {
    const got = await post("/api/machine/history", { days });
    if (got?.id) S.machines.set(got.id, got);
  } catch (e) {
    errs.set(m.id, e.message || "That didn't work.");
  } finally {
    busy.delete(m.id);
    changed();
  }
}

function pick(m, days) {
  const now = m.historyDays;
  if (days === now) return;
  if (days > now) return send(m, days);
  confirmDialog({
    title: "Delete history older than " + days + " days?",
    body: "Jobs and usage from before then are deleted from " + m.name + " within seconds, and can't be brought back. From now on it keeps " + days + " days.",
    action: "Delete older history",
    // A change from another device would make this one delete more or less than it says.
    valid: () => S.machines.get(m.id)?.historyDays === now,
    goneText: "How long the history is kept changed while the dialog was open.",
    run: () => send(m, days),
  });
}

// The host's row, built with settings.js's row() under title: null from a boxd from before #337.
function keepRow(m, row, title) {
  if (!m.historyDays) return null;
  const err = errs.get(m.id);
  return row(
    title,
    "How long jobs and usage are kept on this host. Job log tails still go after 30 days.",
    h(
      "div",
      { class: "segmented", role: "group", "aria-label": "Days of history kept on " + m.name },
      DAYS.map((d) =>
        h(
          "button",
          hint(d < m.historyDays ? "Deletes everything older than " + d + " days, after you confirm." : "Keeps " + d + " days of history.", { "aria-pressed": d === m.historyDays ? "true" : "false", "data-key": "keep-" + m.id + "-" + d, disabled: busy.has(m.id), onclick: () => pick(m, d) }),
          d + " days",
        ),
      ),
    ),
    err ? h("p", { class: "row-error settings-error", role: "alert" }, err) : null,
  );
}
