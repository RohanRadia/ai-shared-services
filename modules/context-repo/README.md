# Module 4: Private Context & Skills Repo Pattern

A lightweight, Git-backed "second brain" for your AI assistant(s). Instead of letting important decisions, rules, playbooks, and project state drift inside ephemeral chat history or opaque bot memory, everything lives in a **private GitHub repository** that serves as the single source of truth.

## Why Use a Context Repo?

1. **Repo is the Master Copy, Memory is a Cache:** Built-in assistant memory is helpful for fast recall, but it can go stale or lose detail. When the repo and memory disagree, the repo wins and the bot reconciles its memory.
2. **Thin Skills Pattern:** Keep your Grok Bot skills tiny — short "use this when…" pointers that reference the canonical skill, script, or playbook inside your private repo (mirrored at `_system/skills/<skill-name>/SKILL.md`). When you improve a tool or rule, update the repo once and every session (and every bot) picks it up automatically.
3. **Full Auditability & Rollback:** Every standing rule, architecture change, project milestone, and bot handoff is versioned in Git with clear provenance.
4. **Fresh Sessions Without Losing Context:** Start a new chat session for every big topic and rehydrate in seconds by running the `context-bootstrap` skill instead of carrying massive chat histories.
5. **Multi-Bot Ready:** Start with one `primary` assistant, and later add specialist bots (e.g., finance, coding, research) that share the same repo using separate local checkouts (`/workspace/ai-context-clones/<bot-name>`) so working trees never collide.

## What's in `template/`

```text
template/
├── README.md                                   # Starter index & layout guide
├── _system/
│   ├── rules/
│   │   └── global.md                           # Standing rules for all bots
│   ├── bots/
│   │   └── primary/
│   │       └── BOT.md                          # Persona, scope, and responsibilities for your primary bot
│   └── skills/
│       └── context-bootstrap/
│           └── SKILL.md                        # Bootstrap skill: start, log, handoff, monthly self-export
├── projects/
│   └── .gitkeep                                # Active workstreams & project notes
└── logs/
    └── .gitkeep                                # Monthly agent logs & milestone breadcrumbs
```

## Quick Setup

1. **Create a private GitHub repository**, e.g. `https://github.com/<your-github-user>/ai-context`.
2. **Copy the starter template** from `modules/context-repo/template/` into the root of your new private repo and push it to `main`.
3. **Replace placeholders** (`<your-github-user>`, bot name, timezone, and any personal rules) in:
   - `README.md`
   - `_system/rules/global.md`
   - `_system/bots/primary/BOT.md`
   - `_system/skills/context-bootstrap/SKILL.md`
4. **Create a fine-grained GitHub Personal Access Token (PAT)** scoped **only** to your new private `ai-context` repository (`Contents: Read and write`, optionally `Pull requests: Read and write`). Store it in an environment variable on your bot's machine (e.g. `GITHUB_AI_CONTEXT_RW_TOKEN`) — never commit it into git or save it in a remote URL.
5. **Install the thin `context-bootstrap` skill** in your Grok Bot, pointing directly to `_system/skills/context-bootstrap/SKILL.md` in your private repo.
6. **Verify:** Ask your bot to clone the repo into `/workspace/ai-context-clones/primary`, read `_system/rules/global.md` and `_system/bots/primary/BOT.md`, and append a test entry to `logs/`.
