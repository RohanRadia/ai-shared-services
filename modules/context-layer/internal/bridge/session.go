package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	_ "modernc.org/sqlite"
)

// OpenSession opens the whatsmeow SQL store in dir.
//
// The file is the linked-device session. Losing it means pairing again, so
// dir has to be a persistent disk, not the container's writable layer.
func OpenSession(ctx context.Context, dir string) (*sqlstore.Container, error) {
	if err := ValidateSessionDir(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create session dir: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", filepath.Join(abs, "session.db"))
	container, err := sqlstore.New(ctx, "sqlite", dsn, waLog.Noop)
	if err != nil {
		return nil, fmt.Errorf("open whatsapp session store: %w", err)
	}
	return container, nil
}

// IsPaired reports whether the session in dir already has a linked device. It
// opens the store read-mostly and never shows or creates a pairing code.
func IsPaired(ctx context.Context, dir string) (bool, error) {
	container, err := OpenSession(ctx, dir)
	if err != nil {
		return false, err
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		return false, fmt.Errorf("whatsapp device: %w", err)
	}
	return dev.ID != nil, nil
}
