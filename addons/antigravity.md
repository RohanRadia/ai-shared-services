# Recommended Add-On: External Coding Agent (Antigravity / Claude Code)

Save Grok Bot tokens — and get faster, deeper engineering execution — by installing a dedicated local coding agent CLI such as **Google Antigravity (`agy` CLI)** or **Claude Code (`claude`)** on your bot's computer and delegating heavy coding, refactoring, infrastructure, and test loops to it.

## Why Pair Grok Bot with an External Coding Agent?

- **Token & cost efficiency:** Multi-file refactors, Terraform runs, Go/Python test suites, and debugging loops burn through chat tokens quickly when run directly inside a conversational bot. Offloading them to a dedicated coding CLI keeps your Grok Bot fast and lightweight for orchestration, messaging, and daily routines.
- **Purpose-built engineering loop:** Dedicated coding agents excel at reading whole repositories, applying structured diffs, running test suites, and iterating until builds pass.
- **Clean separation of duties:** Your Grok Bot stays the coordinator (planning, holding user context, asking for approvals, and reporting concise progress), while the coding agent executes well-scoped implementation briefs.

---

## Option A: Antigravity (`agy` CLI)

### 1. Install on the Bot's Machine

Install the Antigravity CLI following the official instructions for your OS (Linux/macOS), then verify the binary is on `PATH`:

```bash
agy --version
```

### 2. Authenticate

Sign in once interactively on the bot's machine (or configure your supported API / workspace authentication method):

```bash
agy login
```

Verify authentication works with a quick non-destructive test:

```bash
agy --help
```

### 3. Delegating Work from Your Grok Bot

Give your Grok Bot a short standing rule (in `BOT.md` or a thin skill) telling it **when** to invoke `agy` instead of editing dozens of files itself:

- **Use Grok Bot directly for:** single-file edits, reading a few lines, running helper scripts, answering questions, and managing routines.
- **Delegate to `agy` for:** multi-file code changes, Terraform/Docker/Go builds, fixing failing test suites, scaffolding new modules, or large repository cleanups.

**Recommended invocation pattern** (write a clear brief file first, then run `agy` pointed at the target workspace):

```bash
cat <<'EOF' > /tmp/coding-brief.md
Goal: Add unit tests for the new webhook parser in /workspace/my-project.
Constraints:
- Do not modify production Terraform files.
- Run `go test ./...` and report pass/fail output.
Deliverable: Summary of files changed and test results.
EOF

cd /workspace/my-project
agy -p "$(cat /tmp/coding-brief.md)" --mode auto
```

_(Check `agy --help` for the exact headless/non-interactive flags supported by your installed version.)_

---

## Option B: Claude Code (`claude` CLI)

If you prefer Anthropic's Claude Code CLI (or want a second coding agent available as fallback):

### 1. Install & Authenticate

```bash
npm install -g @anthropic-ai/claude-code
claude --version
claude login   # or export ANTHROPIC_API_KEY in the bot's environment
```

### 2. Delegating Work from Your Grok Bot

```bash
cd /workspace/my-project
claude -p "$(cat /tmp/coding-brief.md)" --allowedTools "Read,Edit,Write,Bash"
```

---

## Safety & Best Practices

1. **Scope every brief tightly:** Always specify which directories the coding agent may edit, what must **not** be touched, and which verification commands (`go test`, `pytest`, `py_compile`, `terraform plan`) must pass before finishing.
2. **Never pass raw secrets in prompts:** Keep tokens and credentials in environment variables or secret files outside the repository, and instruct the coding agent never to print or commit them.
3. **Require a diff & test summary:** Have your Grok Bot run `git status` and `git diff --stat` after the coding agent exits, confirm tests passed, and summarize the result concisely for you before committing or pushing.
4. **Use isolated branches for big changes:** Have the coding agent work on a feature branch (`git checkout -b feat/<slug>`) so you can review or roll back cleanly.
5. **Avoid nested infinite loops:** Set a sensible command timeout and tell your Grok Bot to report back to you if the coding agent hits a blocker or fails twice on the same issue.
