// Package carddav is the iCloud contacts puller (Option C brief 05).
//
// Contacts are CardDAV at https://contacts.icloud.com with the same Apple
// Account and app-specific password as mail. Those cards are what later
// resolve a WhatsApp LID to a phone number and a name. The shared read-only
// client lives in internal/sources/dav.
package carddav

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
)

// Source is the contacts puller, an ingest.Puller named "contacts".
type Source = dav.Puller

// FromConfig builds a source from process configuration.
func FromConfig(cfg config.Config) *Source {
	return &dav.Puller{
		Source:   "contacts",
		Kind:     "addressbook",
		URL:      cfg.CardDAVURL,
		Username: cfg.ICloudUsername,
		Password: cfg.ICloudAppPassword,
		Parse:    Parse,
	}
}

// Parse reads one vCard. Only UID, FN, EMAIL and TEL are kept: PHOTO, LOGO,
// KEY, NOTE and every other property are dropped without being read.
func Parse(body []byte, o dav.Origin) (string, []byte, time.Time, error) {
	c := payload.Contact{Account: o.Account, AddressBook: o.Collection}
	var rev time.Time
	for _, l := range dav.Lines(body) {
		switch l.Name {
		case "UID":
			c.UID = strings.TrimPrefix(strings.TrimSpace(l.Value), "urn:uuid:")
		case "FN":
			c.Name = dav.Unescape(l.Value)
		case "EMAIL":
			if v := strings.TrimSpace(l.Value); v != "" {
				c.Emails = append(c.Emails, v)
			}
		case "TEL":
			if v := strings.TrimSpace(strings.TrimPrefix(l.Value, "tel:")); v != "" {
				c.Phones = append(c.Phones, v)
			}
		case "REV":
			if t, ok := dav.ParseTime(l.Value, "", false); ok {
				rev = t
			}
		}
	}
	if c.UID == "" {
		return "", nil, time.Time{}, dav.ErrIgnore
	}
	raw, err := json.Marshal(c)
	return c.UID, raw, rev, err
}
