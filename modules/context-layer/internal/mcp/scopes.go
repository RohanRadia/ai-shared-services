package mcp

import (
	"slices"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// Per-client tool scopes (VL-00, Security Reviewer SA-001). Default deny: a client may
// call only the tools in its registry entry's `tools` list, and sync_now only
// for sources in `sync_sources`. Enforcement is in trusted server code
// (protect() and the SDK receiving middleware), never in the client.

// Tool classes. The classes are disjoint; a new tool belongs to exactly one,
// and internal/fit fails until it is listed.
var (
	// MailTools reach mail, WhatsApp, calendar and contacts content.
	MailTools = []string{"search", "get_thread", "list_recent", "get_document", "resolve_person", "changes_since", "sent_check"}
	// NotesTools read the notes corpus.
	NotesTools = []string{"search_notes", "get_note_meta"}
	// ReconcileTools drive the reconcile loop.
	ReconcileTools = []string{"list_reconcile_proposals", "record_reconcile_decision", "request_reconcile"}
	// TaskTools read and write tasks.
	TaskTools = []string{"list_tasks", "create_task", "update_task"}
	// OpsTools report on or trigger syncing.
	OpsTools = []string{"source_health", "sync_now"}

	// DraftTools (MS-02) create and read the caller's own drafts. A drafting bot
	// holds these; it can never approve. Only the primary-bot-drafter template
	// grants draft_whatsapp_message, never the reaction tool (SA-RPT-124); every
	// other template omits both WhatsApp tools.
	DraftTools = []string{"draft_whatsapp_message", "draft_whatsapp_reaction", "draft_email", "list_drafts", "get_draft", "cancel_draft"}
	// ApproveTools (MS-02) approve or reject a draft. the owner's owner token only,
	// in a non-agent client (cmd/ctx-approve). An entry that carries any of
	// these may carry nothing else (see sendViolation).
	ApproveTools = []string{"approve_draft", "reject_draft", "get_draft_for_approval"}
	// OwnerWordsTools (BUI-28 r6, SA-RPT-122) records the owner's in-chat approval
	// words on the primary bot's dedicated drafter token only (AshOwnerClient). Kept separate
	// from ApproveTools so approve_draft / reject_draft / get_draft_for_approval
	// stay default-deny for every client.
	OwnerWordsTools = []string{"approve_with_owner_words"}
	// AuditTools (MS-02) read the send audit: codes, ids and hashes. Owner and
	// Security Reviewer tokens only; a drafting bot must not read it (the content hash
	// of a short message to a known recipient is guessable offline).
	AuditTools = []string{"list_send_audit"}
	// MediaTools (MS-06/07) are a stub: no tool is registered and a registry
	// entry that lists one loads as default-deny until that task lands.
	MediaTools = []string{"get_media", "list_media"}
)

// Token lifetimes (C-03, v2.2 section 1).
const (
	maxDraftAuditLife = 90 * 24 * time.Hour
	maxApproveLife    = 30 * 24 * time.Hour
)

// Template names.
const (
	TemplateGrokbotBox   = "grokbot-box"
	TemplateClaudeCode   = "claude-code"
	TemplateBoxReconcile = "box-reconcile"
	// MS-02. There is no template that approves for a bot: the only approver
	// template is the owner's, and the drafter template cannot approve.
	// BUI-28 r6 (SA-RPT-122): AshOwnerClient / TemplateAshOwnerDrafter is the
	// one exception chosen by the owner for in-chat owner-words approval.
	TemplateGrokbotDrafter  = "grokbot-drafter"
	TemplateAshOwnerDrafter = "primary-bot-drafter"
	TemplateOwnerApprover   = "owner-approver"
	TemplateOwnerAudit      = "owner-audit"
	TemplateExisting        = "existing"
	notesSyncSourceNotes    = "notes"

	// AshOwnerClient is the sole registry name permitted to hold
	// OwnerWordsTools (approve_with_owner_words). It matches the SQL actor check
	// in migration 060.
	AshOwnerClient = TemplateAshOwnerDrafter
)

// ExistingTools is the non-send, non-notes tool set (MailTools + TaskTools +
// OpsTools): the migration template for named clients that predate scopes. The
// legacy token gets none of them.
func ExistingTools() []string {
	out := slices.Concat(MailTools, TaskTools, OpsTools)
	slices.Sort(out)
	return out
}

// ClassifiedTools is every tool name some class knows about.
func ClassifiedTools() []string {
	return slices.Concat(MailTools, NotesTools, ReconcileTools, TaskTools, OpsTools, DraftTools, ApproveTools, OwnerWordsTools, AuditTools, MediaTools)
}

// IsSendTool reports whether a tool belongs to a send-side class (draft,
// approve, owner-words, audit or media).
func IsSendTool(name string) bool {
	return slices.Contains(DraftTools, name) || slices.Contains(ApproveTools, name) ||
		slices.Contains(OwnerWordsTools, name) || slices.Contains(AuditTools, name) || slices.Contains(MediaTools, name)
}

// DraftTemplateTools is the drafter template: email drafting only. The WhatsApp
// draft tools stay out until MS-04 enables them.
func DraftTemplateTools() []string {
	return []string{"draft_email", "list_drafts", "get_draft", "cancel_draft"}
}

// AshOwnerDrafterTools is the primary-bot-drafter template: the email draft tools
// plus draft_whatsapp_message and approve_with_owner_words (BUI-28 r6 /
// SA-RPT-122, aligned with the live registry row under SA-RPT-124). It never
// grants draft_whatsapp_reaction or any ApproveTools entry.
func AshOwnerDrafterTools() []string {
	return slices.Concat(DraftTemplateTools(), []string{"draft_whatsapp_message"}, OwnerWordsTools)
}

// IsRestrictedTool reports whether a tool is notes- or reconcile-class. A
// client holding one needs a short-lived token (the 90-day rule).
func IsRestrictedTool(name string) bool {
	return slices.Contains(NotesTools, name) || slices.Contains(ReconcileTools, name)
}

// Scope is a template: the tools and sync_now sources a client gets.
type Scope struct {
	Tools       []string
	SyncSources []string
}

// Templates returns the named scope templates. Only the notes and reconcile
// templates may carry NotesTools or ReconcileTools, and none of them carries
// a MailTools entry.
func Templates() map[string]Scope {
	// Architect VL-03: notes tokens can reach ONLY search_notes. get_note_meta
	// remains a grantable NotesTools entry but is not in the default
	// template. sync_now is likewise not granted by default; SyncSources
	// stays [notes] so a separately granted sync_now can still target it.
	notes := Scope{
		Tools: []string{"search_notes"},
		// sync_now(reconcile) is deliberately absent (Security Reviewer via Architect, 24 Nov
		// 2026): reconcile runs on the weekly schedule only.
		SyncSources: []string{notesSyncSourceNotes},
	}
	return map[string]Scope{
		TemplateGrokbotBox:   notes,
		TemplateClaudeCode:   notes,
		TemplateBoxReconcile: {Tools: []string{"list_reconcile_proposals", "record_reconcile_decision", "request_reconcile"}},
		TemplateExisting:     {Tools: ExistingTools(), SyncSources: slices.Clone(store.SyncSources)},
		// MS-02: exactly these three, nothing combined (FF-MS-01).
		TemplateGrokbotDrafter: {Tools: DraftTemplateTools()},
		TemplateOwnerApprover:  {Tools: slices.Clone(ApproveTools)},
		TemplateOwnerAudit:     {Tools: slices.Clone(AuditTools)},
		// BUI-28 r6 (SA-RPT-122): the primary bot's dedicated drafter + owner-words template.
		TemplateAshOwnerDrafter: {Tools: AshOwnerDrafterTools()},
	}
}

// legacyScope is the scope of the legacy MCP_AUTH_TOKEN (client "legacy"):
// deny-all, no tools and no sync sources (Security Reviewer SA-RPT-20261124-07 C1).
// The token still authenticates, so a call is audited and refused rather than
// looking like a bad token. Use a named registry token instead.
func legacyScope() Scope {
	return Scope{}
}
