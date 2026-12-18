package dav

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func tlsHTTP(ts *httptest.Server) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
		Timeout: ts.Client().Timeout,
	}
}

func newTestClient(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Client, string, func()) {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	host, _, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "https://"))
	if err != nil {
		host = "127.0.0.1"
	}
	c := &Client{Username: "user", Password: "secret", HTTP: tlsHTTP(ts), Hosts: regexp.MustCompile(`^` + regexp.QuoteMeta(host) + `$`)}
	return ts, c, ts.URL, ts.Close
}

func TestRefusesNonAllowedMethods(t *testing.T) {
	var sent string
	_, c, raw, done := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent = r.Method
		w.WriteHeader(http.StatusOK)
	})
	defer done()
	for _, m := range []string{"MKCOL", "PUT", "DELETE", "PATCH", "PROPPATCH", "MOVE", "COPY"} {
		if _, err := c.Do(context.Background(), m, raw+"/", nil, []byte("x")); err != ErrMethodNotAllowed {
			t.Fatalf("%s: got %v, want ErrMethodNotAllowed", m, err)
		}
	}
	if sent != "" {
		t.Fatalf("refused method was sent: %s", sent)
	}
	if _, err := c.Do(context.Background(), "GET", raw+"/", nil, nil); err != nil {
		t.Fatalf("GET: %v", err)
	}
	if sent != "GET" {
		t.Fatalf("GET was not sent, last %q", sent)
	}
}

func TestHTTPSOnly(t *testing.T) {
	c := &Client{Username: "u", Password: "p"}
	if _, err := c.Do(context.Background(), "GET", "http://caldav.icloud.com/", nil, nil); err != ErrInsecureScheme {
		t.Fatalf("got %v", err)
	}
}

func TestHostAllowlistAndAbsoluteHref(t *testing.T) {
	var gotAuth bool
	_, c, raw, done := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			gotAuth = true
		}
		w.WriteHeader(http.StatusOK)
	})
	defer done()

	if _, err := c.Do(context.Background(), "GET", "https://evil.example/card", nil, nil); err != ErrHostNotAllowed {
		t.Fatalf("evil host: %v", err)
	}
	if gotAuth {
		t.Fatal("credentials were sent to a rejected host")
	}
	base, _ := url.Parse(raw + "/book/")
	if _, err := c.Resolve(base, "https://evil.example/x.vcf"); err != ErrHostNotAllowed {
		t.Fatalf("absolute href: %v", err)
	}
}

func TestRedirectToOtherHostRefused(t *testing.T) {
	_, c, raw, done := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// Different host (not just a different port on 127.0.0.1).
		http.Redirect(w, r, "https://evil.example/x", http.StatusFound)
	})
	defer done()
	_, err := c.Do(context.Background(), "GET", raw+"/", nil, nil)
	if err == nil || !(strings.Contains(err.Error(), "redirect") || strings.Contains(err.Error(), "not allowed")) {
		t.Fatalf("got %v", err)
	}
}

func TestSizeCapCutsOffAndDropsBody(t *testing.T) {
	_, c, raw, done := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 50<<20))
	})
	defer done()
	c.MaxResource = 10 << 20
	_, err := c.Do(context.Background(), "GET", raw+"/big.vcf", nil, nil)
	if err != ErrTooLarge {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

func TestParseMultiStatus(t *testing.T) {
	body := []byte(`<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response>
    <d:href>/principals/user/</d:href>
    <d:propstat>
      <d:prop>
        <d:current-user-principal><d:href>/principals/user/</d:href></d:current-user-principal>
        <c:calendar-home-set><d:href>/calendars/user/</d:href></c:calendar-home-set>
        <card:addressbook-home-set><d:href>/contacts/user/</d:href></card:addressbook-home-set>
      </d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
  <d:response>
    <d:href>/calendars/user/work/</d:href>
    <d:propstat>
      <d:prop>
        <d:displayname>Work</d:displayname>
        <cs:getctag>ctag-1</cs:getctag>
        <d:sync-token>tok-1</d:sync-token>
        <d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
      </d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
  <d:response>
    <d:href>/calendars/user/work/gone.ics</d:href>
    <d:status>HTTP/1.1 404 Not Found</d:status>
  </d:response>
</d:multistatus>`)
	got, err := ParseMultiStatus(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("len %d: %+v", len(got), got)
	}
	if got[0].CurrentUserPrincipal != "/principals/user/" || got[0].CalendarHomeSet != "/calendars/user/" || got[0].AddressbookHomeSet != "/contacts/user/" {
		t.Fatalf("discovery: %+v", got[0])
	}
	if !got[1].HasType("calendar") || got[1].CTag != "ctag-1" || got[1].SyncToken != "tok-1" || got[1].DisplayName != "Work" {
		t.Fatalf("calendar: %+v", got[1])
	}
	if got[2].Status != 404 || got[2].Href != "/calendars/user/work/gone.ics" {
		t.Fatalf("deleted: %+v", got[2])
	}
}

func TestAllowedMethodsDoNotEarlyAbortRead(t *testing.T) {
	_, c, raw, done := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	defer done()
	for _, m := range []string{"OPTIONS", "PROPFIND", "REPORT", "GET"} {
		if _, err := c.Do(context.Background(), m, raw+"/", nil, nil); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
}

func TestDefaultHostPattern(t *testing.T) {
	c := &Client{}
	for host, want := range map[string]bool{
		"caldav.icloud.com": true, "p12-caldav.icloud.com": true, "icloud.com": true,
		"evil-icloud.com": false, "icloud.com.evil.example": false, "example.com": false,
	} {
		err := c.CheckURL(&url.URL{Scheme: "https", Host: host})
		if (err == nil) != want {
			t.Errorf("%s: err=%v want allowed=%v", host, err, want)
		}
	}
}

func TestExpandCaps(t *testing.T) {
	start := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	got := Expand(start, "FREQ=DAILY")
	if len(got) != 401 { // start plus 400 days
		t.Fatalf("daily window: %d", len(got))
	}
	if n := len(Expand(start, "FREQ=DAILY;INTERVAL=1;COUNT=5000")); n > MaxInstances {
		t.Fatalf("cap: %d", n)
	}
	if n := len(Expand(start, "FREQ=WEEKLY;BYDAY=MO,WE;COUNT=4")); n != 4 {
		t.Fatalf("weekly count: %d", n)
	}
	if n := len(Expand(start, "FREQ=SECONDLY")); n != 1 {
		t.Fatalf("unsupported: %d", n)
	}
}
