package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"go.mau.fi/whatsmeow"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
)

// attachWhatsAppDispatch is the WhatsApp dispatcher: a logical path inside the
// one worker process, next to the bridge that owns the session (F04 / D9,
// residual R-VM; no separate unit or service account). It is attached only on
// WHATSAPP_DISPATCH_ENABLED=true and is inert even then: nothing is claimed, no
// presence, typing or send call is made, until the owner enables the whatsapp
// control row (disabled by default) and the dispatcher database role exists
// (it does not). It opens no pool of its own: it shares the one dispatcher pair
// with the mail dispatcher (acquireDispatchStores). Without the role the bridge
// runs exactly as before. The returned func stops the loop and releases the
// pools; the caller defers it.
func attachWhatsAppDispatch(ctx context.Context, cfg config.Config, runner *bridge.Runner, writer *store.Store) func() {
	if !cfg.WhatsAppDispatch {
		return func() {}
	}
	disp, _, release, err := acquireDispatchStores(ctx, cfg)
	if err != nil {
		reason := "dispatcher store is not available"
		if errors.Is(err, errDispatchRole) {
			reason = "dispatcher database role is not configured"
		}
		slog.Info("whatsapp dispatcher not started", "reason", reason, "err", err)
		return func() {}
	}
	// MS-10 AC2: WhatsApp self-chat approval is OFF unless SELFCHAT_APPROVAL_ENABLED=true
	// (default false). With Self nil the dispatcher sends no approval preview, acts on no
	// YES or NO and records no approval; the bridge's self-chat hook is not attached.
	d := &wadispatch.Dispatcher{DB: disp, Land: writer, Self: selfChatDB(cfg.SelfChatApproval, disp)}
	runner.Attach = func(c *whatsmeow.Client) {
		var self = c.Store.ID
		if self == nil {
			return
		}
		d.Attach(c, *self)
		d.SetSelfLID(c.Store.LID)
	}
	if d.Self != nil {
		runner.SelfChat = d
	}
	runner.Detach = d.Detach
	runner.OnConnected = d.Announce
	runner.Signals = func(ctx context.Context, s bridge.Signal) { d.Guard(ctx, s.Kind) }

	lctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.Loop(lctx, 0, 0)
	}()
	return func() {
		cancel()
		wg.Wait()
		release()
	}
}

// selfChatDB is the one place the self-chat approval surface is wired in. Disabled, it
// returns a nil interface: nothing downstream can approve through the self-chat.
func selfChatDB(enabled bool, db wadispatch.SelfChatDB) wadispatch.SelfChatDB {
	if !enabled {
		return nil
	}
	return db
}
