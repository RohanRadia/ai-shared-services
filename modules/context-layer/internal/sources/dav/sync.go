package dav

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

const (
	propfindNS = `xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav"`

	discoveryProps  = `<d:current-user-principal/><c:calendar-home-set/><card:addressbook-home-set/><d:resourcetype/><d:displayname/><cs:getctag/><d:sync-token/>`
	collectionProps = `<d:resourcetype/><d:displayname/><cs:getctag/><d:sync-token/>`
	listingProps    = `<d:getetag/><d:getcontenttype/><d:resourcetype/>`
)

func propfindBody(inner string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><d:propfind ` + propfindNS + `><d:prop>` + inner + `</d:prop></d:propfind>`)
}

func reportSyncBody(token string) []byte {
	tok := "<d:sync-token/>"
	if token != "" {
		tok = "<d:sync-token>" + xmlEscape(token) + "</d:sync-token>"
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><d:sync-collection xmlns:d="DAV:">` +
		tok + `<d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// Propfind sends a Depth-scoped PROPFIND and parses Multi-Status.
func (c *Client) Propfind(ctx context.Context, rawURL, depth, props string) ([]Prop, error) {
	hdr := map[string]string{"Depth": depth, "Content-Type": "application/xml; charset=utf-8"}
	resp, err := c.Do(ctx, "PROPFIND", rawURL, hdr, propfindBody(props))
	if err != nil {
		return nil, err
	}
	return ParseMultiStatus(resp.Body)
}

// ReportSync sends an RFC 6578 sync-collection REPORT and returns the changed
// and removed members plus the new token. HTTP 410 (a *StatusError) means the
// token is stale.
func (c *Client) ReportSync(ctx context.Context, rawURL, token string) ([]Prop, string, error) {
	hdr := map[string]string{"Depth": "1", "Content-Type": "application/xml; charset=utf-8"}
	resp, err := c.Do(ctx, "REPORT", rawURL, hdr, reportSyncBody(token))
	if err != nil {
		return nil, "", err
	}
	props, tok, err := ParseSyncReport(resp.Body)
	if err != nil {
		return nil, "", err
	}
	return props, tok, nil
}

// IsGone reports a stale-token (HTTP 410) error.
func IsGone(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == 410
}

// Discover walks current-user-principal and the home-set to find collections
// of the given resourcetype ("calendar" or "addressbook").
func (c *Client) Discover(ctx context.Context, start, kind string) ([]Prop, error) {
	su, err := url.Parse(start)
	if err != nil {
		return nil, errBadURL
	}
	root, err := c.Propfind(ctx, start, "0", discoveryProps)
	if err != nil {
		return nil, err
	}
	if len(root) == 0 {
		return nil, errors.New("dav: empty PROPFIND answer at the start URL")
	}
	self := root[0]
	if self.HasType(kind) {
		return []Prop{self}, nil
	}
	home := pick(self, kind)
	if home == "" && self.CurrentUserPrincipal != "" {
		pu, err := c.Resolve(su, self.CurrentUserPrincipal)
		if err != nil {
			return nil, err
		}
		pr, err := c.Propfind(ctx, pu.String(), "0", discoveryProps)
		if err != nil {
			return nil, err
		}
		if len(pr) > 0 {
			home = pick(pr[0], kind)
			su = pu
		}
	}
	if home == "" {
		return nil, errors.New("dav: no home-set found")
	}
	hu, err := c.Resolve(su, home)
	if err != nil {
		return nil, err
	}
	kids, err := c.Propfind(ctx, hu.String(), "1", collectionProps)
	if err != nil {
		return nil, err
	}
	var out []Prop
	for _, p := range kids {
		if p.HasType(kind) {
			// Make the href absolute and checked here, once.
			u, err := c.Resolve(hu, p.Href)
			if err != nil {
				return nil, err
			}
			p.Href = u.String()
			out = append(out, p)
		}
	}
	return out, nil
}

func pick(p Prop, kind string) string {
	if kind == "calendar" {
		return p.CalendarHomeSet
	}
	return p.AddressbookHomeSet
}
