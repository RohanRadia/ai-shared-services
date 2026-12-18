# AI Shared Services — Personal Assistant Starter Kit

A modular, reusable, zero-PII starter kit for turning an AI assistant (such as Grok Bot) into a reliable personal operating system — with searchable WhatsApp & email context, a Google Sheets task & chaser manager, a private Git-backed context repo, and optional coding-agent offloading.

Pick only the modules you want. Everything is designed so **your AI assistant can install and configure it for you** in one guided flow.

---

## Fastest Way to Get Started

Hand your Grok Bot the URL of this repository together with **[SETUP_PROMPT.md](SETUP_PROMPT.md)** and say:

> *"Read `SETUP_PROMPT.md` in this repo and walk me through setting up the modules I want."*

Your bot will show you the module menu, ask which pieces you want, give you the exact prerequisites for your selection, and then install, configure, and validate everything step by step.

### Sharing / Repository Access

- **Public repository:** Sharing the GitHub URL directly is enough — another user's bot can read or `git clone` it with no credentials.
- **Private repository:** Another user's bot will get HTTP 404 unless the repository owner first adds the recipient as a GitHub collaborator and the recipient either provides a **read-only fine-grained GitHub PAT** (`Contents: Read` scoped to this repo only) to their bot or downloads a zip / shares `SETUP_PROMPT.md` and the needed module folder directly.

---

## Modules Overview

| Module | What It Gives You | Guide |
|---|---|---|
| **Module 1: WhatsApp Context Layer** | Always-on `whatsmeow` WhatsApp bridge on GCP (`e2-micro` VM + Cloud SQL Postgres/pgvector + Cloud Run MCP server). Lets your assistant search your WhatsApp history and optionally draft/send messages behind explicit owner approval. | [modules/context-layer/MODULE_WHATSAPP.md](modules/context-layer/MODULE_WHATSAPP.md) |
| **Module 2: Optional Email Long-Term Storage (IMAP)** | Adds IMAP email ingestion (ideal for **iCloud Mail**, Fastmail, or multi-year Postgres+pgvector archives) onto Module 1. **Gmail & Outlook users can skip this** and use Grok Bot's built-in Gmail/Outlook connector instead. | [modules/context-layer/MODULE_EMAIL.md](modules/context-layer/MODULE_EMAIL.md) |
| **Module 3: Task Manager (Google Sheets)** | A 4-tab Google Sheet system of record with a cheap fail-open hourly change gate, deterministic Python helper scripts, sent-first verification (so your bot stops nagging you about messages you already replied to), morning briefs, nightly preference learning, and recurring task templates. | [modules/task-manager/README.md](modules/task-manager/README.md) · [SHEET_SPEC.md](modules/task-manager/SHEET_SPEC.md) · [ROUTINES.md](modules/task-manager/ROUTINES.md) |
| **Module 4: Private Context & Skills Repo** | A starter template for your own private GitHub `ai-context` repo. Keeps rules, bot personas, project state, and canonical skills in Git so your assistant's memory stays accurate across sessions and multiple bots. | [modules/context-repo/README.md](modules/context-repo/README.md) |

## Recommended Add-Ons

| Add-On | Why It's Useful | Guide |
|---|---|---|
| **External Coding Agent (Antigravity / Claude Code)** | Install Google Antigravity (`agy` CLI) or Claude Code (`claude`) on your bot's machine and offload heavy multi-file coding, Terraform, and test loops to save Grok Bot tokens. | [addons/antigravity.md](addons/antigravity.md) |

---

## Repository Layout

```text
ai-shared-services/
├── README.md                  # You are here
├── SETUP_PROMPT.md            # Single entry-point setup prompt for your Grok Bot
├── .gitignore                 # Keeps secrets, tfvars, config.json, and runtime state out of Git
├── modules/
│   ├── context-layer/         # Modules 1 & 2: Go MCP server, WhatsApp bridge, IMAP ingest, Terraform
│   ├── task-manager/          # Module 3: Sheet spec, routines, playbooks, Python helpers, skills
│   └── context-repo/          # Module 4: Private GitHub context & thin-skills starter template
└── addons/
    └── antigravity.md         # Recommended add-on: external coding agent setup
```

---

## Good to Know Up Front

- **No secrets or personal data live in this repo.** Every runtime config (`config.json`, `skip_list.json`, `terraform.tfvars`, bearer tokens) is created locally during setup and git-ignored.
- **First-time setup is token-intensive** (especially if deploying GCP infrastructure + all modules in one go). Pairing your bot with the [External Coding Agent add-on](addons/antigravity.md) helps keep token usage low.
- **History backfills take time:** Initial WhatsApp linked-device sync and multi-year IMAP email ingestion can take **several hours to several days** to finish indexing and embedding cleanly in the background.
- **Safety by default:** Outbound email and WhatsApp sending are **disabled by default** in Module 1/2, and even when enabled, every outbound message requires your explicit chat approval of the exact rendered draft.
