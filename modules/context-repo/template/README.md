# Personal AI Context Repository

Private source of truth for rules, bot personas, skills, project state, and logs.

> **Core rule:** This repository is the master copy. Built-in assistant memory is a cache — if they ever disagree, this repository wins.

## Layout

| Path | Purpose |
|---|---|
| `_system/rules/global.md` | Standing rules that apply to every bot and session |
| `_system/bots/<bot>/BOT.md` | Per-bot role, scope, tools, and standing instructions |
| `_system/skills/<skill>/SKILL.md` | Canonical copies of all Grok Bot skills (bot skills are thin pointers here) |
| `projects/` | One file or folder per active project / workstream (`STATE` block at top, dated log below) |
| `logs/` | Monthly agent activity logs (`logs/<bot>/<YYYY-MM>.md`) |

## Quick Start for Any Assistant

1. Pull the latest `main` branch into your dedicated checkout (`/workspace/ai-context-clones/<bot>`).
2. Read `_system/rules/global.md` and your `_system/bots/<bot>/BOT.md`.
3. Search (`rg`) or check `projects/` to read **only** what the current topic needs.
4. Log milestones (decisions, deliverables, handoffs, blockers) and commit with clean messages before ending a session.
