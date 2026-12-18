package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type fakeMS08cCloudTester struct {
	called bool
	ok     bool
	reason string
}

func (f *fakeMS08cCloudTester) MS08cCloudTest(_ context.Context, _, _ string, _ json.RawMessage) (bool, string, error) {
	f.called = true
	return f.ok, f.reason, nil
}

func TestMS08cCloudTestHookRequestValidation(t *testing.T) {
	validParts := `[{"staging_id":"11111111-2222-4333-8444-555555555555","filename":"shot.jpg","mime":"image/jpeg","size":100,"sha256":"` + strings.Repeat("a", 64) + `","generation":10,"disposition":"inline"},{"staging_id":"22222222-3333-4444-9555-666666666666","filename":"doc.pdf","mime":"application/pdf","size":200,"sha256":"` + strings.Repeat("b", 64) + `","generation":11,"disposition":"attachment"}]`

	if en, _, _, err := ms08cCloudTestRequest(func(string) string { return "" }); err != nil || en {
		t.Fatalf("unset: en=%v err=%v", en, err)
	}
	goodEnv := func(k string) string {
		switch k {
		case envMS08cCloudTest:
			return "true"
		case envMS08cCloudTestVerifiedBy:
			return "the owner t332u 2 Dec 2026"
		case envMS08cCloudTestParts:
			return validParts
		}
		return ""
	}
	if en, vb, raw, err := ms08cCloudTestRequest(goodEnv); err != nil || !en || vb == "" || len(raw) == 0 {
		t.Fatalf("valid: en=%v vb=%q err=%v", en, vb, err)
	}
	badCID := strings.Replace(validParts, `"disposition":"inline"`, `"disposition":"inline","cid":"0123456789abcdef0123456789abcdef@example.com"`, 1)
	if _, _, _, err := ms08cCloudTestRequest(func(k string) string {
		if k == envMS08cCloudTestParts {
			return badCID
		}
		return goodEnv(k)
	}); err == nil {
		t.Fatal("client cid accepted")
	}
	ft := &fakeMS08cCloudTester{ok: true, reason: "preapproved"}
	if err := runMS08cCloudTest(context.Background(), goodEnv, ft); err != nil || !ft.called {
		t.Fatalf("runMS08cCloudTest: called=%v err=%v", ft.called, err)
	}
	// Disabled flag must not call the store.
	ft2 := &fakeMS08cCloudTester{}
	if err := runMS08cCloudTest(context.Background(), func(string) string { return "" }, ft2); err != nil || ft2.called {
		t.Fatalf("disabled hook called store: called=%v err=%v", ft2.called, err)
	}
}
