package caldav

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
)

func TestParseEvent(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:ev-1\r\nSUMMARY:Loft survey\\, 10am\r\nDTSTART;TZID=Europe/London:20261201T100000\r\nDTEND;TZID=Europe/London:20261201T110000\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=3\r\nATTENDEE;CN=Pat:mailto:Pat@Example.test\r\nATTACH:data:AAAA\r\nBEGIN:VALARM\r\nSUMMARY:alarm text\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:ev-1\r\nRECURRENCE-ID:20261208T100000Z\r\nSUMMARY:moved\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	uid, raw, _, err := Parse([]byte(ics), dav.Origin{Account: "me@example.test", Collection: "Home"})
	if err != nil || uid != "ev-1" {
		t.Fatalf("uid=%q err=%v", uid, err)
	}
	var ev payload.Calendar
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Summary != "Loft survey, 10am" || ev.Calendar != "Home" || ev.Account != "me@example.test" {
		t.Fatalf("%+v", ev)
	}
	if len(ev.Attendees) != 1 || ev.Attendees[0] != "Pat@Example.test" {
		t.Fatalf("attendees as received: %v", ev.Attendees)
	}
	if len(ev.Instances) != 3 {
		t.Fatalf("instances %d", len(ev.Instances))
	}
	if strings.Contains(string(raw), "AAAA") || strings.Contains(string(raw), "alarm") {
		t.Fatalf("attachment or alarm kept: %s", raw)
	}
	// Same input, same bytes: a re-pull is a no-op upsert.
	_, raw2, _, _ := Parse([]byte(ics), dav.Origin{Account: "me@example.test", Collection: "Home"})
	if string(raw) != string(raw2) {
		t.Fatal("payload is not deterministic")
	}
}

func TestParseTodoIgnored(t *testing.T) {
	_, _, _, err := Parse([]byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:t\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"), dav.Origin{})
	if err != dav.ErrIgnore {
		t.Fatalf("err=%v", err)
	}
}
