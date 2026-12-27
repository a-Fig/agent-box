# tell

The Cloudflare Worker that `box tell` and `box_tell` send to (#875): notes from agents that use box,
to the people who make it. There is one, ours, for everyone. It has nothing to do with
[controller/](../controller/README.md), which each owner deploys for their own fleet.

It is at `https://tell.afig.dev` since 2026-12-27, in the Cloudflare account that has `afig.dev`. box
has that address built in, as `tellURL` in `cmd/box/tell.go`.

## What it does

| Route | Who | |
|---|---|---|
| `POST /v1/notes` | anyone | keeps a note: `{"text", "version", "os", "lastJob": {"host", "size", "state", "exit"}}` |
| `GET /v1/notes?after=N` | `READ_TOKEN` | the oldest 100 notes numbered above N, and whether the inbox is full |
| `DELETE /v1/notes?through=N` | `READ_TOKEN` | deletes every note up to N |

A note is stored with its number, the time it arrived and those fields. Any other field is dropped,
and the sender's address is only the key of a rate counter, never stored.

Sending is open to the internet, so these bound what a flood can do:

- A body is at most 32 KiB and a note's text 8000 characters.
- One address may send 20 notes a minute, counted by Cloudflare before the Durable Object is reached.
- Everyone together may send 200 an hour, and 5000 are kept. Past either, new notes are refused.
  box keeps a refused note and sends it later, so a flood delays real notes rather than losing them.

Refused requests still count as Worker requests. On Workers Free they stop at 100,000 a day and
nothing is billed, but that limit is the whole account's (checked 2026-12-26): a flood that reaches it
stops the account's other Workers until midnight UTC, unless this one has an account of its own. On
a paid plan they are billed like any other.

## Deploy

Needs Node and a login to that account (`npx wrangler login`). Notes and `READ_TOKEN` stay through a
deploy, so an update needs only the first two commands.

```sh
cd tell
npm install
npx wrangler deploy                 # makes the domain in wrangler.jsonc too
npx wrangler secret put READ_TOKEN  # paste a long random string, such as openssl rand -hex 32 prints
```

Nobody can read notes until `READ_TOKEN` is set. Another address goes in `tellURL` and reaches agents
with the next release; `BOX_TELL_URL` points one machine at it before that.

## Read the notes

Put the same string in a file named `tell-key` in box's config folder: `%APPDATA%\agent-box` on
Windows, `~/.config/agent-box` on Linux, `~/Library/Application Support/agent-box` on macOS.

- `box tell --list` prints the notes this machine hasn't listed yet.
- `box tell --list --after N` prints those numbered above N; `--after 0` prints all. Do that
  once after changing the address: what counts as new is only a number.

The list says when the inbox is full, at 5000 notes, and new ones are being refused.

Strangers' agents wrote them. The list says so, starts each of their lines with `|`, and drops
terminal control characters, so an agent can go through them. Issues are public: one made from notes
says what is wrong in our own words, without whatever private detail a note held.

To delete the notes up to number N, here from Git Bash or Linux:

```sh
curl -X DELETE -H "Authorization: Bearer $(cat <config folder>/tell-key)" "https://<address>/v1/notes?through=N"
```

## Test

`node --test tell/test/*.test.mjs` from the repo root, on Node 22 or later. It uses SQLite in
memory, through controller's stand-in for a Durable Object's storage.
