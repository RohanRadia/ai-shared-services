package sendpolicy

import (
	"context"
	"testing"
)

type ms05Elig struct{ ok bool }

func (f ms05Elig) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return f.ok, "owner_confirmed"
}

type ms05Gate struct{ open bool }

func (f ms05Gate) ClassAGateOpen(context.Context) (bool, error) { return f.open, nil }

func TestRecheckClassAWhatsApp(t *testing.T) {
	in := WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: "15550100201@s.whatsapp.net"}
	cases := map[string]struct {
		e    Engine
		in   WhatsAppInput
		want bool
	}{
		"open and eligible":   {Engine{ms05Elig{true}, ms05Gate{true}}, in, true},
		"gate closed":         {Engine{ms05Elig{true}, ms05Gate{false}}, in, false},
		"not eligible":        {Engine{ms05Elig{false}, ms05Gate{true}}, in, false},
		"no gate":             {Engine{Eligible: ms05Elig{true}}, in, false},
		"no eligibility":      {Engine{Gate: ms05Gate{true}}, in, false},
		"group":               {Engine{ms05Elig{true}, ms05Gate{true}}, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: "x@g.us", IsGroup: true}, false},
		"reaction":            {Engine{ms05Elig{true}, ms05Gate{true}}, WhatsAppInput{Kind: "reaction", HandleKind: "whatsapp_jid", Handle: in.Handle}, false},
		"unknown handle kind": {Engine{ms05Elig{true}, ms05Gate{true}}, WhatsAppInput{Kind: "message", HandleKind: "email", Handle: in.Handle}, false},
	}
	for name, c := range cases {
		if got := c.e.RecheckClassAWhatsApp(context.Background(), c.in); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
