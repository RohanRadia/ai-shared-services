package fit

import "testing"

func TestR93_DispatchLoopsLogOutcomeCodesAndMailUsesWriteAheadMID(t *testing.T) {
	mail := read(t, "cmd/context/worker_mail.go")
	mustContain(t, "worker_mail.go logs dispatch codes", mail, `slog.Info("mail dispatch", "code", res.Code)`)

	wa := read(t, "internal/wadispatch/dispatch.go")
	mustContain(t, "wadispatch Loop logs dispatch codes", wa, `slog.Info("whatsapp dispatch", "code", res.Code)`)

	disp := read(t, "internal/maildispatch/dispatch.go")
	mustContain(t, "maildispatch uses claimed write-ahead Message-ID", disp,
		"if row.ProviderID != \"\" {", "mid = row.ProviderID")
}
