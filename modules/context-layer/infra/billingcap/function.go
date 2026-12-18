package billingcap

import (
	"context"
	"log/slog"
	"os"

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

// HandleBudget is the CloudEvent entry point. The trigger service account
// must have roles/run.invoker on this function. The log line is the decision
// only: amounts and the action, never a message body from the corpus.
func HandleBudget(ctx context.Context, e event.Event) error {
	var msg messagePublished
	if err := e.DataAs(&msg); err != nil {
		return err
	}
	cfg := ConfigFromEnv(os.Getenv)
	if _, err := BudgetFromPayload(msg.Message.Data); err != nil {
		slog.Error("billing-cap ignored notification", "err", err)
		return nil
	}
	return Handle(ctx, msg.Message.Data, cfg, NewStopper(cfg))
}
