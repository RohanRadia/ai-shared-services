// Package caldav is the iCloud calendar puller (Option C brief 05).
//
// iCloud calendar is CalDAV at https://caldav.icloud.com, signed in with the
// Apple Account email and the same app-specific password as mail. The shared
// read-only client lives in internal/sources/dav; this package only turns an
// iCalendar body into payload.Calendar.
package caldav

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
)

// Source is the calendar puller. Set Deleter (store.Store) and optionally
// Creds before use; it is an ingest.Puller named "calendar".
type Source = dav.Puller

// FromConfig builds a source from process configuration.
func FromConfig(cfg config.Config) *Source {
	return &dav.Puller{
		Source:   "calendar",
		Kind:     "calendar",
		URL:      cfg.CalDAVURL,
		Username: cfg.ICloudUsername,
		Password: cfg.ICloudAppPassword,
		Parse:    Parse,
	}
}

// Parse reads one iCalendar resource. Only VEVENT is kept; ATTACH and every
// property not listed here is dropped. A file with no VEVENT is ignored.
func Parse(body []byte, o dav.Origin) (string, []byte, time.Time, error) {
	type event struct {
		lines    []dav.Line
		override bool
	}
	var events []event
	inEvent, depth := false, 0
	for _, l := range dav.Lines(body) {
		switch {
		case l.Name == "BEGIN" && strings.EqualFold(l.Value, "VEVENT") && depth == 0:
			inEvent = true
			events = append(events, event{})
			continue
		case l.Name == "BEGIN" && inEvent:
			depth++ // VALARM: its properties are not the event's
			continue
		case l.Name == "END" && inEvent && depth > 0:
			depth--
			continue
		case l.Name == "END" && strings.EqualFold(l.Value, "VEVENT") && depth == 0:
			inEvent = false
			continue
		}
		if inEvent && depth == 0 {
			e := &events[len(events)-1]
			e.lines = append(e.lines, l)
			if l.Name == "RECURRENCE-ID" {
				e.override = true
			}
		}
	}
	if len(events) == 0 {
		return "", nil, time.Time{}, dav.ErrIgnore
	}
	pick := events[0]
	for _, e := range events {
		if !e.override {
			pick = e
			break
		}
	}
	ev := payload.Calendar{Account: o.Account, Calendar: o.Collection}
	var rrule string
	var stamp time.Time
	for _, l := range pick.lines {
		switch l.Name {
		case "UID":
			ev.UID = strings.TrimSpace(l.Value)
		case "SUMMARY":
			ev.Summary = dav.Unescape(l.Value)
		case "DESCRIPTION":
			ev.Description = dav.Unescape(l.Value)
		case "LOCATION":
			ev.Location = dav.Unescape(l.Value)
		case "DTSTART":
			ev.Start, _ = dav.ParseTime(l.Value, l.Params["TZID"], l.Params["VALUE"] == "DATE")
		case "DTEND":
			ev.End, _ = dav.ParseTime(l.Value, l.Params["TZID"], l.Params["VALUE"] == "DATE")
		case "RRULE":
			rrule = l.Value
		case "ATTENDEE":
			// As received: the calendar-user address, minus the mailto scheme.
			a := strings.TrimSpace(l.Value)
			if len(a) > 7 && strings.EqualFold(a[:7], "mailto:") {
				a = a[7:]
			}
			if a != "" {
				ev.Attendees = append(ev.Attendees, a)
			}
		case "LAST-MODIFIED", "DTSTAMP":
			if t, ok := dav.ParseTime(l.Value, "", false); ok && (stamp.IsZero() || l.Name == "LAST-MODIFIED") {
				stamp = t
			}
		}
	}
	if ev.UID == "" {
		return "", nil, time.Time{}, dav.ErrIgnore
	}
	if rrule != "" && !ev.Start.IsZero() {
		ev.Recurrence = rrule
		ev.Instances = dav.Expand(ev.Start, rrule)
	}
	raw, err := json.Marshal(ev)
	return ev.UID, raw, stamp, err
}
