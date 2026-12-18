package identityjoin

import (
	"context"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// AC14 / C-00a-5 (runtime half of FF-MS-06): through ingest, join, refusal,
// backfill, owner un-merge and confirm, purge and the error paths, nothing the
// code logs or returns as an error holds a JID, an E.164 number, a push name
// or an address-book name. (internal/fit scans the source for the static half.)
func TestAC14NoIdentifiersInLogsOrErrors(t *testing.T) {
	ctx := context.Background()
	logs := testutil.CaptureLogs(t)
	e := newEnv(t)
	secrets := []string{"15550100001", "15550100002", "15550100003", "100000000000001", "100000000000009",
		"+15550100001", "ally-push-name", "Address Book Zed", "Alice Example"}
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}

	e.aliceContact()
	m := groupMsg(lidA, "", jidAlice, "ally-push-name")
	m.SenderContactName = "Address Book Zed"
	e.wa(m)
	e.wa(groupMsg(lidB, jidBob, jidCara, "ally-push-name")) // conflict
	e.wa(groupMsg("07700900001@s.whatsapp.net", "", "", "ally-push-name"))
	e.drain(e.p)
	_, err := e.proc.BackfillSenderJoins(ctx, false)
	note(err)
	_, err = e.proc.BackfillSenderJoins(ctx, true)
	note(err)

	_, err = e.own.ConfirmIdentity(ctx, "whatsapp_lid", "999999999999999@lid")
	note(err)
	_, err = e.own.ConfirmIdentity(ctx, "phone", phoneAlice)
	note(err)
	note(e.own.ConfirmIdentityByID(ctx, uuid.New()))
	_, err = e.own.UnmergePeople(ctx, uuid.New())
	note(err)
	ms, err := e.own.ListMerges(ctx, true, 10)
	note(err)
	for _, mm := range ms {
		_, err = e.own.UnmergePeople(ctx, mm.ID)
		note(err)
		_, err = e.own.UnmergePeople(ctx, mm.ID) // already undone
		note(err)
	}
	_, err = e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp", Apply: true})
	note(err)

	ses := e.mcpSession(t)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"get_thread", map[string]any{"thread_id": "wa:00000000000000000000000000000000"}},
		{"get_document", map[string]any{"id": uuid.NewString()}},
		{"get_document", map[string]any{"id": jidAlice}},
		{"resolve_person", map[string]any{"kind": "whatsapp_lid", "value": "999999999999999@lid"}},
	} {
		res, err := ses.CallTool(ctx, &mcpsdk.CallToolParams{Name: c.tool, Arguments: c.args})
		note(err)
		if err == nil && res != nil && len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok && res.IsError {
				errs = append(errs, tc.Text)
			}
		}
	}

	all := logs.String() + "\n" + strings.Join(errs, "\n")
	testutil.AssertNoIdentifiers(t, "logs and errors", all, secrets...)
	if len(errs) == 0 {
		t.Fatal("no error paths were exercised")
	}
}
