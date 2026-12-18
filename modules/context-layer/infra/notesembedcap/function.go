package notesembedcap

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/functions-framework-go/functions"
	"github.com/cloudevents/sdk-go/v2/event"
)

func init() {
	functions.CloudEvent("HandleBudget", HandleBudget)
}

type messagePublished struct {
	Message struct {
		Data []byte `json:"data"`
	} `json:"message"`
}

// Notification is the Cloud Billing Pub/Sub payload (amounts in the budget currency).
type Notification struct {
	CostAmount   float64 `json:"costAmount"`
	BudgetAmount float64 `json:"budgetAmount"`
	CurrencyCode string  `json:"currencyCode"`
}

// BudgetFromPayload decodes a billing budget notification.
func BudgetFromPayload(payload []byte) (Notification, error) {
	if len(strings.TrimSpace(string(payload))) == 0 {
		return Notification{}, fmt.Errorf("empty budget payload")
	}
	var n Notification
	if err := json.Unmarshal(payload, &n); err != nil {
		return Notification{}, fmt.Errorf("decode budget: %w", err)
	}
	return n, nil
}

// SecretAdder writes a Secret Manager version. Tests inject a fake.
type SecretAdder func(ctx context.Context, project, secret, value string) error

// HandleBudget is the Pub/Sub-triggered entry point. It adds the
// notes-embedding-disabled secret version "true" when the £10 cap fires.
func HandleBudget(ctx context.Context, e event.Event) error {
	var msg messagePublished
	if err := e.DataAs(&msg); err != nil {
		return err
	}
	return Handle(ctx, msg.Message.Data, os.Getenv, AddSecretVersion)
}

// Handle decodes the payload and, if ShouldDisable, writes the kill flag.
func Handle(ctx context.Context, payload []byte, getenv func(string) string, add SecretAdder) error {
	n, err := BudgetFromPayload(payload)
	if err != nil {
		slog.Error("notes-embed-cap ignored notification", "err", err)
		return nil
	}
	slog.Info("notes-embed-cap " + Decision(n.CostAmount, n.BudgetAmount, getenv))
	if !ShouldDisable(n.CostAmount, n.BudgetAmount, getenv) {
		return nil
	}
	project := ""
	if getenv != nil {
		project = strings.TrimSpace(getenv("GOOGLE_CLOUD_PROJECT"))
		if project == "" {
			project = strings.TrimSpace(getenv("GCP_PROJECT"))
		}
	}
	if project == "" {
		return fmt.Errorf("notes-embed-cap: GOOGLE_CLOUD_PROJECT is required to write the disable secret")
	}
	if add == nil {
		add = AddSecretVersion
	}
	return add(ctx, project, SecretID, DisabledValue)
}
