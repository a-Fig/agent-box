// An overflow host (docs/overflow.md): someone's own computer that sleeps until a run needs it. Its
// boxd is off while it does, so the page knows it from box, which asks its waker each time it looks
// for a host and reports the answer (dash.OverflowHost, #910). Once the host's own boxd reports to
// this page, that is newer and has everything, so its ordinary row and page take over.

import { h, icon, bytes, timeEl } from "./dom.js";
import { S } from "./store.js";
import { section, empty } from "./views.js";
import { row, group } from "./settings.js";
import { queueWaitSection } from "./cloud.js";

export { overflowHosts, overflowOf, overflowState, overflowLink, overflowNow, overflowPage };

const KEY = "overflow/";

const machineIDs = () => new Set([...S.machines.values()].map((m) => m.controllerId || m.id));

// The ones with no row of their own as a machine.
function overflowHosts() {
  const known = machineIDs();
  return [...S.overflow.values()].filter((o) => !known.has(o.id));
}

// What box last heard of a machine the controller hasn't lately: an overflow host that is asleep.
function overflowOf(m) {
  const o = m.stale && S.overflow.get(m.controllerId || m.id);
  return o && o.asleep && Date.parse(o.reportedAt) > Date.parse(m.seenAt) ? o : null;
}

const overflowLink = (o) => "#fleet/" + KEY + encodeURIComponent(o.id);

// Its state in a few words, and why.
function overflowState(o) {
  if (!o.asleep) return { label: "Awake", line: timeEl("ago", o.reportedAt, "Awake "), dot: "dot-on", why: "It was awake when box last asked it. It goes back to sleep a few minutes after its last job." };
  if (o.failed) return { label: "Asleep", line: "Asleep · didn't start", dot: "dot-warn", why: "Its last start failed: " + o.failed + ". box leaves it alone for 10 minutes after that." };
  if (o.noRoom) return { label: "Asleep", line: "Asleep · no room", dot: "dot-off", why: "No job goes there now: " + o.noRoom + "." };
  if (o.size) return { label: "Asleep", line: "Asleep · room for a " + o.size, dot: "dot-off", why: "A job that needs a " + o.size + " box or smaller can wake it." };
  return { label: "Asleep", line: "Asleep", dot: "dot-off", why: "A job that fits in what it has free can wake it." };
}

const value = (v) => h("span", { class: "num settings-value" }, v);

// What its waker last said: whether a job can go there, and the machine behind that.
function overflowNow(o) {
  const st = overflowState(o);
  return section(
    "Now",
    h("span", null, timeEl("ago", o.reportedAt, "read "), o.reportedBy ? " by " + o.reportedBy : ""),
    group([
      row(o.asleep ? "Takes jobs" : "Awake", st.why, o.asleep ? value(o.failed || o.noRoom ? "Not now" : o.size ? "Up to " + o.size : "If they fit") : null),
      o.memTotal ? row("Memory free", "3 GiB is kept back, so a mini job needs 4 GiB free, a small one 5 and a medium one 7.", value(bytes(o.memFree || 0) + " of " + bytes(o.memTotal))) : null,
      o.memTotal ? row("CPU in use", "Two CPUs stay with the owner.", value(Math.round(o.cpuPct || 0) + "%")) : null,
      o.diskFree ? row("Disk free", "10 GiB stays free.", value(bytes(o.diskFree))) : null,
    ].filter(Boolean)),
  );
}

function overflowPage(el, key) {
  const o = S.overflow.get(key.slice(KEY.length));
  if (!o) {
    el.replaceChildren(h("div", { class: "page" }, empty("offline", "No such overflow host", "No box has reported this host since boxd started. It shows up here once box asks it.", h("a", { class: "btn btn-sm btn-outline", href: "#overview" }, "Back to Overview"))));
    return;
  }
  const st = overflowState(o);
  el.replaceChildren(
    h(
      "div",
      { class: "page" },
      h(
        "div",
        { class: "page-head host-head" },
        h("span", { class: "host-ico" }, icon("monitor")),
        h("div", { class: "host-title" }, h("div", { class: "host-name" }, h("h2", null, o.name), h("span", { class: "badge badge-outline" }, h("span", { class: "dot " + st.dot }), st.label)), h("p", null, "Someone's own computer. It sleeps until a job that fits in what they leave free needs it.")),
      ),
      overflowNow(o),
      queueWaitSection({ id: o.id, name: o.name, config: { overflow: true } }),
    ),
  );
}
