package dav

import (
	"encoding/xml"
	"io"
	"strconv"
	"strings"
)

// Prop is one href from a Multi-Status (PROPFIND or REPORT) answer.
type Prop struct {
	Href                 string
	Status               int
	ETag                 string
	CTag                 string
	DisplayName          string
	SyncToken            string
	ContentType          string
	ResourceTypes        []string
	CurrentUserPrincipal string
	CalendarHomeSet      string
	AddressbookHomeSet   string
}

// ParseMultiStatus reads a DAV 207 body. Unknown properties are ignored.
func ParseMultiStatus(body []byte) ([]Prop, error) {
	props, _, err := parseMultiStatus(body)
	return props, err
}

// ParseSyncReport also returns the multistatus-level sync-token (RFC 6578).
func ParseSyncReport(body []byte) ([]Prop, string, error) { return parseMultiStatus(body) }

func parseMultiStatus(body []byte) ([]Prop, string, error) {
	dec := xml.NewDecoder(strings.NewReader(string(body)))
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }

	var (
		out     []Prop
		topTok  string
		cur     *Prop
		stack   []string
		buf     strings.Builder
		capture bool
	)

	flushText := func() string {
		s := strings.TrimSpace(buf.String())
		buf.Reset()
		capture = false
		return s
	}
	has := func(name string) bool {
		for _, s := range stack {
			if s == name {
				return true
			}
		}
		return false
	}
	parent := func() string {
		if len(stack) < 2 {
			return ""
		}
		return stack[len(stack)-2]
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := t.Name.Local
			stack = append(stack, local)
			switch local {
			case "response":
				p := Prop{Status: 200}
				cur = &p
			case "resourcetype":
				// children recorded on their start
			case "href", "getetag", "getctag", "displayname", "sync-token",
				"getcontenttype", "status":
				buf.Reset()
				capture = true
			default:
				if cur != nil && has("resourcetype") && local != "resourcetype" {
					cur.ResourceTypes = append(cur.ResourceTypes, local)
				}
			}
		case xml.EndElement:
			local := t.Name.Local
			text := ""
			if capture {
				text = flushText()
			} else {
				buf.Reset()
			}
			if cur == nil && local == "sync-token" {
				topTok = text
			}
			if cur != nil {
				switch local {
				case "href":
					switch parent() {
					case "current-user-principal":
						cur.CurrentUserPrincipal = text
					case "calendar-home-set":
						cur.CalendarHomeSet = text
					case "addressbook-home-set":
						cur.AddressbookHomeSet = text
					default:
						if cur.Href == "" {
							cur.Href = text
						}
					}
				case "getetag":
					cur.ETag = strings.Trim(text, `"`)
				case "getctag":
					cur.CTag = text
				case "displayname":
					cur.DisplayName = text
				case "sync-token":
					cur.SyncToken = text
				case "getcontenttype":
					cur.ContentType = text
				case "status":
					// Only a response-level status marks a removed resource.
					// A 404 propstat just means a property is not supported.
					if !has("propstat") {
						if n := HTTPStatus(text); n != 0 {
							cur.Status = n
						}
					}
				case "response":
					out = append(out, *cur)
					cur = nil
				}
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if capture {
				buf.Write(t)
			}
		}
	}
	return out, topTok, nil
}

// HTTPStatus parses "HTTP/1.1 200 OK" or a bare number; 0 if unknown.
func HTTPStatus(s string) int {
	s = strings.TrimSpace(s)
	for _, p := range strings.Fields(s) {
		if n, err := strconv.Atoi(p); err == nil && n >= 100 && n <= 599 {
			return n
		}
	}
	return 0
}

// HasType reports whether p lists a DAV resourcetype (e.g. "calendar", "addressbook").
func (p Prop) HasType(name string) bool {
	for _, t := range p.ResourceTypes {
		if strings.EqualFold(t, name) {
			return true
		}
	}
	return false
}
