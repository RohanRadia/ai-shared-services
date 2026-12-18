// Package notesembedcap disables NOTES embedding when the Vertex £10 budget
// fires. It writes the notes-embedding-disabled secret (value "true"). It
// does not change the billing account, payment method, or trial, and it does
// not stop the worker VM (the £35 billing-cap function does that).
package notesembedcap

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// CodedNotesKillGBP is the notes-embedding kill threshold. The budget
// payload or NOTES_EMBED_KILL_GBP may only lower it.
const CodedNotesKillGBP = 10.0

// ShouldDisable reports whether this notification should disable NOTES
// embedding. Fail closed on unusable amounts: a missing budget does nothing
// (same as billing-cap); a cost at or above the effective stop disables.
func ShouldDisable(cost, budget float64, getenv func(string) string) bool {
	if budget <= 0 || math.IsNaN(budget) || math.IsInf(budget, 0) {
		return false
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return false
	}
	stop := CodedNotesKillGBP
	if budget > 0 && budget < stop {
		stop = budget
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("NOTES_EMBED_KILL_GBP"))
	if raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= CodedNotesKillGBP && v < stop {
			stop = v
		}
	}
	return cost >= stop
}

// SecretID is the Secret Manager secret the function writes.
const SecretID = "notes-embedding-disabled"

// DisabledValue is the version payload that turns Vertex off.
const DisabledValue = "true"

// Decision is a log-friendly label (never a note path or query).
func Decision(cost, budget float64, getenv func(string) string) string {
	if ShouldDisable(cost, budget, getenv) {
		return fmt.Sprintf("disable_notes_embedding cost=%.2f budget=%.2f", cost, budget)
	}
	return fmt.Sprintf("none cost=%.2f budget=%.2f", cost, budget)
}
