package notesembedcap

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func env(v string) func(string) string {
	return func(string) string { return v }
}

func TestShouldDisableOnlyAtCapAndOnlyLowers(t *testing.T) {
	if ShouldDisable(3, 10, env("")) {
		t.Fatal("£3 must not kill")
	}
	if !ShouldDisable(10, 10, env("")) {
		t.Fatal("£10 must kill")
	}
	if !ShouldDisable(10, 35, env("")) {
		t.Fatal("coded £10 still kills even if payload budget is higher")
	}
	if !ShouldDisable(8, 10, env("5")) {
		t.Fatal("env may lower the kill threshold")
	}
	if !ShouldDisable(12, 10, env("50")) {
		t.Fatal("env must not raise the coded cap; cost 12 still kills")
	}
	if ShouldDisable(3, 10, env("50")) {
		t.Fatal("env 50 is ignored; cost 3 must not kill")
	}
	if ShouldDisable(100, 0, env("")) {
		t.Fatal("missing budget must not kill")
	}
}

func TestHandleWritesSecretAtCap(t *testing.T) {
	var gotProject, gotSecret, gotValue string
	add := func(_ context.Context, project, secret, value string) error {
		gotProject, gotSecret, gotValue = project, secret, value
		return nil
	}
	getenv := func(k string) string {
		if k == "GOOGLE_CLOUD_PROJECT" {
			return "proj"
		}
		return ""
	}
	payload, _ := json.Marshal(Notification{CostAmount: 10, BudgetAmount: 10})
	if err := Handle(context.Background(), payload, getenv, add); err != nil {
		t.Fatal(err)
	}
	if gotProject != "proj" || gotSecret != SecretID || gotValue != DisabledValue {
		t.Fatalf("wrote project=%q secret=%q value=%q", gotProject, gotSecret, gotValue)
	}
}

func TestHandleDoesNotWriteBelowCap(t *testing.T) {
	add := func(context.Context, string, string, string) error {
		t.Fatal("must not write the secret below the cap")
		return errors.New("no")
	}
	payload, _ := json.Marshal(Notification{CostAmount: 3, BudgetAmount: 10})
	if err := Handle(context.Background(), payload, env(""), add); err != nil {
		t.Fatal(err)
	}
}

func TestHandleIgnoresBadPayload(t *testing.T) {
	add := func(context.Context, string, string, string) error {
		t.Fatal("must not write on a bad payload")
		return nil
	}
	if err := Handle(context.Background(), []byte("not-json"), env(""), add); err != nil {
		t.Fatal(err)
	}
}
