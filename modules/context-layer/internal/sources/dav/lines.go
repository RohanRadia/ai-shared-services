package dav

import "strings"

// Line is one unfolded iCalendar / vCard content line.
type Line struct {
	Name   string // upper-case, group prefix removed
	Params map[string]string
	Value  string
}

// Lines unfolds RFC 5545 / RFC 6350 content lines and splits them. Property
// values are not interpreted. Callers pick the names they want; everything
// else (PHOTO, ATTACH, X- properties) is dropped by never being read.
func Lines(body []byte) []Line {
	s := strings.ReplaceAll(string(body), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var raw []string
	for _, l := range strings.Split(s, "\n") {
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(raw) > 0 {
			raw[len(raw)-1] += l[1:]
			continue
		}
		raw = append(raw, l)
	}
	out := make([]Line, 0, len(raw))
	for _, l := range raw {
		if l == "" {
			continue
		}
		head, val, ok := cut(l)
		if !ok {
			continue
		}
		parts := splitParams(head)
		name := strings.ToUpper(parts[0])
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		ln := Line{Name: name, Value: val, Params: map[string]string{}}
		for _, p := range parts[1:] {
			if k, v, ok := strings.Cut(p, "="); ok {
				ln.Params[strings.ToUpper(k)] = strings.Trim(v, `"`)
			}
		}
		out = append(out, ln)
	}
	return out
}

// cut splits at the first colon that is outside double quotes.
func cut(l string) (head, val string, ok bool) {
	q := false
	for i := 0; i < len(l); i++ {
		switch l[i] {
		case '"':
			q = !q
		case ':':
			if !q {
				return l[:i], l[i+1:], true
			}
		}
	}
	return "", "", false
}

func splitParams(head string) []string {
	var parts []string
	q, last := false, 0
	for i := 0; i < len(head); i++ {
		switch head[i] {
		case '"':
			q = !q
		case ';':
			if !q {
				parts = append(parts, head[last:i])
				last = i + 1
			}
		}
	}
	return append(parts, head[last:])
}

// Unescape reverses TEXT escaping (\n \, \; \\).
func Unescape(v string) string {
	if !strings.Contains(v, `\`) {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			i++
			switch v[i] {
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte(v[i])
			}
			continue
		}
		b.WriteByte(v[i])
	}
	return b.String()
}
