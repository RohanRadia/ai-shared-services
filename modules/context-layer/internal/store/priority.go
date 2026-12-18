package store

import "time"

// Priority is the claim band of a raw row. Lower is claimed first; inside a
// band the oldest landed_at goes first (migration 013).
type Priority int16

const (
	// PriorityLive: a fresh item from any source (new IDLE mail, a fresh DAV
	// change, a live WhatsApp message).
	PriorityLive Priority = 0
	// PriorityEmail: email catch-up, and the default for any other source
	// (for example plaud).
	PriorityEmail Priority = 1
	// PriorityDAV: calendar and contacts initial or full-listing backfill.
	PriorityDAV Priority = 2
	// PriorityWhatsAppHistory: the WhatsApp pairing / history-sync blob. The
	// bridge already tells live from history (path=live, path=history in its
	// logs); it lands history through bridge.LandHistory.
	PriorityWhatsAppHistory Priority = 3
)

// LiveEmailWindow is how recent an email's own date must be for it to count
// as live rather than catch-up.
const LiveEmailWindow = 6 * time.Hour

// DefaultPriority is the band for an item a connector lands. backlog is the
// connector's own statement that the item belongs to an initial or catch-up
// listing (the DAV engine sets it for a collection it has never synced).
// WhatsApp is live here; history sync passes PriorityWhatsAppHistory itself.
func DefaultPriority(source string, backlog bool, receivedAt, now time.Time) Priority {
	switch source {
	case "whatsapp":
		return PriorityLive
	case "calendar", "contacts":
		if backlog {
			return PriorityDAV
		}
		return PriorityLive
	case "email":
		if backlog || receivedAt.IsZero() || now.Sub(receivedAt) > LiveEmailWindow {
			return PriorityEmail
		}
		return PriorityLive
	}
	return PriorityEmail
}
