---
name: box
description: Run heavy test suites and builds from your worktree on a disposable remote Linux box with the box MCP tools (box_status, box_run, box_job, box_pull, box_cancel, box_expose). Use for Go -race, full vitest/jest/pytest suites, Android/Gradle unit tests, anything over about 2 minutes, or several heavy runs at once. Also when the user says to start a task once the PC has room, is free or is under some load (box later).
---

# box: offload heavy runs

**Offload** Go `-race`, full suites, Gradle/Android tests, runs >2 min, parallel builds, Docker (`compose`, Testcontainers, `docker build`).

1. `box_status` checks room, mode, GPU, queue.
2. `box_run` syncs uncommitted/untracked, non-ignored files. **Don't pipe to `tail`/`head`**: output trims.
3. **Never poll.**
   - Claude Code (auto-background on) backgrounds long `box_run` calls and notifies on completion (`box_cancel` stops the job).
   - Otherwise, past 30 s it returns `running`:
     - `push: true`: stop or work elsewhere; result arrives as `"box: job …"`.
     - `push: false`: call `box_job`.
     - **Subagents** pass `push: false` (unless `box_run` stays open); push wakes parent.
4. **States:** `queued` waits its turn on any host (snapshotted; `box_cancel` drops it; GPU in My PC and `push: false` refuse). `refused` (75): nothing started. `paused` (75): frozen in My PC, may resume, else lost.
5. **Logs & files:** `go test`/vitest show failures first (`file:line`). `box_job` pages logs or lists jobs. `box_pull` fetches output 24h; >64 MiB compressed isn't saved (pull immediately or `keep`). `keep` paths last 48h; cloud returns only those.
6. **Parallel & ports:** Repo-box runs take turns; `new: true` runs parallel. `box_expose` publishes one port over owner-only HTTPS (bind `0.0.0.0`).

**Start later:** user wants work to wait until the PC has room? In your shell, `box later "<task, with all you'll need>"` (`--under 50 --for 5m --max 12h` only if given), then end your turn; a message starts you.

**Defaults:** Root; `user: true` runs `ubuntu` (passwordless `sudo`) for permission tests. No secrets in `env` (`TOKEN`/`SECRET`/`KEY`/`PASSWORD`/`PASSWD`/`CREDENTIAL` refused). No tailnet. Owner controls: `box help advanced`.

**Sizes:** `mini` (1 CPU), `small` (2), `medium` (4, default), `large` (8); `gpu: true` with any.

**Toolchain:** Ubuntu 24.04, Go 1.27, Node LTS, `uv`, JDK 17, Android SDK 34/35 (lazy), `gh`, `git`, `build-essential`, Chromium libs (Puppeteer: `--no-sandbox`), Playwright (`npx playwright install chromium`, cached), Docker.
