package config

import (
	"strings"
	"testing"
	"time"
)

func TestIMAPTLSOffIsRefusedForRemoteHost(t *testing.T) {
	t.Setenv("IMAP_HOST", "imap.mail.me.com")
	t.Setenv("IMAP_TLS", "false")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "IMAP_TLS=false") {
		t.Fatalf("Load = %v, want IMAP_TLS=false refused", err)
	}
	t.Setenv("IMAP_HOST", "127.0.0.1")
	if _, err := Load(); err != nil {
		t.Fatalf("loopback with IMAP_TLS=false: %v", err)
	}
}

func TestIMAPTLSDefaultsOn(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.IMAPTLS || c.IMAPAllowPlaintext {
		t.Fatalf("defaults tls=%v allowPlaintext=%v, want true,false", c.IMAPTLS, c.IMAPAllowPlaintext)
	}
}

func TestIdleRefreshCeiling(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"8m", true}, {"5m", true}, {"481s", false}, {"9m", false}, {"15m", false}} {
		t.Setenv("IDLE_REFRESH", tc.v)
		_, err := Load()
		if (err == nil) != tc.ok {
			t.Errorf("IDLE_REFRESH=%s: err=%v, want ok=%v", tc.v, err, tc.ok)
		}
	}
	if MaxIMAPIdleRefresh != 8*time.Minute {
		t.Fatalf("ceiling = %s", MaxIMAPIdleRefresh)
	}
}

func TestIMAPAllowPlaintextOnlyForLoopback(t *testing.T) {
	t.Setenv("IMAP_ALLOW_PLAINTEXT", "true")
	for _, host := range []string{"imap.mail.me.com", "p01-imap.mail.me.com", "devimap", "10.0.0.5", "localhost"} {
		t.Setenv("IMAP_HOST", host)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "IMAP_ALLOW_PLAINTEXT") {
			t.Errorf("host %q: Load = %v, want IMAP_ALLOW_PLAINTEXT refused", host, err)
		}
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Setenv("IMAP_HOST", host)
		if _, err := Load(); err != nil {
			t.Errorf("host %q: %v", host, err)
		}
	}
}

// MS-11: discover mode is off by default (today's behaviour), and no override
// can re-include Junk or Trash.
func TestMS11FolderModeDefaultsAndValidation(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.IMAPFolderMode != FolderModeList || c.IMAPFolderMessageCap != 0 {
		t.Fatalf("defaults mode=%q cap=%d", c.IMAPFolderMode, c.IMAPFolderMessageCap)
	}
	t.Setenv("IMAP_FOLDER_MODE", " Discover ")
	c, err = Load()
	if err != nil || c.IMAPFolderMode != FolderModeDiscover {
		t.Fatalf("discover: %+v %v", c.IMAPFolderMode, err)
	}
	t.Setenv("IMAP_FOLDER_MODE", "all")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown IMAP_FOLDER_MODE must be refused")
	}
	t.Setenv("IMAP_FOLDER_MODE", "list")
	t.Setenv("IMAP_FOLDER_MESSAGE_CAP", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("a negative cap must be refused")
	}
}
