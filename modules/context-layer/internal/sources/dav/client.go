// Package dav is the read-only WebDAV wrapper shared by the CalDAV and CardDAV
// pullers (SA-316).
//
// Rules enforced here, in one place, before any bytes leave the process:
//   - only OPTIONS, PROPFIND, REPORT and GET are sent; anything else is refused;
//   - HTTPS only;
//   - credentials go only to hosts matching AllowedHost, including after a
//     redirect, and a redirect to any other host is refused;
//   - a response is cut off at MaxResource bytes and a run at MaxRun bytes.
package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// AllowedHost is the only host pattern that may receive credentials.
var AllowedHost = regexp.MustCompile(`(^|\.)icloud\.com$`)

const (
	// MaxResource caps one response body.
	MaxResource int64 = 10 << 20
	// MaxRun caps the bytes read in one Client's lifetime (one pull).
	MaxRun int64 = 100 << 20
	// maxRedirects bounds a redirect chain.
	maxRedirects = 5
)

var (
	ErrMethodNotAllowed = errors.New("dav: method not allowed (read-only client)")
	ErrInsecureScheme   = errors.New("dav: https is required")
	ErrHostNotAllowed   = errors.New("dav: host is not allowed to receive credentials")
	ErrRedirectRefused  = errors.New("dav: redirect refused")
	ErrTooLarge         = errors.New("dav: response over the per-resource size cap")
	ErrRunBudget        = errors.New("dav: run byte budget exhausted")

	// A url.Parse error quotes the whole href, and an iCloud href can carry an
	// event UID such as "1700000000000.aaeed00a@Nodemailer" (SA-446). These
	// carry no part of it.
	errBadHref = errors.New("dav: bad href")
	errBadURL  = errors.New("dav: bad url")
)

var allowedMethods = map[string]bool{"OPTIONS": true, "PROPFIND": true, "REPORT": true, "GET": true}

// StatusError is a non-2xx answer that the caller may want to branch on.
type StatusError struct {
	Method string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("dav: %s returned HTTP %d", e.Method, e.Status)
}

// Response is a fully read, size-capped answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	URL    *url.URL
}

// Client is one pull's connection. Create one per Pull so the run budget resets.
type Client struct {
	Username, Password string
	// HTTP is optional; tests inject a transport that reaches a fake server.
	HTTP *http.Client
	// MaxResource and MaxRun default to the package constants when zero.
	MaxResource int64
	MaxRun      int64
	// Hosts overrides AllowedHost. Only tests set it, to reach a fake server.
	Hosts *regexp.Regexp

	used atomic.Int64
	http *http.Client
}

// Used reports how many body bytes this client has read.
func (c *Client) Used() int64 { return c.used.Load() }

func (c *Client) limits() (int64, int64) {
	r, run := c.MaxResource, c.MaxRun
	if r <= 0 {
		r = MaxResource
	}
	if run <= 0 {
		run = MaxRun
	}
	return r, run
}

func (c *Client) hosts() *regexp.Regexp {
	if c.Hosts != nil {
		return c.Hosts
	}
	return AllowedHost
}

// CheckURL applies the scheme and host rules without sending anything.
func (c *Client) CheckURL(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return ErrInsecureScheme
	}
	if !c.hosts().MatchString(strings.ToLower(u.Hostname())) {
		return ErrHostNotAllowed
	}
	return nil
}

// Resolve resolves an href from a server answer against the URL it was
// returned for. An absolute href on a disallowed host or scheme is an error;
// nothing is requested.
func (c *Client) Resolve(base *url.URL, href string) (*url.URL, error) {
	ref, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return nil, errBadHref
	}
	u := base.ResolveReference(ref)
	u.Fragment = ""
	if err := c.CheckURL(u); err != nil {
		return nil, err
	}
	return u, nil
}

func (c *Client) client() *http.Client {
	if c.http != nil {
		return c.http
	}
	base := c.HTTP
	if base == nil {
		base = &http.Client{Timeout: 60 * time.Second}
	}
	// Copy so the caller's client keeps its own redirect policy.
	cp := *base
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w: too many redirects", ErrRedirectRefused)
		}
		if err := c.CheckURL(req.URL); err != nil {
			return fmt.Errorf("%w: %v", ErrRedirectRefused, err)
		}
		// Go drops Authorization when the new host is not a subdomain of the
		// first one; iCloud hops between pNN-caldav.icloud.com hosts.
		req.SetBasicAuth(c.Username, c.Password)
		return nil
	}
	c.http = &cp
	return c.http
}

// Do sends one request. The method, scheme and host are checked first.
// A body over the caps returns ErrTooLarge or ErrRunBudget and the partial
// bytes are dropped. Non-2xx statuses return the Response with a *StatusError
// (207 Multi-Status counts as success).
func (c *Client) Do(ctx context.Context, method, rawURL string, header map[string]string, body []byte) (*Response, error) {
	method = strings.ToUpper(method)
	if !allowedMethods[method] {
		return nil, ErrMethodNotAllowed
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errBadURL
	}
	if err := c.CheckURL(u); err != nil {
		return nil, err
	}
	var rdr io.Reader
	if len(body) > 0 {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.Username, c.Password)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if len(body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		// Never wrap the request: its URL and headers are not for logs.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("dav %s: %w", method, err)
	}
	defer resp.Body.Close()

	perResource, perRun := c.limits()
	if resp.ContentLength > perResource {
		return nil, ErrTooLarge
	}
	remaining := perRun - c.used.Load()
	if remaining <= 0 {
		return nil, ErrRunBudget
	}
	limit, over := perResource, ErrTooLarge
	if remaining < limit {
		limit, over = remaining, ErrRunBudget
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	c.used.Add(int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("dav %s: read: %w", method, err)
	}
	if int64(len(data)) > limit {
		return nil, over
	}
	out := &Response{Status: resp.StatusCode, Header: resp.Header, Body: data, URL: resp.Request.URL}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return out, &StatusError{Method: method, Status: resp.StatusCode}
	}
	return out, nil
}
