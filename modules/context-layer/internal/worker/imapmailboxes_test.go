package worker

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func imapGate(url string, env func(string) string) IMAPMailboxesGate {
	return IMAPMailboxesGate{Getenv: env, URL: url, Timeout: 200 * time.Millisecond}
}

func TestIMAPMailboxesGateMetadataAndFailClosed(t *testing.T) {
	ctx := context.Background()
	inbox := []string{"INBOX"}
	inboxSent := []string{"INBOX", "Sent"}
	for _, tc := range []struct {
		status int
		body   string
		want   []string
	}{
		{http.StatusOK, "INBOX", inbox},
		{http.StatusOK, " INBOX ", inbox},
		{http.StatusOK, "INBOX,Sent", inboxSent},
		{http.StatusOK, " INBOX,Sent ", inboxSent},
		// Anything other than exact INBOX or INBOX,Sent (after trim) is rejected.
		{http.StatusOK, "INBOX, Sent", inbox},
		{http.StatusOK, "INBOX,sent", inbox},
		{http.StatusOK, "inbox,Sent", inbox},
		{http.StatusOK, "Sent", inbox},
		{http.StatusOK, "Sent,INBOX", inbox},
		{http.StatusOK, " INBOX , Archive ", inbox},
		{http.StatusOK, "Archive", inbox},
		{http.StatusOK, "INBOX,Sent Messages", inbox},
		{http.StatusOK, "INBOX,Sent,Archive", inbox},
		{http.StatusOK, "inbox", inbox},
		{http.StatusOK, "", inbox},
		{http.StatusOK, " , ", inbox},
		{http.StatusNotFound, "", inbox},
		{http.StatusInternalServerError, "INBOX,Sent", inbox},
		{0, "", inbox},
	} {
		srv, _ := metadataServer(t, tc.status, tc.body)
		got := imapGate(srv.URL, vmEnv(nil)).Mailboxes(ctx)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("status %d body %q: got %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestIMAPMailboxesGateEnvWinsAndOffVMIsInbox(t *testing.T) {
	ctx := context.Background()
	srv, hits := metadataServer(t, http.StatusOK, "INBOX")
	got := imapGate(srv.URL, vmEnv(map[string]string{IMAPMailboxesEnv: " INBOX "})).Mailboxes(ctx)
	if !reflect.DeepEqual(got, []string{"INBOX"}) {
		t.Errorf("env override: got %v", got)
	}
	if *hits != 0 {
		t.Errorf("metadata asked %d times despite the env override", *hits)
	}
	// BUI-31: exact INBOX,Sent is accepted from env without consulting metadata.
	*hits = 0
	got = imapGate(srv.URL, vmEnv(map[string]string{IMAPMailboxesEnv: " INBOX,Sent "})).Mailboxes(ctx)
	if !reflect.DeepEqual(got, []string{"INBOX", "Sent"}) {
		t.Errorf("env INBOX,Sent: got %v, want [INBOX Sent]", got)
	}
	if *hits != 0 {
		t.Errorf("metadata asked %d times despite INBOX,Sent env override", *hits)
	}
	// Any other list (or wrong case / extra space) is rejected and fails closed;
	// metadata is not consulted.
	for _, bad := range []string{"INBOX,Sent Messages", "INBOX, Sent", "Sent", "inbox,sent", "INBOX,Archive"} {
		*hits = 0
		got = imapGate(srv.URL, vmEnv(map[string]string{IMAPMailboxesEnv: bad})).Mailboxes(ctx)
		if !reflect.DeepEqual(got, []string{"INBOX"}) {
			t.Errorf("rejected env %q: got %v, want INBOX only", bad, got)
		}
		if *hits != 0 {
			t.Errorf("metadata asked %d times after rejected env %q", *hits, bad)
		}
	}
	// Not on the VM and no env: INBOX only.
	got = imapGate(srv.URL, func(string) string { return "" }).Mailboxes(ctx)
	if !reflect.DeepEqual(got, []string{"INBOX"}) {
		t.Errorf("off the VM: got %v, want INBOX only", got)
	}
	if IMAPMailboxesMetadataKey != "context-imap-mailboxes" {
		t.Errorf("key %q", IMAPMailboxesMetadataKey)
	}
}
