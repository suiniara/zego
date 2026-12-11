package logger

import (
	"context"

	"go.uber.org/zap"
)

type contextKey struct{}

// IntoContext stores l in ctx. If ctx is nil, context.Background() is used.
func IntoContext(ctx context.Context, l *zap.Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, l)
}

// FromContext retrieves the logger attached to ctx, falling back to zap.L().
func FromContext(ctx context.Context) *zap.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(contextKey{}).(*zap.Logger); ok && l != nil {
			return l
		}
	}
	return zap.L()
}

// With attaches fields to the logger stored in ctx (or zap.L()) and returns the updated context.
func With(ctx context.Context, fields ...zap.Field) context.Context {
	return IntoContext(ctx, FromContext(ctx).With(fields...))
}
