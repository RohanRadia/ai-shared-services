package worker

import (
	"testing"
	"time"
)

func TestParseStatmRSS(t *testing.T) {
	if n := parseStatmRSS([]byte("12345 100 0 0 0 0 0\n"), 4096); n != 100*4096 {
		t.Fatalf("got %d", n)
	}
	if n := parseStatmRSS([]byte("bad"), 4096); n != 0 {
		t.Fatalf("short input must be 0, got %d", n)
	}
}

func TestVitalsSnapshot(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	v := NewVitals()
	v.now = func() time.Time { return now }
	v.Landed("whatsapp")
	v.SetConnected("whatsapp", true)
	v.now = func() time.Time { return now.Add(12 * time.Second) }
	ages, conn := v.Snapshot("whatsapp", "email")
	if ages["whatsapp"] != 12 {
		t.Fatalf("whatsapp age = %d", ages["whatsapp"])
	}
	if ages["email"] != -1 {
		t.Fatalf("email age = %d, want -1", ages["email"])
	}
	if !conn["whatsapp"] {
		t.Fatal("whatsapp should be connected")
	}
}
