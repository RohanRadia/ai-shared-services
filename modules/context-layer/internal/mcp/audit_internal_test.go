package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRefreshFailureKeepsTokens(t *testing.T) {
	s := &Server{gate: newGate(AuthConfig{LegacyToken: "tok", RatePerMinute: 10, IPRatePerMinute: 10})}
	for i := 0; i < 10; i++ {
		s.noteRefreshFailure(errors.New("metadata down"))
	}
	name, ok, _ := s.gate.authenticate("tok")
	if !ok || name != "legacy" {
		t.Fatalf("refresh failure opened or dropped auth: %q %v", name, ok)
	}
	if s.refreshFailures != 10 {
		t.Fatalf("failures %d", s.refreshFailures)
	}
}

func TestToolAuditOmitsArguments(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s := &Server{gate: newGate(AuthConfig{
		Clients:         []ClientCredential{scopedClient("auditor", "tok", Templates()[TemplateExisting], time.Time{})},
		RatePerMinute:   10,
		IPRatePerMinute: 10,
	})}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"documents":[{"title":"hidden body"}]}`)
	})
	srv := httptest.NewServer(s.protect(next))
	t.Cleanup(srv.Close)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"super-secret-phrase"}}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	log := buf.String()
	if !strings.Contains(log, `"tool":"search"`) || !strings.Contains(log, `"client":"auditor"`) {
		t.Fatalf("audit log missing fields: %s", log)
	}
	if strings.Contains(log, "super-secret-phrase") || strings.Contains(log, "hidden body") || strings.Contains(log, "Bearer") {
		t.Fatalf("audit log leaked content: %s", log)
	}
	var row map[string]any
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "mcp.audit") {
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
		}
	}
	if row["result_bytes"] == nil {
		t.Fatalf("result_bytes missing: %s", log)
	}
}
