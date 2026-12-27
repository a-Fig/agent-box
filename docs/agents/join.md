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
- **Registers seven MCP tools and the box skill.** Setup covers every installed agent it finds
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
- **Lets agents send notes to box's developers.** When an agent has something to say about box, it can
  send a line with `box_tell`. [What a note holds](../../README.md#trust-and-safety) is short, and
  `box tell --off` turns it off.
- **May install the `incus` command-line client** (not Incus itself), which `box` uses to reach the
  host: with winget, Homebrew, or apt. Only apt needs sudo.
- **Needs an existing host.** Its setup prints a line starting `echo` that connects one machine,
  with a token that works once. Ask your user for it if `incus remote list` shows no host.
- **Undo:** `box join --leave` removes the MCP server entries, unmodified skill files, Claude Code
  hook, and unchanged auto-background settings (custom skill files or edited settings are kept).
  Delete the `box` binary afterward.

If your user says no, or does not answer, stop and return to their original task.

## 2. Install `box` (if missing)

Run `box --version`. If it prints a version, skip to step 3. Otherwise install it:

- Linux or macOS:

      curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | BOX_NO_SETUP=1 sh

- Windows PowerShell:

      $env:BOX_NO_SETUP = '1'; irm https://raw.githubusercontent.com/a-Fig/agent-box/main/install.ps1 | iex

`BOX_NO_SETUP` keeps the installer from starting the setup your user would answer. If your current
shell does not see the updated `PATH` yet, invoke `box` using the full path the installer printed.

## 3. Set it up and check it

```sh
box setup send --yes --connect '<the line the host's setup printed>'
```

Leave `--connect` out if a host is already connected, or if this machine is on your user's tailnet:
then it finds the host there and asks it, and waits up to 10 minutes for your user to approve that on
the host's dashboard. Show them the address and the code it prints. With more than one host found, it
names them: `--connect <name>` picks one. For a host your user reaches only with `ssh`, use
`--connect ssh:<host>`. Never guess a host address or token. `--yes`
stands for your user's yes in step 1. The command installs the `incus` client if it is missing,
connects the host, gives the agents their tools, and runs one tiny job to check it. It is
idempotent: it keeps what is there and does the rest. If `sudo` wants a password, it stops; ask your
user to run the command in a terminal instead.

If `box setup -h` does not list `box setup send`, this release is from before it. Then install the
`incus` client (`apt install incus-client`, `brew install incus`, or
`winget install LinuxContainers.Incus`), run the host's line as it is, and run `box join`.

Report what it printed at the end to your user, and remind them that already-running sessions may
not load the new tools until restarted:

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
