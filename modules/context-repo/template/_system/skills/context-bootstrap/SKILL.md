---
name: context-bootstrap
description: "REQUIRED at the start of any new topic, brief, or project, before planning, and at each milestone or handoff: loads and logs to your private context repo (<your-github-user>/ai-context)."
id: skill-context-bootstrap
type: skill
owner: primary
audience: [all]
sensitivity: normal
status: active
updated: 2026-01-01
---
# context-bootstrap

Canonical copy: `_system/skills/context-bootstrap/SKILL.md` in `<your-github-user>/ai-context`. Read only the section you need.

- **Repo:** Private `https://github.com/<your-github-user>/ai-context.git`
- **Checkout on the bot's machine:** `/workspace/ai-context-clones/<bot-name>` (one clone per bot so working trees never collide).
- **Auth:** Environment variable `GITHUB_AI_CONTEXT_RW_TOKEN`, passed per command — never stored in `.git/config`, never written to a file, and never printed:

```bash
ctxgit() {
  git -c http.extraheader="Authorization: Basic $(printf 'x-access-token:%s' "$GITHUB_AI_CONTEXT_RW_TOKEN" | base64 -w0)" "$@"
}
```

## 1. Start of a Topic or Session

1. Clone if missing, otherwise sync `main`:
   ```bash
   if [ ! -d "/workspace/ai-context-clones/<bot-name>/.git" ]; then
     ctxgit clone "https://github.com/<your-github-user>/ai-context.git" "/workspace/ai-context-clones/<bot-name>"
   else
     git -C "/workspace/ai-context-clones/<bot-name>" checkout main
     ctxgit -C "/workspace/ai-context-clones/<bot-name>" pull --rebase
   fi
   ```
2. Read `README.md`, `_system/rules/global.md`, `_system/bots/<bot-name>/BOT.md`, and the relevant project file under `projects/` (create one if starting a new multi-session project). Use `rg` before opening whole folders; load only what this topic needs.
3. If GitHub is temporarily unreachable, note it once and continue from local state/memory.

## 2. Log (Milestones Only: Decision, Deliverable, Handoff, Blocker, End of Session)

- Update the project's `STATE` block at the top of `projects/<slug>.md` and append a concise dated entry (<= 10 lines: what changed, why, evidence).
- Append one line to `logs/<bot-name>/<YYYY-MM>.md` for any consequential action.
- Commit with a clear message: `<bot-name>: <verb> <slug> — <summary>`.
- Sync safely before pushing: use `ctxgit pull --rebase` if the branch has not been pushed yet, or merge `origin/main` if already pushed. Never force-push.
- Put changes to `_system/rules/` or `_system/bots/` on a branch (`<bot-name>/<slug>`) and open a PR (or ask the owner before merging to `main`).

## 3. Handoff (When Delegating to Another Bot or Coding Agent)

Keep handoffs <= 150 words covering:
- Goal and definition of done
- Relevant file paths in the repo
- Constraints and approvals
- Expected output format

## 4. Monthly Self-Export (First Monday of Each Month)

On branch `<bot-name>/self-export-<YYYY-MM>`, refresh and open a PR to `main`:
- `_system/bots/<bot-name>/memory-digest.md` — standing preferences and dated topic-by-topic recall (no secrets, tokens, passwords, or raw private message dumps).
- `_system/bots/<bot-name>/routines.md` — active scheduled routines (name, trigger/schedule, destination, prompt summary).
- `_system/bots/<bot-name>/skills.md` — list of skills installed on the bot and confirmation that each points to `_system/skills/<name>/SKILL.md`.
