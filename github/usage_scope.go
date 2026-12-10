package github

import "context"

type usageScopeKey struct{}

// WithScope returns a context that carries the usage-accounting scope — the
// name of the engine scan or poll phase on whose behalf requests are made
// (#2664). The scope is read by (*Client).ScopedFromContext; it is purely an
// attribution label and changes nothing about a request.
func WithScope(ctx context.Context, scope string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, usageScopeKey{}, scope)
}

// ScopeFrom returns the scope WithScope stored in ctx, or "" when there is none.
func ScopeFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(usageScopeKey{}).(string)
	return s
}
