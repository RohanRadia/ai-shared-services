package imap

import (
	"context"
	"log/slog"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
)

// MS-11c: mailbox sync. Moves and deletes in iCloud are reflected in
// email_locations by comparing, per allowlisted folder, the server's current UID
// set with our live locations for that folder and UIDVALIDITY. It uses only
// EXAMINE, UID SEARCH (ALL and HEADER Message-ID) and nothing that depends on
// CONDSTORE, QRESYNC or FLAGS. Nothing is written to the mailbox. It runs only
// when Source.Sync is set (IMAP_MAILBOX_SYNC_ENABLED, default off).
//
// Fail closed: a UIDVALIDITY change, a folder that is absent or could not be
// read in full, a UID count that disagrees with the server's message count, or
// a mass vanish stamps nothing deleted. Nothing is hard-deleted here: a deleted
// location is kept for two years (store.PurgeDeletedMail).

// Mass-vanish limits. More than MassVanishMax candidates in one folder, or at
// least MassVanishMinPct percent of a folder's live locations (with at least 3
// candidates), or an empty server folder where at least 3 live rows vanished, is treated
// as a fault, not as the owner deleting mail: nothing is marked, the source goes
// degraded, and a person looks at it.
const (
	MassVanishMax    = 25
	massVanishMinN   = 3
	MassVanishMinPct = 25
)

// MailboxSync is the store side of the sync (satisfied by *store.Store).
type MailboxSync interface {
	LiveLocationsInFolder(ctx context.Context, folder string, uidValidity uint32) ([]store.LiveLocation, error)
	OtherLiveLocation(ctx context.Context, id int64) (bool, error)
	CloseLocation(ctx context.Context, id int64, reason string) (bool, error)
}

// BindMailboxSync turns the sync on for src. Call it only when
// IMAP_MAILBOX_SYNC_ENABLED is true.
func BindMailboxSync(src *Source, st MailboxSync) { src.Sync = st }

// folderSnap is the server's complete UID set for one folder at one UIDVALIDITY.
type folderSnap struct {
	uidValidity uint32
	uids        map[uint32]bool
}

// snapshotFolder reads the full UID set of the selected folder. ok is false when
// the set cannot be trusted as complete (search failed, or its size disagrees
// with the EXAMINE message count).
func snapshotFolder(c *client.Client, box string, lb *labeler, status *goimap.MailboxStatus) (folderSnap, bool) {
	uids, err := c.UidSearch(goimap.NewSearchCriteria())
	if err != nil {
		slog.Warn("imap sync: uid set unavailable; folder not synced", "folder", lb.of(box), "err", lb.scrub("search", box, err))
		return folderSnap{}, false
	}
	set := make(map[uint32]bool, len(uids))
	for _, u := range uids {
		set[u] = true
	}
	if uint32(len(set)) != status.Messages {
		slog.Warn("imap sync: uid count disagrees with message count; folder not synced",
			"folder", lb.of(box), "uids", len(set), "exists", status.Messages)
		return folderSnap{}, false
	}
	return folderSnap{uidValidity: status.UidValidity, uids: set}, true
}

// massVanish reports whether candidates of live is too many to believe.
func massVanish(candidates, live, serverCount int) bool {
	switch {
	case candidates == 0:
		return false
	case serverCount == 0 && candidates >= massVanishMinN:
		return true
	case candidates > MassVanishMax:
		return true
	case candidates >= massVanishMinN && candidates*100 >= live*MassVanishMinPct:
		return true
	}
	return false
}

// SyncResult is the count-only outcome of one reconcile.
type SyncResult struct{ Moved, Deleted, Held, Paused int }

// reconcile compares each snapshot with the live locations and closes the ones
// that moved or were deleted. boxes is the allowlist of this pull.
func (s *Source) reconcile(ctx context.Context, c *client.Client, boxes []string, lb *labeler, snaps map[string]folderSnap) SyncResult {
	var res SyncResult
	for _, box := range boxes {
		snap, ok := snaps[box]
		if !ok {
			continue // not read in full (or missing): nothing is decided for it
		}
		live, err := s.Sync.LiveLocationsInFolder(ctx, box, snap.uidValidity)
		if err != nil {
			slog.Warn("imap sync: live locations unavailable", "folder", lb.of(box), "err", err)
			continue
		}
		var cands []store.LiveLocation
		for _, l := range live {
			if !snap.uids[l.UID] {
				cands = append(cands, l)
			}
		}
		if len(cands) == 0 {
			continue
		}
		if massVanish(len(cands), len(live), len(snap.uids)) {
			slog.Warn("imap sync: mass vanish; nothing marked", "folder", lb.of(box), "candidates", len(cands), "live", len(live))
			ingest.Degrade(ctx, "mailbox sync paused: mass vanish in "+lb.of(box))
			res.Paused++
			continue
		}
		moved, deleted, held := s.classify(ctx, c, box, boxes, lb, snaps, cands)
		res.Moved += moved
		res.Deleted += deleted
		res.Held += held
	}
	if res.Moved+res.Deleted+res.Held > 0 {
		slog.Info("imap sync", "moved", res.Moved, "deleted", res.Deleted, "held", res.Held)
	}
	return res
}

// classify decides each candidate of one folder. A candidate is deleted only
// when every other allowlisted folder was searched successfully by Message-ID
// and none has it. A candidate with no Message-ID cannot be matched and is held.
func (s *Source) classify(ctx context.Context, c *client.Client, box string, boxes []string, lb *labeler, snaps map[string]folderSnap, cands []store.LiveLocation) (moved, deleted, held int) {
	foundElsewhere := make([]bool, len(cands))
	complete := true
	for _, other := range boxes {
		if other == box {
			continue
		}
		if _, ok := snaps[other]; !ok {
			complete = false // an allowlisted folder we could not read: it might hold the message
			continue
		}
		if _, err := c.Select(other, true); err != nil {
			slog.Warn("imap sync: folder not searched", "folder", lb.of(other), "err", lb.scrub("select", other, err))
			complete = false
			continue
		}
		for i, cand := range cands {
			if cand.MessageID == "" || foundElsewhere[i] {
				continue
			}
			crit := goimap.NewSearchCriteria()
			crit.Header.Add("Message-ID", cand.MessageID)
			hits, err := c.UidSearch(crit)
			if err != nil {
				slog.Warn("imap sync: message-id search failed", "folder", lb.of(other), "err", lb.scrub("search", other, err))
				complete = false
				continue
			}
			if len(hits) > 0 {
				foundElsewhere[i] = true
			}
		}
	}
	for i, cand := range cands {
		if ctx.Err() != nil {
			return
		}
		switch {
		case cand.MessageID == "":
			held++ // no Message-ID: cannot be matched across folders (documented residual)
		case foundElsewhere[i]:
			// A move once the destination has its own live location; until it has
			// landed the source stays live and the next pull decides.
			other, err := s.Sync.OtherLiveLocation(ctx, cand.ID)
			if err != nil || !other {
				held++
				continue
			}
			if ok, err := s.Sync.CloseLocation(ctx, cand.ID, store.CloseMoved); err == nil && ok {
				moved++
			}
		case !complete:
			held++
		default:
			if ok, err := s.Sync.CloseLocation(ctx, cand.ID, store.CloseDeleted); err == nil && ok {
				deleted++
			} else if err != nil {
				slog.Warn("imap sync: close failed", "err", err)
			}
		}
	}
	return
}
