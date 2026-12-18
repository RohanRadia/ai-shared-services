package billingcap

import "testing"

func TestDecide(t *testing.T) {
	cases := []struct {
		name            string
		cost, budget    float64
		enabled, unlink bool
		want            Action
	}{
		{"10 of 35", 10, 35, true, false, ActionNone},
		{"20 of 35 is an alert, not a stop", 20, 35, true, true, ActionNone},
		{"50 percent", 17.5, 35, true, false, ActionNone},
		{"90 percent", 31.5, 35, true, false, ActionNone},
		{"just under", 34.99, 35, true, false, ActionNone},
		{"at budget, disabled by default", 35, 35, false, false, ActionAlertOnly},
		{"over budget, disabled, unlink flag alone does nothing", 40, 35, false, true, ActionAlertOnly},
		{"at budget, enabled", 35, 35, true, false, ActionStopSpend},
		{"over budget, enabled", 36, 35, true, false, ActionStopSpend},
		{"unlink only when opted in", 36, 35, true, true, ActionDisableBilling},
		{"missing budget", 100, 0, true, true, ActionNone},
	}
	for _, c := range cases {
		got, _ := Decide(Notification{CostAmount: c.cost, BudgetAmount: c.budget}, c.enabled, c.unlink)
		if got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestBudgetFromPayload(t *testing.T) {
	if _, err := BudgetFromPayload([]byte("  ")); err == nil {
		t.Fatal("empty payload accepted")
	}
	n, err := BudgetFromPayload([]byte(`{"costAmount":35.2,"budgetAmount":35,"currencyCode":"GBP"}`))
	if err != nil || n.CostAmount != 35.2 || n.BudgetAmount != 35 {
		t.Fatalf("%+v %v", n, err)
	}
}

func TestHardStopGBPOnlyLowersCoded35(t *testing.T) {
	if got := HardStopGBP(35, func(string) string { return "" }); got != 35 {
		t.Fatalf("default=%v", got)
	}
	if got := HardStopGBP(40, func(string) string { return "" }); got != 35 {
		t.Fatalf("payload above coded cap must still be 35, got %v", got)
	}
	if got := HardStopGBP(20, func(string) string { return "" }); got != 20 {
		t.Fatalf("payload may lower, got %v", got)
	}
	getenv := func(v string) func(string) string {
		return func(string) string { return v }
	}
	if got := HardStopGBP(35, getenv("25")); got != 25 {
		t.Fatalf("env may lower, got %v", got)
	}
	if got := HardStopGBP(35, getenv("50")); got != 35 {
		t.Fatalf("env must not raise, got %v", got)
	}
	if got := HardStopGBP(35, getenv("0")); got != 35 {
		t.Fatalf("invalid env must fall back, got %v", got)
	}
	t.Setenv("BILLING_CAP_HARD_STOP_GBP", "30")
	got, _ := Decide(Notification{CostAmount: 30, BudgetAmount: 35}, true, false)
	if got != ActionStopSpend {
		t.Fatalf("cost 30 with lowered stop: %s", got)
	}
	got, _ = Decide(Notification{CostAmount: 29, BudgetAmount: 35}, true, false)
	if got != ActionNone {
		t.Fatalf("cost 29 with lowered stop: %s", got)
	}
}
