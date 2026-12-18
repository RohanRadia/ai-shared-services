package billingcap

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// Action is what the kill switch does with one budget notification.
type Action string

const (
	// ActionNone means the notification is under the budget. Nothing is stopped.
	ActionNone Action = "none"
	// ActionAlertOnly means spend is at or over the hard cap but the operator has
	// not enabled the kill switch (the default). It is logged and nothing stops.
	ActionAlertOnly Action = "alert_only"
	// ActionStopSpend stops the VM, takes MCP offline, then pauses the schedulers.
	ActionStopSpend Action = "stop_spend"
	// ActionDisableBilling does ActionStopSpend and then unlinks the billing
	// account. Used only when the operator has opted in to both.
	ActionDisableBilling Action = "disable_billing"
)

// Notification is the budget payload inside the Pub/Sub message. Amounts are in
// the budget currency. The live budget is 35 GBP with INCLUDE_ALL_CREDITS, so
// costAmount is spend net of credits. The 10/15/18/20 GBP notifications are
// alerts for the owner; only costAmount >= budgetAmount can act.
type Notification struct {
	CostAmount   float64 `json:"costAmount"`
	BudgetAmount float64 `json:"budgetAmount"`
	CurrencyCode string  `json:"currencyCode"`
	// DryRun is a per-message override (dryRun or dry_run). It is OR'd with
	// BILLING_CAP_DRY_RUN so a rehearsal can be sent without flipping the env.
	DryRun bool `json:"dryRun"`
}

// CodedHardStopGBP is the project billing hard stop in GBP. BILLING_CAP_HARD_STOP_GBP
// and the Terraform variable billing_cap_hard_stop_gbp may only lower this value.
const CodedHardStopGBP = 35.0

// HardStopGBP is the effective hard stop: the minimum of the payload budget
// amount, the coded £35 cap, and an optional env override that can only lower it.
func HardStopGBP(budgetAmount float64, getenv func(string) string) float64 {
	stop := CodedHardStopGBP
	if budgetAmount > 0 && budgetAmount < stop {
		stop = budgetAmount
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("BILLING_CAP_HARD_STOP_GBP"))
	if raw == "" {
		return stop
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > CodedHardStopGBP {
		return stop
	}
	if v < stop {
		return v
	}
	return stop
}

// Decide returns the action for one notification. enabled is the explicit
// opt-in (BILLING_CAP_ENABLED, default false). A missing budget amount does
// nothing, so a bad payload cannot stop the project. The coded £35 hard stop
// can only be lowered (payload budget or BILLING_CAP_HARD_STOP_GBP).
func Decide(n Notification, enabled, disableBilling bool) (Action, string) {
	if n.BudgetAmount <= 0 {
		return ActionNone, "budget amount is missing"
	}
	stop := HardStopGBP(n.BudgetAmount, os.Getenv)
	if n.CostAmount < stop {
		return ActionNone, "below the hard cap"
	}
	if !enabled {
		return ActionAlertOnly, "at or over the hard cap; kill switch is not enabled, alert only"
	}
	if disableBilling {
		return ActionDisableBilling, "at or over the hard cap; billing unlink is opted in"
	}
	return ActionStopSpend, "at or over the hard cap; stop spend without unlinking billing"
}

// BudgetFromPayload decodes a budget notification JSON object.
func BudgetFromPayload(payload []byte) (Notification, error) {
	if len(strings.TrimSpace(string(payload))) == 0 {
		return Notification{}, fmt.Errorf("empty budget payload")
	}
	var n Notification
	if err := json.Unmarshal(payload, &n); err != nil {
		return Notification{}, fmt.Errorf("decode budget: %w", err)
	}
	var extra map[string]any
	if err := json.Unmarshal(payload, &extra); err == nil {
		if v, ok := extra["dry_run"].(bool); ok {
			n.DryRun = n.DryRun || v
		}
	}
	return n, nil
}
