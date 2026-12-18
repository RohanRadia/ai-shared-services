// Package outboxfit holds the end-to-end tests for the MS-01 outbox and
// send_audit schemas (migration 025). It has no production code. The tests run
// against real Postgres through testutil and open the same limited roles the
// services use. Nothing here sends a message: there is no provider client, the
// kill switch starts disabled, and all addresses and bodies are fake.
package outboxfit
