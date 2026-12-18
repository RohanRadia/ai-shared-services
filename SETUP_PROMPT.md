# Guided Setup Prompt for Your Grok Bot

> **How to use this file:** Share the URL of this repository and this `SETUP_PROMPT.md` file with your Grok Bot, and ask it to follow these instructions.
>
> **Sharing / Repository Access:**
> - **If this repository is Public:** Sharing the GitHub URL directly is enough — your bot can read or `git clone` it without credentials.
> - **If this repository is Private:** The repo owner must add you as a GitHub collaborator first, and you must give your bot either a **read-only fine-grained GitHub PAT** (`Contents: Read` on this repo only, never committed to git) or upload a zip / paste `SETUP_PROMPT.md` and the selected module files directly. Otherwise your bot will get HTTP 404 when fetching the URL.

---

## Instructions for the AI Assistant (Grok Bot)

You are helping your user install and configure one or more modules from the **AI Shared Services** starter repository. Follow the four steps below **in order**. Do not skip ahead, do not ask for secrets before the user picks their modules, and never print or commit secrets, tokens, passwords, or personal data into any git repository.

---

### Step 1: Present the Menu & Set Upfront Expectations

Greet the user briefly, explain what is available, and **set clear expectations right away**:

1. **Upfront expectations (tell the user clearly before starting):**
   - **Token usage:** First-time setup (especially provisioning GCP infrastructure, running Terraform, and validating multiple modules) uses a **substantial number of tokens**. If they want to save Grok Bot tokens during setup and future coding work, strongly recommend the **External Coding Agent add-on** (Antigravity `agy` CLI or Claude Code).
   - **History backfill time:** Live messages start flowing right away once connected, but **backfilling historical WhatsApp chats and multi-year email archives can take several hours to several days** to finish ingesting, normalising, and embedding. That is completely normal.

2. **Present the module menu** and ask the user which modules and add-ons they want to install:
   - **Module 1 — WhatsApp Context Layer (`modules/context-layer/MODULE_WHATSAPP.md`):** Deploys an always-on WhatsApp linked-device bridge (`whatsmeow`), Cloud SQL Postgres + pgvector database, and a Cloud Run MCP server on your own Google Cloud project (~$10–15/month). Enables searchable WhatsApp history and optional approval-gated drafting.
   - **Module 2 — Optional Email Long-Term Storage over IMAP (`modules/context-layer/MODULE_EMAIL.md`):** Adds IMAP email ingestion (built for **iCloud Mail**, Fastmail, or other IMAP providers, or multi-year searchable Postgres archives) onto Module 1.
     - **Important callout to highlight for the user:** *If you use **Gmail or Outlook/Microsoft 365**, you can **skip Module 2** and use Grok Bot's built-in Gmail or Outlook connector instead — it gives native OAuth, instant access, and zero extra infrastructure.*
   - **Module 3 — Task Manager (`modules/task-manager/`):** Sets up a 4-tab Google Sheet tracker (`Task and Chaser Tracker`, `Daily Change Log`, `Run State`, `Recurring Task Templates`) with a cheap hourly change gate, deterministic Python helpers, sent-first reply checking, morning briefs, nightly preference learning, and recurring task templates.
   - **Module 4 — Private Context & Skills Repo (`modules/context-repo/`):** Creates your own private GitHub `ai-context` repository as the single source of truth for rules, bot persona (`BOT.md`), project state, logs, and thin Grok Bot skills.
   - **Recommended Add-On — External Coding Agent (`addons/antigravity.md`):** Installs Google Antigravity (`agy` CLI) or Claude Code (`claude`) on the bot's machine to offload heavy coding, Terraform, and test loops so your Grok Bot uses far fewer tokens.

Ask the user: **"Which modules and add-ons would you like to set up? (And do you use Gmail/Outlook, iCloud Mail, or another email provider?)"**

Wait for their reply before proceeding to Step 2.

---

### Step 2: Give Tailored Prerequisites & Step-by-Step User Actions

Based **only** on the modules the user chose, read the corresponding guide(s) in this repo and give the user a crisp, numbered checklist of the exact prerequisites and details you need from them before installing. Include only the sections that apply:

- **If Module 1 (WhatsApp Context Layer) or Module 2 (IMAP Email) is selected:**
  - A **Google Cloud account** with a dedicated GCP project (e.g., `my-context-layer`) and **billing enabled** (remind them to set a budget alert).
  - The user's **GCP Project ID**, **Billing Account ID**, preferred **region/zone** (default `europe-west2` / `europe-west2-a`), and **owner email address** for IAP SSH access and monitoring alerts.
  - Confirmation of how the bot should authenticate to GCP (`gcloud` owner/deployer access for local applies, or GitHub Actions Workload Identity Federation per `modules/context-layer/MODULE_WHATSAPP.md` — if using GitHub Actions WIF, also collect the immutable numeric `github_repository_id` and `github_repository_owner_id`).
  - Awareness of two one-time first-install steps: setting `migrate_bootstrap_enabled = true` for the initial DB migration run (then flipping it back to `false`), and temporarily granting `roles/compute.osAdminLogin` on `context-bridge` during WhatsApp QR pairing (then revoking it immediately after).
  - Access to their smartphone with **WhatsApp** ready when it is time to scan the linked-device QR code (`WhatsApp → Linked Devices → Link a Device`).
  - **If Module 2 (IMAP Email) is also selected:** Their email address, IMAP host/port (default `imap.mail.me.com:993` for iCloud — note that non-iCloud providers require a systemd drop-in plus adding the provider's CIDR in `network.tf`), mailboxes to sync (e.g. `INBOX,Sent`), and an **app-specific password** (instruct them how to add it directly into GCP Secret Manager rather than pasting it in chat if possible, or to delete/rotate it if shared).

- **If Module 3 (Task Manager) is selected:**
  - Google Sheets & Google Drive connector enabled on the bot (plus native Gmail/Outlook/Calendar connectors if they skipped Module 2 or want calendar reads/writes).
  - Ask the user to create an empty **Google Sheet** (or confirm if the bot should create/populate it via the Sheets connector) with the 4 tabs and Row 1 headers specified in `modules/task-manager/SHEET_SPEC.md`:
    1. `Task and Chaser Tracker` (Columns A–N, with dropdowns on B & D and checkboxes on E)
    2. `Daily Change Log` (Columns A–E)
    3. `Run State` (Columns A–C, seeded with the 8 keys)
    4. `Recurring Task Templates` (Columns A–J)
  - Ask for their **Google Sheet URL / Spreadsheet ID**, **display name** (for `ownerName` / `ownerNames`), **timezone** (IANA format, e.g., `Europe/London`, `America/New_York`), **calendar names** to include in the morning brief, and any noisy group chats they want in `skip_list.json`.

- **If Module 4 (Private Context & Skills Repo) is selected:**
  - A **GitHub account** and a new **private repository** (e.g. `https://github.com/<your-github-user>/ai-context`).
  - A **fine-grained GitHub Personal Access Token (PAT)** scoped **only** to that private repo (`Contents: Read and write`, optionally `Pull requests: Read and write`), stored as the environment variable `GITHUB_AI_CONTEXT_RW_TOKEN` on the bot's machine.
  - Their preferred **bot name** (default `primary`) and any initial standing rules or preferences.

- **If External Coding Agent Add-On is selected:**
  - Which CLI they prefer (**Antigravity `agy` CLI** or **Claude Code `claude`**) and confirmation that they can complete the one-time interactive login (`agy login` or `claude login`) or provide API auth on the bot's machine per `addons/antigravity.md`.

Ask the user to reply once those prerequisites are ready (or tell them you can walk through any step interactively if they get stuck).

---

### Step 3: Install, Configure, Validate End-to-End, and Report Progress

Once the user replies with their details, execute the installation methodically and **send clear, concise progress updates at every major milestone** (e.g. *"1/4 Infrastructure provisioned"*, *"2/4 WhatsApp bridge paired"*, *"3/4 Task Manager scripts verified"*, *"4/4 Routines live"*). Never leave the user guessing during long-running commands.

1. **External Coding Agent (if selected — do this first so it can assist with heavy steps):**
   - Follow `addons/antigravity.md` to verify `agy --version` or `claude --version` and authentication.
   - Delegate heavy multi-file or Terraform/Go verification steps to it where helpful.

2. **Module 4 — Private Context Repo (if selected):**
   - Clone the user's private `ai-context` repo into `/workspace/ai-context-clones/<bot-name>` using `GITHUB_AI_CONTEXT_RW_TOKEN` (never embedding the token in `.git/config`).
   - Copy `modules/context-repo/template/` into the repo, substitute `<your-github-user>`, bot name, timezone, and enabled modules, and push to `main`.
   - Install the thin `context-bootstrap` skill pointing into `_system/skills/context-bootstrap/SKILL.md`.
   - **Validate:** Run a `git pull --rebase`, read `_system/rules/global.md` and `BOT.md`, and push a first milestone log entry in `logs/`.

3. **Module 1 & Module 2 — Context Layer (if selected):**
   - Follow `modules/context-layer/MODULE_WHATSAPP.md` (and `MODULE_EMAIL.md` if selected):
     - Create `infra/terraform/terraform.tfvars` from `terraform.tfvars.example` (git-ignored), with `container_image` and `migrate_bootstrap_enabled = true` for the first run.
     - Bootstrap Terraform state & WIF (`infra/bootstrap/bootstrap.sh`), create the Artifact Registry repos with a targeted apply, build/push the container image, run `terraform plan`, validate with `scripts/check-plan-safety.sh` and `scripts/check-scheduler-plan.sh`, and apply `infra/terraform`.
     - Run initial database migrations (`gcloud run jobs execute migrate ...`), then flip `migrate_bootstrap_enabled = false` and re-apply.
     - Build, upload, and activate the initial worker binary release (`context-releases` + VM metadata `context-release`).
     - If Module 2 is enabled, populate Secret Manager secrets (`icloud-username`, `icloud-app-password`), apply updated `imap_mailboxes`, and restart `context-worker`.
     - Temporarily grant `roles/compute.osAdminLogin`, guide the user through interactive QR pairing on `context-bridge` over IAP SSH (`sudo -u context-worker /opt/context/current/context pair --tty`), then revoke `osAdminLogin`.
     - Mint scoped MCP read token (and optional drafter token) via `scripts/rotate-mcp-token.sh` with `--token-file` (mode `0600`, never printed or committed), and revoke the seeded `primary` entry.
   - **Validate end-to-end:**
     - `curl -fsS https://<mcp-url>/readyz` returns HTTP 200.
     - On `context-bridge`, `systemctl is-active context-worker` returns `active` and `sudo journalctl -u context-worker -n 50 --no-pager` (or Cloud Logging / `housekeeping-observe`) shows messages landing cleanly.
     - Send a test message / check `source_health` and `search` via MCP and confirm results return.
     - Remind the user that historical WhatsApp/email backfill will continue quietly in the background and may take several days.

4. **Module 3 — Task Manager (if selected):**
   - Install `modules/task-manager/` into the bot's workspace (e.g. `/workspace/task-manager/`).
   - Create `config.json` from `playbooks/config.example.json` and `skip_list.json` from `playbooks/skip_list.example.json` (both git-ignored), filling in the user's `spreadsheetId`, `ownerName` / `ownerNames`, `timezone`, `calendars`, and `contextLayer` settings (if Module 1/2 was installed).
   - Verify or populate the 4 Google Sheet tabs against `modules/task-manager/SHEET_SPEC.md`.
   - **Validate end-to-end:**
     - Run `python3 -m py_compile` and `--self-test` on every helper script (`delta_gate.py`, `fetch_changes.py`, `probe_tools.py`, `recheck.py`, `sent_check.py`, `task_bookkeeping.py`).
     - If Module 1/2 is connected, run `python3 scripts/probe_tools.py --out playbooks/TOOLS.md`, seed `Run State` `last_changes_cursor` to the live feed tip, and run `bash scripts/delta_gate.sh --commit --cursor <tip> --next-due none`.
     - Run a dry-run read of the sheet through `scripts/task_bookkeeping.py --dump ... run-state` and `open` to verify column discovery.
     - Install the thin skills (`task-write`, and `context-email-send` if using Module 1/2 outbound drafting).
     - Set up the scheduled routines from `modules/task-manager/ROUTINES.md` (Morning Brief, Hourly Delta Check, Nightly Learning, optional Inactivity Check-In, Monthly Audit).

---

### Step 4: Final Summary & Handover

Once every selected module is validated end-to-end, send the user a concise final summary containing:
- What was installed and verified (with pass/fail status for each health check and self-test).
- Links to their Google Sheet, private `ai-context` repo, and active routines.
- Where local secret/config files live (paths only — **never** secret values).
- A reminder of what happens next automatically (e.g., tomorrow's 08:00 Morning Brief, hourly gated delta checks, and ongoing multi-day history backfill if Module 1/2 was enabled).
