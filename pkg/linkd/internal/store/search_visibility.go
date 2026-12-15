package store

import "context"

type searchVisibilityKey struct{}

// WithSearchVisibility marks an operator request that must be readable on return.
// Background Lifecycle ingestion keeps its normal asynchronous refresh behavior.
func WithSearchVisibility(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchVisibilityKey{}, true)
}

// RequiresSearchVisibility reports whether the caller needs search visibility before acknowledgment.
func RequiresSearchVisibility(ctx context.Context) bool {
	requested, _ := ctx.Value(searchVisibilityKey{}).(bool)
	return requested
}
