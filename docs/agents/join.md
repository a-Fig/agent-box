# Joining agent-box (for coding agents)

You are reading this because your user wants their coding agents to run heavy work (test suites,
`-race`, builds) on an agent-box host, a Linux machine running Incus that hands out disposable
boxes. This page is yours to follow, step by step.

## 1. Ask your user, and wait for the answer

Don't install or run anything yet. Ask your user whether to set up box on this machine, and say
what it changes:

- **A program, `box`.** It is downloaded from GitHub's latest stable release of a-Fig/agent-box,
  checked against the release's SHA-256 checksums, and put in `~/.local/bin` (on Windows,
  `%USERPROFILE%\.local\bin`, which is also added to the user PATH). No sudo or admin rights.
- **It updates itself.** While an agent runs `box mcp`, or `box app` is open, it checks GitHub hourly
  and installs a newer stable release, checksum checked; `box update --rollback` swaps the previous one back.
  `AGENT_BOX_NO_UPDATE=1` in the environment turns this off.
- **The agents get six tools.** `box join` registers `box mcp` as a user-scope MCP server, for every
  project, with each agent installed here (its CLI on PATH, or its config folder present): Claude
  Code and Codex through their CLIs, and Antigravity in its `mcp_config.json`. Agents that aren't
  installed are skipped. It copies the box skill into their skills folders, and adds `box hook` to
  Claude Code's `PostToolUse` hooks, which shows a busy agent its finished jobs.
- **Your worktree leaves this machine.** Each run copies the worktree, uncommitted and untracked
  files included (not ignored ones), to a box on the host. Whoever runs the host can read it there.
  Values passed with `--env` are visible in the box, so box refuses names that look like secrets.
- **It may install the `incus` command-line client** (not Incus itself), because box uses it to
  reach the host: with winget, Homebrew or apt. Only apt needs sudo.
- **The host must already be set up.** Its setup prints a line starting `echo` that connects one
  machine, with a token that works once. Ask your user for it if `incus remote list` shows no host.
- **Undo:** `box join --leave` removes the servers, the skill and the hook. Then delete the binary.

If your user says no, or doesn't answer, leave it alone and carry on with what they asked for. Go on
only after a clear yes.

## 2. Install box, if this machine doesn't have it

Run `box --version`. If it prints a version, skip to step 3. Otherwise:

- Linux or macOS:

      curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | BOX_NO_SETUP=1 sh

- Windows PowerShell:

      $env:BOX_NO_SETUP = '1'; irm https://raw.githubusercontent.com/a-Fig/agent-box/main/install.ps1 | iex

`BOX_NO_SETUP` keeps the installer from starting the setup your user would answer. Your shell may not
see the new PATH yet: use the full path the installer printed.

## 3. Set it up

    box setup send --yes --connect '<the line the host's setup printed>'

Leave `--connect` out if a host is already connected. Never guess a host or a token. `--yes` stands
for your user's yes in step 1. It installs the `incus` client if it's missing, connects the host,
gives the agents their tools and runs one tiny job to check it. Running it again is safe: it keeps
what is there and does the rest. If `sudo` wants a password, it stops; ask your user to run the
command in a terminal instead.

If `box setup -h` doesn't list `box setup send`, this release is from before it. Then install the
`incus` client (`apt install incus-client`, `brew install incus` or
`winget install LinuxContainers.Incus`), run the host's line as it is, and run `box join`.

Tell your user what it printed at the end, and that a session already running may not load the new
tools: in T3 Code, stop and send any message, or open a new thread; in a terminal, start a new
session (`claude --continue` keeps the conversation). Don't say the tools are there until they show
up in your list.

## Cursor and other agents

`box join` doesn't know Cursor. Add the server by hand in `~/.cursor/mcp.json`, with the full path
the installer printed:

```json
{
  "mcpServers": {
    "box": { "command": "/home/you/.local/bin/box", "args": ["mcp"] }
  }
}
```

Any agent that speaks MCP over stdio works the same way: the command is `box mcp`. Set `BOX_REMOTE`
in its `env` if the remote isn't named `pc`.

## Where results come back

A run that ends within 30 seconds returns its result inline. A longer one comes back like this:

| Agent | Long run's result |
|---|---|
| Claude Code or Codex in a T3 Code thread | pushed into the thread as a new turn; the agent can end its turn |
| Claude Code, Codex, Antigravity, Cursor, anything else | the agent calls `box_job`, which waits up to 10 minutes per call |
