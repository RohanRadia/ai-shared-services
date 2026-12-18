package store_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-446: the live journal carried
//   "imap delta (connect): email: land email/mid:<Message-ID>: ERROR: ..."
// because the landing error quoted the source id. A landing error names the
// item only by the 12-hex id (first 12 hex of SHA-256 of the Message-ID for
// mail, of the message id for WhatsApp), never by the id itself and never by
// a hash of a JID.

func sha12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

func TestLandErrorNamesMailOnlyByMessageIDHash(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	_, err := st.Land(context.Background(), "email", "mid:"+testutil.MessageIDRaw, []byte(`{"subject":"x"}`), "", time.Now())
	if err == nil {
		t.Fatal("landing should have failed")
	}
	msg := err.Error()
	testutil.AssertNoIdentifiers(t, "land error", msg, testutil.MessageIDRaw, "Nodemailer", "1700000000000.aaeed00a")
	if !strings.Contains(msg, "land email/"+sha12(testutil.MessageIDRaw)+":") {
		t.Fatalf("land error %q does not name the item by SHA-256(Message-ID)[:12] = %s", msg, sha12(testutil.MessageIDRaw))
	}
}

func TestLandErrorNamesWhatsAppByMessageHashNeverByJID(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	for _, chat := range []string{testutil.PhoneJID, testutil.GroupJID} {
		_, err := st.Land(context.Background(), "whatsapp", chat+"/"+testutil.WAMessageID, []byte(`{"text":"x"}`), "", time.Now())
		if err == nil {
			t.Fatal("landing should have failed")
		}
		msg := err.Error()
		testutil.AssertNoIdentifiers(t, "land error", msg, testutil.PhoneNumber, testutil.GroupNumber, testutil.WAMessageID,
			// A plain hash of a phone JID is not pseudonymous: it is enumerable.
			sha12(chat), sha12(testutil.PhoneNumber), sha12(chat+"/"+testutil.WAMessageID))
		if !strings.Contains(msg, sha12(testutil.WAMessageID)) {
			t.Fatalf("land error %q does not carry the message hash", msg)
		}
	}
}

func TestLandRowFaultAndCancelErrorsCarryNoMessageID(t *testing.T) {
	st := testutil.Store(t)
	// Too large for the source_id index: SQLSTATE 54000, the quarantine path.
	b := make([]byte, 20000)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	huge := hex.EncodeToString(b) + "@Nodemailer"
	_, err := st.Land(context.Background(), "email", "mid:"+huge, []byte(`{}`), "", time.Now())
	if err == nil {
		t.Fatal("oversized source id landed")
	}
	testutil.AssertNoIdentifiers(t, "row-fault land error", err.Error(), huge[:64])

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = st.Land(ctx, "email", "mid:"+testutil.MessageIDRaw, []byte(`{}`), "", time.Now())
	if err == nil {
		t.Fatal("cancelled land succeeded")
	}
	testutil.AssertNoIdentifiers(t, "cancelled land error", err.Error(), testutil.MessageIDRaw)
}
