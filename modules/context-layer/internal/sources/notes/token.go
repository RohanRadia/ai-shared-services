package notes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/example-org/ai-context-layer/internal/gcpsecret"
)

// GitHubReadTokenSecret is the Secret Manager name created in VL-04
// Terraform. This package only reads it.
const GitHubReadTokenSecret = "github-context-read-token"

const (
	secretsEnv         = "WORKER_SECRETS"
	secretsFromManager = "secretmanager"
)

// GitHubToken returns the Contents:R PAT from the environment or, when
// WORKER_SECRETS=secretmanager, from Secret Manager (memory only).
func GitHubToken(ctx context.Context) (string, error) {
	switch {
	case os.Getenv("NOTES_GITHUB_TOKEN") != "":
		return strings.TrimSpace(os.Getenv("NOTES_GITHUB_TOKEN")), nil
	case os.Getenv("NOTES_GITHUB_TOKEN_FILE") != "":
		b, err := os.ReadFile(os.Getenv("NOTES_GITHUB_TOKEN_FILE"))
		if err != nil {
			return "", fmt.Errorf("read NOTES_GITHUB_TOKEN_FILE: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	case os.Getenv("NOTES_GITHUB_TOKEN_SECRET") != "":
		b, err := gcpsecret.Default.Get(ctx, os.Getenv("NOTES_GITHUB_TOKEN_SECRET"))
		if err != nil {
			return "", fmt.Errorf("fetch notes github token: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	case os.Getenv(secretsEnv) == secretsFromManager:
		b, err := gcpsecret.Default.Get(ctx, GitHubReadTokenSecret)
		if err != nil {
			return "", fmt.Errorf("fetch %s: %w", GitHubReadTokenSecret, err)
		}
		return strings.TrimSpace(string(b)), nil
	default:
		return "", errors.New("NOTES_GITHUB_TOKEN, NOTES_GITHUB_TOKEN_FILE, NOTES_GITHUB_TOKEN_SECRET or WORKER_SECRETS=secretmanager is required")
	}
}

// RefreshGitHubToken re-reads the Secret Manager token after a 401, at most
// once per gcpsecret.RefreshInterval. Environment-provided tokens are left
// alone.
func RefreshGitHubToken(ctx context.Context) {
	name := os.Getenv("NOTES_GITHUB_TOKEN_SECRET")
	if name == "" && os.Getenv(secretsEnv) == secretsFromManager &&
		os.Getenv("NOTES_GITHUB_TOKEN") == "" && os.Getenv("NOTES_GITHUB_TOKEN_FILE") == "" {
		name = GitHubReadTokenSecret
	}
	if name == "" {
		return
	}
	_, _ = gcpsecret.Default.Refresh(ctx, name)
}
