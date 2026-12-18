// Package gcpsecret reads Secret Manager secrets with the VM or Cloud Run
// service account, over REST, with no client library. Secret values are
// returned to the caller and never logged here.
package gcpsecret

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Endpoints are variables so tests can point them at httptest servers.
var (
	SecretManagerURL   = "https://secretmanager.googleapis.com/v1/"
	MetadataTokenURL   = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	MetadataProjectURL = "http://metadata.google.internal/computeMetadata/v1/project/project-id"
)

var bareName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// Fetch returns the payload of a secret version. resource is
// projects/P/secrets/S, projects/P/secrets/S/versions/V, or a bare secret
// name S (the project is then read from the metadata server, so a unit file
// does not need to carry it). Without a version, the latest is read.
func Fetch(ctx context.Context, resource string) ([]byte, error) {
	resource = strings.Trim(strings.TrimSpace(resource), "/")
	if bareName.MatchString(resource) {
		project, err := metadataText(ctx, MetadataProjectURL)
		if err != nil {
			return nil, fmt.Errorf("metadata project id: %w", err)
		}
		resource = "projects/" + project + "/secrets/" + resource
	}
	if !strings.HasPrefix(resource, "projects/") || !strings.Contains(resource, "/secrets/") {
		return nil, errors.New("secret resource must look like projects/P/secrets/S")
	}
	if !strings.Contains(resource, "/versions/") {
		resource += "/versions/latest"
	}
	token, err := metadataToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("metadata token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, SecretManagerURL+resource+":access", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	body, status, err := do(req, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("secret manager: %w", err)
	}
	if status != http.StatusOK {
		// The body can echo the resource name; it never carries the payload on error.
		return nil, fmt.Errorf("secret manager status %d", status)
	}
	var decoded struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("secret manager response: %w", err)
	}
	out, err := base64.StdEncoding.DecodeString(decoded.Payload.Data)
	if err != nil {
		return nil, fmt.Errorf("secret payload: %w", err)
	}
	return out, nil
}

func metadataText(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	body, status, err := do(req, 3*time.Second)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d", status)
	}
	v := strings.TrimSpace(string(body))
	if !regexp.MustCompile(`^[a-z][a-z0-9:.-]{4,60}$`).MatchString(v) {
		return "", errors.New("unexpected project id")
	}
	return v, nil
}

func metadataToken(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, MetadataTokenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	body, status, err := do(req, 3*time.Second)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d", status)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", err
	}
	if tok.AccessToken == "" {
		return "", errors.New("empty access token")
	}
	return tok.AccessToken, nil
}

func do(req *http.Request, timeout time.Duration) ([]byte, int, error) {
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return body, resp.StatusCode, err
}

// ProjectID reads the project id from the metadata server (VM only).
func ProjectID(ctx context.Context) (string, error) {
	return metadataText(ctx, MetadataProjectURL)
}

// AccessToken returns the runtime service account's OAuth access token from the metadata
// server. The ops jobs (ADR-0016) present it as the password of their Cloud SQL IAM
// database user; it is held in memory only and never logged.
func AccessToken(ctx context.Context) (string, error) {
	return metadataToken(ctx)
}
