package store

import (
	"context"
	"strings"
)

type actorKey struct{}

// WithActor records the authenticated MCP client for task writes in this ctx.
func WithActor(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, actorKey{}, strings.TrimSpace(client))
}

// Actor returns the client name set by WithActor.
func Actor(ctx context.Context) string {
	v, _ := ctx.Value(actorKey{}).(string)
	return v
}
