package dav

import (
	"strconv"
	"strings"
	"time"
)

const (
	// RecurrenceWindow is how far past an event's first start occurrences are
	// expanded (SA-316).
	RecurrenceWindow = 400 * 24 * time.Hour
	// MaxInstances caps the occurrences kept for one series.
	MaxInstances = 1000
)

// Expand lists the occurrences of a recurring event: start itself and every
// RRULE hit up to start+RecurrenceWindow, at most MaxInstances. It supports
// FREQ DAILY/WEEKLY/MONTHLY/YEARLY with INTERVAL, COUNT, UNTIL and (weekly)
// BYDAY. An unsupported rule yields just the first occurrence. The window is
// anchored on the event, not on the clock, so the landed payload is stable and
// a re-pull stays a no-op.
func Expand(start time.Time, rrule string) []time.Time {
	out := []time.Time{start}
	if rrule == "" {
		return out
	}
	r := map[string]string{}
	for _, kv := range strings.Split(rrule, ";") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			r[strings.ToUpper(k)] = v
		}
	}
	interval := 1
	if n, err := strconv.Atoi(r["INTERVAL"]); err == nil && n > 0 {
		interval = n
	}
	count := MaxInstances
	if n, err := strconv.Atoi(r["COUNT"]); err == nil && n > 0 && n < count {
		count = n
	}
	end := start.Add(RecurrenceWindow)
	if u := r["UNTIL"]; u != "" {
		if t, ok := ParseTime(u, "", false); ok && t.Before(end) {
			end = t
		}
	}
	var step func(i int) time.Time
	switch r["FREQ"] {
	case "DAILY":
		step = func(i int) time.Time { return start.AddDate(0, 0, i*interval) }
	case "WEEKLY":
		days := weekdays(r["BYDAY"], start)
		// Walk weeks; within a week emit the listed days in order.
		out = out[:0]
		ws := start.AddDate(0, 0, -int(start.Weekday()))
		for w := 0; len(out) < count && len(out) < MaxInstances; w++ {
			base := ws.AddDate(0, 0, 7*w*interval)
			if base.After(end) {
				break
			}
			for _, d := range days {
				t := base.AddDate(0, 0, d)
				if t.Before(start) || t.After(end) {
					continue
				}
				if len(out) < count && len(out) < MaxInstances {
					out = append(out, t)
				}
			}
		}
		return out
	case "MONTHLY":
		step = func(i int) time.Time { return start.AddDate(0, i*interval, 0) }
	case "YEARLY":
		step = func(i int) time.Time { return start.AddDate(i*interval, 0, 0) }
	default:
		return out
	}
	for i := 1; len(out) < count && len(out) < MaxInstances; i++ {
		t := step(i)
		if t.After(end) {
			break
		}
		out = append(out, t)
	}
	return out
}

func weekdays(byday string, start time.Time) []int {
	names := map[string]int{"SU": 0, "MO": 1, "TU": 2, "WE": 3, "TH": 4, "FR": 5, "SA": 6}
	var days []int
	for _, d := range strings.Split(byday, ",") {
		d = strings.TrimSpace(strings.ToUpper(d))
		if len(d) >= 2 {
			if n, ok := names[d[len(d)-2:]]; ok {
				days = append(days, n)
			}
		}
	}
	if len(days) == 0 {
		return []int{int(start.Weekday())}
	}
	// ascending order
	for i := range days {
		for j := i + 1; j < len(days); j++ {
			if days[j] < days[i] {
				days[i], days[j] = days[j], days[i]
			}
		}
	}
	return days
}

// ParseTime reads an iCalendar DATE or DATE-TIME. tzid may be empty (floating
// time is read as UTC). allDay reports a bare date.
func ParseTime(v, tzid string, _ bool) (time.Time, bool) {
	v = strings.TrimSpace(v)
	loc := time.UTC
	if tzid != "" {
		if l, err := time.LoadLocation(tzid); err == nil {
			loc = l
		}
	}
	switch {
	case strings.HasSuffix(v, "Z"):
		t, err := time.ParseInLocation("20060102T150405Z", v, time.UTC)
		return t, err == nil
	case strings.Contains(v, "T"):
		t, err := time.ParseInLocation("20060102T150405", v, loc)
		return t.UTC(), err == nil
	default:
		t, err := time.ParseInLocation("20060102", v, loc)
		return t.UTC(), err == nil
	}
}
