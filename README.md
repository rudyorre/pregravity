<p align="center">
  <img src="assets/pregravity-wordmark-transparent.png" alt="pregravity" width="420" />
</p>

A minimal, zero-dependency Go Telegram frontend and trigger daemon built around the unmodified **Google Antigravity CLI (`agy acp`)** — giving you a persistent, evolving personal AI assistant on your phone with zero external API fees.

## Why Pregravity?

* **Zero third-party Go dependencies:** 100% Go standard library (`CGO_ENABLED=0` static binary). Easy to audit end-to-end.
* **100% Antigravity ToS-compliant:** Wraps the unmodified `agy acp` runtime as a third-party UI (explicitly permitted under [Antigravity ToS Section 6](https://antigravity.google/terms)) using supported hooks, custom agents, skills, and MCP servers. Never extracts OAuth tokens or proxies raw completions.
* **Feels like a real personal assistant:** One living Antigravity thread per Telegram chat with native auto-compaction, curated evolving memory (`USER.md`, `MEMORY.md`, searchable daily journals), photo & voice-note input, headless browser research (`chrome-devtools-mcp`), Google Calendar / Tasks / Docs via your installed `gws` skills, and durable user-requested reminders & watchers (`triggers.json`, starts empty — zero nagging).
* **Telegram inline guardrails:** A built-in `PreToolUse` hook auto-approves safe research/read-only calls, hard-denies credential paths and destructive shell commands, and pops up Telegram inline **`[Allow]` / `[Deny]`** buttons before calendar/task/doc mutations or arbitrary shell commands.

## Architecture

```
  [Telegram (text / photo / voice / inline Allow-Deny)]
                         │
                         ▼
               ┌───────────────────┐
               │    pregravity     │  (zero-dep Go · ACP JSON-RPC · triggers.json)
               └─────────┬─────────┘
                         │ stdio JSON-RPC (agy acp --agent gravy)
                         ▼
               ┌───────────────────┐
               │  Antigravity CLI  │  (your sub · auto-compaction · skills)
               │  + PreToolUse     │  ──► pregravity mcp assistant (USER.md / MEMORY.md / triggers)
               │  + SessionStart   │  ──► hearsay MCP / chrome-devtools MCP / gws CLI
               └───────────────────┘
```

## Quick Start

```bash
# 1. Build & install binary to ~/.local/bin/pregravity
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o ~/.local/bin/pregravity ./cmd/pregravity

# 2. Initialize config, 0600 env template, USER.md/MEMORY.md, and /pickup skill
pregravity init

# 3. Add PREGRAVITY_TELEGRAM_BOT_TOKEN to ~/.config/pregravity/env
#    and set telegram.enabled=true + telegram.allowed_chat_ids in ~/.config/pregravity/config.json

# 4. Verify setup (agy, browser libs, gws, Telegram)
pregravity doctor
```

## Telegram Commands

* Just chat naturally, send a **photo** (flyer, receipt, screenshot), or drop a **voice note**.
* `/cancel` — stop the currently running turn.
* `/compact` — compact the active Antigravity thread now.
* `/new` — start a fresh thread (`USER.md` and `MEMORY.md` reload automatically via `SessionStart` hook).
* `/model [slug]` — inspect or switch active model (e.g. `/model gemini-4-neon-medium`).
* `/triggers` — list active reminders & recurring watchers.
* `/memory` — inspect `USER.md` & `MEMORY.md`.
* `/handoffs` / `/handoff <title> | <goal>` — manage deep coding handoffs (`/pickup <id>`).

## Running as a Hardened Systemd User Service

```bash
mkdir -p ~/.config/systemd/user
cp deploy/pregravity.service ~/.config/systemd/user/pregravity.service
systemctl --user daemon-reload
systemctl --user enable --now pregravity.service
journalctl --user -u pregravity.service -f
```
