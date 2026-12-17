package async

import (
	"context"
	"time"
)

type contextKey struct{}

type maxReadConcurrencyKey struct{}

func WithQueryTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return context.WithValue(ctx, contextKey{}, timeout)
}

func IsAsyncQuery(ctx context.Context) bool {
	_, ok := ctx.Value(contextKey{}).(time.Duration)
	return ok
}

func QueryTimeout(ctx context.Context) time.Duration {
	timeout, _ := ctx.Value(contextKey{}).(time.Duration)
	return timeout
}

// WithMaxReadConcurrency limits how many read requests the query runs in the
// query-backends at a time.
func WithMaxReadConcurrency(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, maxReadConcurrencyKey{}, n)
}

func MaxReadConcurrency(ctx context.Context) int {
	n, _ := ctx.Value(maxReadConcurrencyKey{}).(int)
	return n
}
