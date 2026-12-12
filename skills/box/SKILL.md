---
name: box
description: Run heavy test suites and builds from your worktree on a disposable remote Linux box with the box MCP tools (box_status, box_run, box_job, box_pull, box_cancel, box_expose). Use for Go -race, full vitest/jest/pytest suites, Android/Gradle unit tests, anything over about 2 minutes, or several heavy runs at once.
---

# box: offload heavy runs

**Offload** Go `-race`, full suites, Gradle/Android tests, runs over ~2 min, and parallel builds.

1. `box_status` (`dir`) reports room per host.
2. `box_run` takes `dir`, `command`, and `reason` (owner-visible). Syncs uncommitted/untracked, non-ignored files. `timeout` limits runtime (124). **Don't pipe through `tail` or `head`**: results already trim.
3. A run ending within 30 s returns its result; else `running`:
   - `push: true`: **don't wait or poll.** Expect "box: job …" (Claude Code: mid-turn). Notices retry on MCP restart in the same T3 profile.
   - `push: false`: call `box_job` with ID; it waits ≤10 min.
   - **Subagents pass `push: false`** (it would wake the parent).
4. **`state: queued`**: no room, My PC (owner paused boxes), or GPU busy; snapshot waits for the host; `box_cancel` drops it.
5. **`state: refused` (exit 75)**: nothing started. Paused jobs may resume. Lost jobs never finished. `done` with exit 75 is the command's own.
6. `go test`/vitest show failures first (file:line). `box_job` pages logs (`offset`/`limit`) or lists fleet jobs (no `id`).
7. `box_pull` fetches artifacts (refuses if a later run replaced the checkout; cloud requires `sandbox` mode). Repo-box runs alternate; parallel: `new: true`.
8. `box_expose`: owner-only HTTPS for a port (listen on 0.0.0.0); `off: true` after.

`fresh: true` skips reuse. Permission tests: `user: true` (`ubuntu`, not root).
Results/notices show HEAD, dirty, snapshot, cost; `box_run` warns when /cache ≥80%.

Owner commands (dashboard controls): `box help advanced`.

**Never put secrets in `env`** (`*TOKEN*`, `*SECRET*`, `*KEY*`, `*PASSWORD*` refused).

**Sizes** (`size`): small, medium (default), large (Gradle). **GPU**: `gpu: true` (one at a time; My PC stops it).

Toolchain: Ubuntu 24.04, Go 1.27.3, Node LTS, uv, JDK 17, Android SDK 34/35 (lazy), gh, git, build-essential, Chromium libraries (Puppeteer: `--no-sandbox`), Playwright (`npx playwright install chromium`; cached), Docker with compose: run compose, Testcontainers and `docker build` here, not locally.
