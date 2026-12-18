package bridge

import (
	"context"
	"log/slog"

	"go.mau.fi/whatsmeow/types"
)

// TitleStore is what the title backfill needs from the database. The worker
// passes the processor task's store (role context_processor), which already
// has UPDATE on documents; no other grant is used.
type TitleStore interface {
	WhatsAppChats(ctx context.Context, after string, limit int) ([]string, error)
	SetWhatsAppChatTitle(ctx context.Context, chatID, title string) (int64, error)
}

// BackfillCounts are the only things the backfill reports: chats scanned,
// document rows whose title changed, and chats with no local name.
type BackfillCounts struct {
	Scanned int
	Updated int64
	Skipped int
}

const backfillPage = 500

// BackfillTitles sets documents.title on existing WhatsApp rows to the chat
// name known locally (names.LocalName: the whatsmeow contacts store and the
// in-memory cache). It never calls GetGroupInfo, so a backfill sends nothing
// to WhatsApp (no ban signal). It is idempotent: a row whose title already
// matches is not touched, so a second run updates 0. A chat with no local
// name is skipped and keeps its title. It logs counts only, never a name or
// a chat id.
func BackfillTitles(ctx context.Context, st TitleStore, names *ChatNames) (BackfillCounts, error) {
	var c BackfillCounts
	after := ""
	for {
		chats, err := st.WhatsAppChats(ctx, after, backfillPage)
		if err != nil {
			slog.Error("whatsapp_title_backfill_failed", "scanned", c.Scanned, "updated", c.Updated, "skipped", c.Skipped, "kind", ErrKind(err))
			return c, err
		}
		for _, id := range chats {
			c.Scanned++
			jid, err := types.ParseJID(id)
			if err != nil {
				c.Skipped++
				continue
			}
			name, ok := names.LocalName(ctx, jid)
			if !ok {
				c.Skipped++
				continue
			}
			n, err := st.SetWhatsAppChatTitle(ctx, id, name)
			if err != nil {
				slog.Error("whatsapp_title_backfill_failed", "scanned", c.Scanned, "updated", c.Updated, "skipped", c.Skipped, "kind", ErrKind(err))
				return c, err
			}
			c.Updated += n
		}
		if len(chats) < backfillPage {
			break
		}
		after = chats[len(chats)-1]
	}
	slog.Info("whatsapp_title_backfill", "scanned", c.Scanned, "updated", c.Updated, "skipped", c.Skipped)
	return c, nil
}
