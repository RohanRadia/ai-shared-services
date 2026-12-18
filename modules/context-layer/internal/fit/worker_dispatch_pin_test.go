package fit

import (
	"strings"
	"testing"
)

// Round 85 / t422u: dispatch flags and SEND_FROM live in VM metadata, never
// the unit (ForceNew). They default off / empty and sit on the alert-bridge
// deny-list so a flip always emails.
func TestWorkerDispatchFlagsAreMetadataNotUnit(t *testing.T) {
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f),
			"MAIL_DISPATCH", "WHATSAPP_DISPATCH", "SEND_FROM",
			"context-mail-dispatch-enabled", "context-whatsapp-dispatch-enabled", "context-send-from-address",
			"mail_dispatch_enabled", "whatsapp_dispatch_enabled", "send_from_address")
	}
	inst := tfFiles(t)["vm.tf"]
	meta := norm(block(t, inst, "metadata = {"))
	mustContain(t, "instance metadata", meta,
		"context-mail-dispatch-enabled     = tostring(var.mail_dispatch_enabled)",
		"context-whatsapp-dispatch-enabled = tostring(var.whatsapp_dispatch_enabled)",
		"context-send-from-address         = var.send_from_address",
	)
	ign := block(t, inst, "lifecycle {")
	if strings.Contains(ign, "context-mail-dispatch-enabled") ||
		strings.Contains(ign, "context-whatsapp-dispatch-enabled") ||
		strings.Contains(ign, "context-send-from-address") ||
		strings.Contains(ign, "ignore_changes = [metadata]") ||
		strings.Contains(ign, "ignore_changes = [metadata,") {
		t.Errorf("dispatch metadata must not be in ignore_changes (lifecycle=%q)", ign)
	}
	deny := modifiedKeyDenyList(t, bridgeNoticeClause(t))
	for _, k := range []string{"context-mail-dispatch-enabled", "context-whatsapp-dispatch-enabled", "context-send-from-address"} {
		if !deny[k] {
			t.Errorf("bridge_vm_notice_clause deny-list missing %q", k)
		}
	}
	g := read(t, "internal/worker/dispatchgate.go")
	mustContain(t, "dispatchgate.go", g,
		`MailDispatchMetadataKey     = "context-mail-dispatch-enabled"`,
		`WhatsAppDispatchMetadataKey = "context-whatsapp-dispatch-enabled"`,
		`SendFromMetadataKey         = "context-send-from-address"`,
		`OwnerSendFromEmailEnv = "OWNER_SEND_FROM_EMAIL"`,
		"computeMetadata/v1/instance/attributes/",
	)
	vars := tfFiles(t)["variables.tf"]
	mustContain(t, "variables.tf", vars,
		`default     = false`,
		`var.send_from_address == "" || can(regex(`,
	)
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "worker.go", w,
		"cfg.MailDispatch = worker.MailDispatchGate{}.Enabled(ctx)",
		"cfg.WhatsAppDispatch = worker.WhatsAppDispatchGate{}.Enabled(ctx)",
		"cfg.SendFromAddress = worker.SendFromGate{}.Address(ctx)",
	)
}
