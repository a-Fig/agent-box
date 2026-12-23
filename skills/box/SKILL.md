---
name: box
description: Run heavy test suites and builds from your worktree on a disposable remote Linux box with the box MCP tools (box_status, box_run, box_job, box_pull, box_cancel, box_expose). Use for Go -race, full vitest/jest/pytest suites, Android/Gradle unit tests, anything over about 2 minutes, or several heavy runs at once.
---

# box: offload heavy runs

**Offload** Go `-race`, full suites, Gradle/Android tests, runs >2 min, parallel builds, and Docker (`compose`, Testcontainers, `docker build`).

1. `box_status` (`dir` optional) checks host room, mode, GPU, queue.
2. `box_run` (`dir`, `command`, owner-visible `reason`) syncs uncommitted/untracked, non-ignored files. `timeout` exits 124. **Don't pipe to `tail`/`head`**: output already trims.
3. **Never poll.**
   - Claude Code may background long `box_run` calls and notify on completion (stopping the task won't stop the job; call `box_cancel`).
   - Elsewhere, past 30 s it returns `running`:
     - `push: true`: stop or work elsewhere; result arrives as `"box: job …"`.
     - `push: false`: call `box_job` (waits ≤10 min).
     - **Subagents** outside Claude Code pass `push: false` (push wakes parent).
4. **States:** `queued` waits for room, GPU, or My PC (code snapshotted; `box_cancel` drops it). `refused` (exit 75): nothing started. `paused` (exit 75): frozen in My PC, may resume, else `lost`. `done` exit 75 is the command's own.
5. **Logs & files:** `go test`/vitest show failures first (`file:line`). `box_job` pages logs (`offset`/`limit`) or lists jobs (no `id`). `box_pull` fetches output for 24h (cloud: `sandbox` only; >64 MiB compressed isn't saved—pull immediately or pass `keep` for 7 days).
6. **Parallel & ports:** Repo-box runs take turns; `new: true` runs in parallel (`fresh: true` skips reuse). `box_expose` publishes one port over owner-only HTTPS (bind `0.0.0.0`); `off: true` closes it.

**Defaults:** Root by default; `user: true` runs `ubuntu` (passwordless `sudo`) for permission tests. No secrets in `env` (`TOKEN`/`SECRET`/`KEY`/`PASSWORD`/`PASSWD`/`CREDENTIAL` refused). Owner controls: `box help advanced`.

**Sizes:** `mini` (1 CPU), `small` (2), `medium` (4, default), `large` (8); `gpu: true` (1 at a time; My PC stops it).

**Toolchain:** Ubuntu 24.04, Go 1.27.3, Node LTS, `uv`, JDK 17, Android SDK 34/35 (lazy), `gh`, `git`, `build-essential`, Chromium libs (Puppeteer: `--no-sandbox`), Playwright (`npx playwright install chromium`, cached), Docker.
