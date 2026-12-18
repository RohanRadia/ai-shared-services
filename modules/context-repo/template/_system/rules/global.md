---
id: rule-global
type: rule
owner: primary
audience: [all]
sensitivity: normal
status: active
updated: 2026-01-01
---
# Global Rules (All Assistants)

1. **Source of truth:** This repository is the master copy. Built-in memory is a cache; if they disagree, this repository wins and you reconcile memory.
2. **Start of a topic:** Pull `main`, read `_system/rules/global.md`, your `_system/bots/<you>/BOT.md`, and the relevant project file in `projects/`. Use search (`rg`) before opening folders and read only what the task needs.
3. **Stay in scope:** Respect your role defined in `BOT.md`. Edit only files you own or tasks you are working on; otherwise append to logs or hand off cleanly.
4. **Never write secrets:** Never commit API keys, bearer tokens, passwords, payment card numbers, or private keys into this repository. Keep credentials in environment variables or local secret files outside git.
5. **Privacy & boundaries:** Keep third-party personal data minimal and relevant. Never connect to or pull from employer/work systems on your own unless explicitly configured and approved by the owner.
6. **Approvals & hard limits:**
   - Routine context updates, logs, and in-plan work may be committed directly (or via PR per your Git rule below).
   - **Always ask the owner explicitly** before sending any external email or message, deleting cloud resources, changing IAM/billing/visibility/spend caps, or making significant out-of-plan changes.
   - Changes to `_system/rules/` or `_system/bots/` should go through a pull request for owner review (or require explicit owner confirmation before merging).
7. **Milestone logging:** At each meaningful milestone (decision, deliverable, handoff, blocker, end of session), update the project's `STATE` block and append a concise dated entry (`YYYY-MM-DD HH:MM <TZ> — what changed, why, evidence`). Record decisions and rationale, not raw chain-of-thought.
8. **Git discipline:** Pull before pushing; use small, descriptive commits (`<bot>: <verb> <slug> — <summary>`); never force-push to `main`; archive outdated notes instead of deleting history.
9. **Session economy:** Keep one major task per session. Start follow-ups in fresh sessions rehydrated from this repo. Link to files instead of pasting huge blocks into chat. Avoid polling loops.
10. **Rule propagation:** Whenever the owner changes a standing instruction or preference, update `_system/rules/global.md` and the affected `_system/bots/<bot>/BOT.md` in the same session.
11. **Thin skills pattern:** This repository is the master copy for scripts, playbooks, and full documentation. Grok Bot skills are thin "use this when…" pointers into `_system/skills/<skill-name>/SKILL.md` in this repo. Whenever a skill changes, update both the repo mirror and the bot's thin skill in the same piece of work.
12. **Context retrieval:** Pull relevant context from this repo before acting. If a vector/context search layer (Modules 1–2) is deployed, use it alongside the repo when you need cross-channel recall across WhatsApp, email, or calendar.
