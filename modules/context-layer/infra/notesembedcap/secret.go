package notesembedcap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Endpoints are variables so tests can point them at httptest servers.
var (
	SecretManagerURL = "https://secretmanager.googleapis.com/v1/"
	MetadataTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	HTTPClient       = http.DefaultClient
)

// AddSecretVersion adds a Secret Manager version with the given payload.
func AddSecretVersion(ctx context.Context, project, secret, value string) error {
	token, err := metadataToken(ctx)
	if err != nil {
		return fmt.Errorf("metadata token: %w", err)
	}
	body, err := json.Marshal(map[string]any{
		"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(value))},
	})
	if err != nil {
		return err
	}
	url := SecretManagerURL + "projects/" + project + "/secrets/" + secret + ":addVersion"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("secret manager: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("secret manager status %d", resp.StatusCode)
	}
	return nil
}

func metadataToken(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, MetadataTokenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(b, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	return tok.AccessToken, nil
}

// getenv default used only so tests can inject; production uses os.Getenv via HandleBudget.
var _ = os.Getenv
