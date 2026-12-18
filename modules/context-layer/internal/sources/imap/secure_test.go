package imap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/server"
)

// loginCounter wraps the memory backend and counts LOGIN attempts, so a test
// can prove no credential reached the server.
type loginCounter struct {
	backend.Backend
	logins atomic.Int32
}

func (b *loginCounter) Login(ci *goimap.ConnInfo, u, p string) (backend.User, error) {
	b.logins.Add(1)
	return b.Backend.Login(ci, u, p)
}

func selfSigned(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// secureServer serves the memory backend on loopback. withTLS sets a TLS
// config (STARTTLS is then offered); implicit wraps the listener as well.
func secureServer(t *testing.T, withTLS, implicit bool) (*Source, *loginCounter) {
	t.Helper()
	be := &loginCounter{Backend: memory.New()}
	srv := server.New(be)
	srv.AllowInsecureAuth = true // a plaintext LOGIN would succeed if it were sent
	cert, pool := selfSigned(t)
	if withTLS {
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if implicit {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return &Source{
		Host: "127.0.0.1", Port: port, TLS: implicit,
		Username: "username", Password: "password",
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12},
	}, be
}

// Fitness / unit test for the refuse-plaintext rule: a server with no TLS and
// no STARTTLS must never see a LOGIN, even though it would accept one.
func TestConnectRefusesPlaintextAndSendsNoCredential(t *testing.T) {
	src, be := secureServer(t, false, false)
	c, err := src.connect(context.Background())
	if c != nil {
		_ = c.Terminate()
	}
	if !errors.Is(err, ErrPlaintextAuth) {
		t.Fatalf("connect err = %v, want ErrPlaintextAuth", err)
	}
	if n := be.logins.Load(); n != 0 {
		t.Fatalf("server saw %d LOGIN attempts on a plaintext socket, want 0", n)
	}
}

func TestConnectUpgradesWithStartTLS(t *testing.T) {
	src, be := secureServer(t, true, false)
	c, err := src.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = c.Terminate() }()
	if !c.IsTLS() {
		t.Fatal("login happened on an unencrypted connection")
	}
	if be.logins.Load() != 1 {
		t.Fatalf("logins = %d, want 1", be.logins.Load())
	}
}

func TestConnectImplicitTLS(t *testing.T) {
	src, _ := secureServer(t, true, true)
	c, err := src.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = c.Terminate() }()
}

func TestConnectUntrustedCertificateSendsNoCredential(t *testing.T) {
	src, be := secureServer(t, true, true)
	src.TLSConfig = nil // system roots do not know the test CA
	if c, err := src.connect(context.Background()); err == nil {
		_ = c.Terminate()
		t.Fatal("connect trusted a self-signed certificate")
	}
	if be.logins.Load() != 0 {
		t.Fatal("credential sent over an unverified TLS session")
	}
}

func TestAuthCapabilityRequired(t *testing.T) {
	for _, tc := range []struct {
		caps map[string]bool
		want bool
	}{
		{map[string]bool{"IMAP4rev1": true}, false},
		{map[string]bool{"LOGINDISABLED": true}, false},
		{map[string]bool{"AUTH=PLAIN": true}, true},
		{map[string]bool{"AUTH=LOGIN": true}, true},
		{map[string]bool{"AUTH=XOAUTH2": true}, false},
	} {
		if got := authAdvertised(tc.caps); got != tc.want {
			t.Errorf("authAdvertised(%v) = %v, want %v", tc.caps, got, tc.want)
		}
	}
}

func TestDialerTimeoutAndKeepAlive(t *testing.T) {
	d := (&Source{}).dialer()
	if d.Timeout != 10*time.Second || d.KeepAlive != 30*time.Second {
		t.Fatalf("dialer timeout=%s keepalive=%s, want 10s and 30s", d.Timeout, d.KeepAlive)
	}
}

func TestDialHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := &Source{Host: "127.0.0.1", Port: 9, TLS: true}
	if _, err := src.dial(ctx); err == nil {
		t.Fatal("dial ignored a cancelled context")
	}
}
