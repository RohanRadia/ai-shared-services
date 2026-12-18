# ADR-0002: Authenticate the MCP Server with a Bearer Token on a Publicly Invokable Cloud Run Service

Status: proposed for v0; Security Reviewer owns the security decision; may be superseded by PR #2
Date: 2026-11-22

Context and problem: The assistant is outside this repository and may not be a Google identity. PR #1 grants `roles/run.invoker` to `allUsers` on `context-mcp` (confirmed live) and checks a static bearer token in `internal/mcp/server.go`. `/healthz` and `/readyz` are unauthenticated. Security Reviewer's TB2 notes: no rate limit and no per-client audit in PR #1; eight read tools plus `create_task` and `update_task`; returned mail and chat content is untrusted. PR #2 (under Security Reviewer's review) claims per-token hashes, rate limits, and body-size limits. The question is what the v0 exposure is until Security Reviewer decides.

Decision drivers: Reachability for generic MCP clients. Security (Security Reviewer's call). Cost (no extra identity product). Operability (rotation).

Considered options:
- Option A: Public invoker + static bearer (PR #1).
- Option B: Google-authenticated invoker (IAP or ID token).
- Option C: Private ingress plus a tunnel.
- Option D: Token registry and rate limits on the public edge (PR #2's claim).

Decision: This architecture record documents Option A as the v0 state and the reason for it: generic MCP client reachability with scale-to-zero. It does not accept the residual risk. Security Reviewer decides whether Option A may carry real mail before PR #2, and whether PR #2's Option D or a move to Option B or C supersedes this ADR.

Consequences:
- Good: Works with any bearer-capable client. No extra cost.
- Bad: The token is the whole access control in PR #1.
- Neutral / follow-ups: Separate the send-path token later. Write a supersession ADR when PR #2 merges.

Confirmation: `/mcp` without a valid token returns 401. A rotation drill is done once. Security Reviewer's written opinion is linked here.

Links: Baseline review §9.1 (TB2); `internal/mcp/server.go`; `infra/terraform/run.tf`; PR #2.
