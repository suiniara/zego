package logger

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type groupOrAttrs struct {
	group string
	attrs []slog.Attr
}

type slogHandler struct {
	core zapcore.Core
	goas []groupOrAttrs
}

// NewSlogHandler returns an slog.Handler backed by core.
// If core is nil, a no-op zapcore.Core is used.
func NewSlogHandler(core zapcore.Core) slog.Handler {
	if core == nil {
		core = zapcore.NewNopCore()
	}
	return &slogHandler{core: core}
}

func (h *slogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.core.Enabled(toZapLevel(level))
}

func (h *slogHandler) Handle(_ context.Context, r slog.Record) error {
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}

	entry := zapcore.Entry{
		Level:   toZapLevel(r.Level),
		Time:    t,
		Message: r.Message,
	}
	if r.PC != 0 {
		frames := runtime.CallersFrames([]uintptr{r.PC})
		frame, _ := frames.Next()
		if frame.File != "" || frame.Line != 0 {
			entry.Caller = zapcore.NewEntryCaller(r.PC, frame.File, frame.Line, true)
		}
	}

	ce := h.core.Check(entry, nil)
	if ce == nil {
		return nil
	}

	var recordAttrs []slog.Attr
	if n := r.NumAttrs(); n > 0 {
		recordAttrs = make([]slog.Attr, 0, n)
		r.Attrs(func(a slog.Attr) bool {
			recordAttrs = append(recordAttrs, a)
			return true
		})
	}

	fields := buildSlogFields(h.goas, recordAttrs)
	ce.Write(fields...)
	return nil
}

func (h *slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	next := make([]groupOrAttrs, len(h.goas)+1)
	copy(next, h.goas)
	next[len(h.goas)] = groupOrAttrs{attrs: slices.Clone(attrs)}
	return &slogHandler{
		core: h.core,
		goas: next,
	}
}

func (h *slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := make([]groupOrAttrs, len(h.goas)+1)
	copy(next, h.goas)
	next[len(h.goas)] = groupOrAttrs{group: name}
	return &slogHandler{
		core: h.core,
		goas: next,
	}
}

func toZapLevel(level slog.Level) zapcore.Level {
	switch {
	case level < slog.LevelInfo:
		return zapcore.DebugLevel
	case level < slog.LevelWarn:
		return zapcore.InfoLevel
	case level < slog.LevelError:
		return zapcore.WarnLevel
	default:
		return zapcore.ErrorLevel
	}
}

func buildSlogFields(items []groupOrAttrs, recordAttrs []slog.Attr) []zap.Field {
	var fields []zap.Field
	for i, item := range items {
		if item.group != "" {
			nested := buildSlogFields(items[i+1:], recordAttrs)
			if len(nested) > 0 {
				fields = append(fields, zap.Dict(item.group, nested...))
			}
			return fields
		}
		fields = appendAttrsAsFields(fields, item.attrs)
	}
	return appendAttrsAsFields(fields, recordAttrs)
}

func appendAttrsAsFields(dst []zap.Field, attrs []slog.Attr) []zap.Field {
	for _, a := range attrs {
		dst = appendAttrAsFields(dst, a)
	}
	return dst
}

func appendAttrAsFields(dst []zap.Field, attr slog.Attr) []zap.Field {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return dst
	}

	switch attr.Value.Kind() {
	case slog.KindBool:
		return append(dst, zap.Bool(attr.Key, attr.Value.Bool()))
	case slog.KindDuration:
		return append(dst, zap.Duration(attr.Key, attr.Value.Duration()))
	case slog.KindFloat64:
		return append(dst, zap.Float64(attr.Key, attr.Value.Float64()))
	case slog.KindInt64:
		return append(dst, zap.Int64(attr.Key, attr.Value.Int64()))
	case slog.KindString:
		return append(dst, zap.String(attr.Key, attr.Value.String()))
	case slog.KindTime:
		return append(dst, zap.Time(attr.Key, attr.Value.Time()))
	case slog.KindUint64:
		return append(dst, zap.Uint64(attr.Key, attr.Value.Uint64()))
	case slog.KindGroup:
		nested := appendAttrsAsFields(nil, attr.Value.Group())
		if len(nested) == 0 {
			return dst
		}
		if attr.Key == "" {
			return append(dst, nested...)
		}
		return append(dst, zap.Dict(attr.Key, nested...))
	case slog.KindAny, slog.KindLogValuer:
		v := attr.Value.Any()
		if err, ok := v.(error); ok {
			return append(dst, zap.NamedError(attr.Key, err))
		}
		return append(dst, zap.Any(attr.Key, v))
	default:
		return append(dst, zap.Any(attr.Key, attr.Value.Any()))
	}
}
