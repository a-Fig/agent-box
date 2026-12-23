# Joining agent-box (for coding agents)

Follow these steps to connect this machine's coding agents to an existing agent-box host (a Linux
machine running Incus that hands out disposable boxes for heavy test suites, `-race`, and builds).

## 1. Ask your user first, and wait for a clear yes

Do not install or run anything yet. Explain what setup changes and ask your user to confirm:

- **Installs `box`.** Downloads the latest stable release from `a-Fig/agent-box` on GitHub,
  verifies its SHA-256 checksum, and installs it to `~/.local/bin` (Windows:
  `%USERPROFILE%\.local\bin`, added to the user `PATH`). Needs no sudo or admin rights.
- **Auto-updates.** While `box mcp` or `box app` runs, `box` checks GitHub hourly and installs
  newer stable releases after verifying checksums. `box update --rollback` reverts to the previous
  build; `box update --channel off` or `AGENT_BOX_NO_UPDATE=1` disables auto-updates.
- **Registers six MCP tools and the box skill.** `box join` sets up every installed agent it finds
  (CLI on `PATH` or config folder present): it registers `box mcp` as a user-scope MCP server for
  Claude Code and Codex when their CLI is on `PATH` (config folders without the CLI get only the
  skill) and for Antigravity via `mcp_config.json`. Uninstalled agents are skipped. It also installs
  the `box` skill into each agent's skills folder.
- **Updates Claude Code `settings.json`.** In each Claude Code config folder, `box join` adds
  `box hook` to `hooks.PostToolUse` (so a busy agent sees finished jobs mid-turn) and sets
  `CLAUDE_AUTO_BACKGROUND_TASKS=1` and `CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS=60000` in `env` unless
  already set (so long `box_run` calls move to a background task after 1 minute). Note that
  `CLAUDE_AUTO_BACKGROUND_TASKS=1` also backgrounds long foreground subagents, and one-shot
  `claude -p` scripts exit when their turn ends unless run with
  `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`.
- **Sends your worktree to the host.** Each run copies the worktree, including uncommitted and
  untracked files (excluding ignored files), to a box on the host. Anyone with access to the host
  can read it. `--env` values are visible inside the box, so secret-like names are refused.
- **Needs an existing host.** This machine must have the `incus` client with a remote named `pc`
  pointing at the host. The host's owner provides the `incus remote add` command and token.
- **Undo:** `box join --leave` removes the MCP server entries, unmodified skill files, Claude Code
  hook, and unchanged auto-background settings (custom skill files or edited settings are kept).
  Delete the `box` binary afterward.

If your user says no, or does not answer, stop and return to their original task.

## 2. Check the Incus remote

Run `incus remote list`.

- If `incus` is not installed, ask your user to install it:
  - Debian or Ubuntu: `apt install incus-client`
  - macOS: `brew install incus`
  - Windows: `winget install LinuxContainers.Incus`
- If no remote named `pc` is listed, ask your user for the
  `incus remote add pc https://<host>:8443 --token <token>` command from the host's owner and run
  it. Never guess a host address or token.

## 3. Install `box` (if missing)

Run `box --version`. If it prints a version, skip to step 4. Otherwise install it:

- Linux or macOS:

      curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | sh

- Windows PowerShell:

      irm https://raw.githubusercontent.com/a-Fig/agent-box/main/install.ps1 | iex

If your current shell does not see the updated `PATH` yet, invoke `box` using the full path the
installer printed.

## 4. Join and verify

```sh
box join
box status
```

`box join` is idempotent and reports which agents it configured or skipped. If it finds no
supported agents, it changes nothing and prints the manual MCP server entry below.

`box status`'s first line reports whether the host has room now. Report what `box join` printed to
your user, and remind them that already-running sessions may not load the new tools until
restarted:

- **T3 Code:** stop and send any message, or open a new thread.
- **Terminal:** start a new session (`claude --continue` keeps the conversation).

Do not claim the `box_*` tools are available until they appear in your tool list.

## Cursor and other MCP clients

`box join` does not configure Cursor. Add the server manually to `~/.cursor/mcp.json`, using the
full path the installer printed:

```json
{
  "mcpServers": {
    "box": { "command": "/home/you/.local/bin/box", "args": ["mcp"] }
  }
}
```

Any stdio MCP client uses the same `box mcp` command. If your Incus remote is not named `pc`,
configure it in `hosts.json` ([box.md](../box.md)).

## How long-running jobs return results

| Client | What happens on a long run |
|---|---|
| Claude Code (after `box join` enables background tasks) | `box_run` stays open and moves to a background task after 1 minute; its notification delivers the result. If the session closes or the task is stopped, the result is pushed to the T3 thread (if any). |
| Codex (or Claude Code without auto-backgrounding) in a T3 Code thread | Runs over 30 seconds return `state: running` with `push: true`. End your turn or do other work; the result arrives as a new turn starting `"box: job …"`. |
| Any other client, terminal sessions without auto-backgrounding, or `push: false` | Runs over 30 seconds return `state: running` with `push: false`. Call `box_job` with the job ID; each call waits up to 10 minutes and returns the result. |
