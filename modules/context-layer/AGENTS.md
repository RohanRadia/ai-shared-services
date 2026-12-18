# Agent Guide — Context Layer Module

This directory contains the Go services, SQL migrations, and Terraform infrastructure for the Personal Context Layer (Module 1: WhatsApp Connector, Module 2: optional IMAP Email Long-Term Storage). `GEMINI.md` is a symlink to this file.

## Engineering Rules
- Keep all configuration parameterized via environment variables and Terraform variables; never hardcode personal names, emails, phone numbers, GCP project IDs, or billing IDs.
- Keep migrations forward-only, cleanly ordered, and runnable from scratch against PostgreSQL (`001` through `068`).
- Run `go build ./...`, `go vet ./...`, and `go test -p 1 -count=1 ./...` after changes.
- **Hard rule — no send without owner per-message approval.** No message is sent as the owner without explicit per-message approval (an Option R card tap, passkey assertion, or verified owner words bound to the draft hash).

## Option C invariants

- **Always-on worker VM:** One `e2-micro` GCE VM in `europe-west2` (see `ADR-0005`) running the sandboxed `context-worker` systemd unit. The worker runs the WhatsApp bridge, optional IMAP IDLE / DAV sync, and the `processor`.
- **Network and egress:** Cloud SQL uses a private IP with `sslmode=require`. By default `use_cloud_nat` is false (ephemeral public IPv4 on the VM plus Direct VPC NAT for Cloud Run); setting `use_cloud_nat` true routes the subnet through Cloud NAT. The worker exposes **no non-loopback listener** (health is loopback-only).
- **Credentials and secrets:** **No credential in an env file, unit file, instance metadata or log.** Secrets live in Secret Manager and are fetched in memory via the VM service account; placeholder secret versions use `ignore_changes` in Terraform so manual rotations are never overwritten.
- **Releases and pairing:** Releases are installed by a root oneshot timer after verifying the artefact's `SHA-256` digest. WhatsApp device pairing is run interactively on the VM with `context pair` on the persistent disk.
- **Monitoring:** The GCP `Ops Agent` runs in metrics-only mode (no log shipping of message contents).

## Spend Cap & Kill Switch

- The Cloud Billing budget kill switch is controlled by `manage_billing_cap` (adopting/managing the budget, Pub/Sub topic, and billing-cap Cloud Function) and `billing_cap_action` (staged action when the hard spend cap is reached).

## Outbound Approval & Safety Invariants

- **MS-02 drafting and approval:** Draft tools enforce risk classification and fail closed with `class_a_gate_closed` while the class A gate is closed. `ctx-approve` is a human-run CLI binary and is never shipped to Cloud Run or the worker VM.
- **Token approval retired (BUI-28 M3, migration 058):** Token-based approval (`approve_draft` / `outbox_approve_token`) is permanently disabled and loaded as default-deny. Post-send email notices are governed by `outbox.notice_policy` (migration 059).
- **Owner-words approval (BUI-28, SA-RPT-122):** Scoped MCP clients such as `primary-bot-drafter` holding `OwnerWordsTools` may call `approve_with_owner_words` when quoting verbatim owner approval bound to the draft.
- **BUI-34 WhatsApp safety and resolution:** Migration `068` and `internal/mcp/wa_resolve.go` enforce recipient resolution, duplicate-send protection (`wa_duplicate_window_minutes`), and broadcast-body controls (`broadcast_body`).
