package normalize

import (
	"encoding/json"
	"testing"
)

func TestContactNormalizeWritesEmptyArraysNotNull(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantEmails string
		wantPhones string
	}{
		{
			name:       "omitted emails and phones",
			raw:        `{"uid":"c1","name":"Bare Card"}`,
			wantEmails: `[]`,
			wantPhones: `[]`,
		},
		{
			name:       "explicit null emails and phones",
			raw:        `{"uid":"c2","name":"Null Card","emails":null,"phones":null}`,
			wantEmails: `[]`,
			wantPhones: `[]`,
		},
		{
			name:       "email only",
			raw:        `{"uid":"c3","name":"Email Only","emails":["a@example.test"]}`,
			wantEmails: `["a@example.test"]`,
			wantPhones: `[]`,
		},
		{
			name:       "phone only",
			raw:        `{"uid":"c4","name":"Phone Only","phones":["+1 555 010 0001"]}`,
			wantEmails: `[]`,
			wantPhones: `["+1 555 010 0001"]`,
		},
	}

	var n Contact
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, _, err := n.Normalize(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("Normalize: %v", err)
			}
			var meta map[string]json.RawMessage
			if err := json.Unmarshal(doc.Metadata, &meta); err != nil {
				t.Fatalf("unmarshal metadata: %v", err)
			}
			if got := string(meta["emails"]); got != tc.wantEmails {
				t.Errorf("metadata.emails = %s, want %s", got, tc.wantEmails)
			}
			if got := string(meta["phones"]); got != tc.wantPhones {
				t.Errorf("metadata.phones = %s, want %s", got, tc.wantPhones)
			}
		})
	}
}
