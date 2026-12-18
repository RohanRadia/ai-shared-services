package sendpolicy

import (
	"context"
	"testing"
)

func TestClassifyEmailAttachmentsClassF(t *testing.T) {
	e := eng(true, alice, bob)
	// Class A recipient + attachments -> Class F (new, reply, reply_all).
	for _, mode := range []string{"new", "reply", "reply_all"} {
		in := EmailInput{
			Mode: mode, To: []string{alice},
			Computed: []string{alice}, SourceFrom: alice,
			HeadersKnown: true, HasAttachments: true,
		}
		d := e.ClassifyEmail(context.Background(), in)
		if d.Refused() || d.Class != ClassF {
			t.Errorf("mode %s class A + attach: got %+v, want ClassF", mode, d)
		}
	}

	// Refusals: forward, class B (unknown recipient, Reply-To mismatch, >3 recipients, gate closed), Bcc.
	cases := map[string]struct {
		engine Engine
		in     EmailInput
	}{
		"forward":                 {e, EmailInput{Mode: "forward", To: []string{alice}, HasAttachments: true}},
		"new recipient (class B)": {e, EmailInput{Mode: "new", To: []string{"stranger@example.invalid"}, HasAttachments: true}},
		"reply-to mismatch": {e, EmailInput{
			Mode: "reply", To: []string{alice}, Computed: []string{alice},
			SourceFrom: alice, SourceReplyTo: []string{evil},
			HeadersKnown: true, HasAttachments: true,
		}},
		"over 3 recipients": {eng(true, alice, bob, cara, dave), EmailInput{Mode: "new", To: []string{alice, bob, cara, dave}, HasAttachments: true}},
		"gate closed":       {eng(false, alice), EmailInput{Mode: "new", To: []string{alice}, HasAttachments: true}},
		"bcc":               {e, EmailInput{Mode: "new", To: []string{alice}, Bcc: []string{bob}, HasAttachments: true}},
	}
	for name, tc := range cases {
		d := tc.engine.ClassifyEmail(context.Background(), tc.in)
		if !d.Refused() || d.Code != CodePolicyBlocked {
			t.Errorf("%s: got %+v, want policy_blocked", name, d)
		}
	}
}
