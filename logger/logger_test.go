package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/suiniara/zego/buildinfo"
)

type logEntry struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Seq    int    `json:"seq"`
	Caller string `json:"caller"`
}

func readJSONLines(t *testing.T, path string) []logEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var entries []logEntry
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("unmarshal line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	return entries
}

func readRawJSONLines(t *testing.T, data string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return nil
	}
	var entries []map[string]any
	for line := range strings.SplitSeq(trimmed, "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal line %q: %v", line, err)
		}
		entries = append(entries, m)
	}
	return entries
}

func TestHighFrequencySplitAndFlush(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.Level = "info"
	cfg.Format = "json"
	cfg.Sampling = false

	l, cleanup, err := New(cfg, WithConsoleOutput(nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const count = 500
	for i := range count {
		l.Info("info-msg", zap.Int("seq", i))
		l.Error("error-msg", zap.Int("seq", i))
	}

	// Must flush 100% of buffered data and release crash.log handle.
	cleanup()
	// Verify cleanup is idempotent.
	cleanup()

	infoEntries := readJSONLines(t, filepath.Join(dir, "info.log"))
	if len(infoEntries) != count {
		t.Fatalf("expected %d info entries, got %d", count, len(infoEntries))
	}
	for _, e := range infoEntries {
		if e.Level != "info" {
			t.Fatalf("unexpected level in info.log: %+v", e)
		}
	}

	errEntries := readJSONLines(t, filepath.Join(dir, "error.log"))
	if len(errEntries) != count {
		t.Fatalf("expected %d error entries, got %d", count, len(errEntries))
	}
	for _, e := range errEntries {
		if e.Level != "error" {
			t.Fatalf("unexpected level in error.log: %+v", e)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "crash.log")); err != nil {
		t.Fatalf("expected crash.log to exist: %v", err)
	}
}

func TestSampling(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.Level = "info"
	cfg.Sampling = true

	l, cleanup, err := New(cfg, WithConsoleOutput(nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for range 300 {
		l.Info("repeated-message")
	}
	cleanup()

	entries := readJSONLines(t, filepath.Join(dir, "info.log"))
	if len(entries) < 100 || len(entries) >= 300 {
		t.Fatalf("expected sampled entry count in [100, 300), got %d", len(entries))
	}
}

func TestDisableFileLoggingAndFileLoggingEnabled(t *testing.T) {
	for _, dir := range []string{"", " ", "off", "OFF", "none", "NONE"} {
		t.Run("dir="+dir, func(t *testing.T) {
			workDir := t.TempDir()
			t.Chdir(workDir)

			cfg := DefaultConfig()
			cfg.Dir = dir
			if cfg.FileLoggingEnabled() {
				t.Fatalf("FileLoggingEnabled(%q) = true, want false", dir)
			}

			l, cleanup, err := New(cfg, WithConsoleOutput(io.Discard))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			l.Info("console only")
			cleanup()

			if _, err := os.Stat(filepath.Join(workDir, "logs")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected logs directory not to exist, got err=%v", err)
			}
		})
	}

	cfg := DefaultConfig()
	if !cfg.FileLoggingEnabled() {
		t.Fatal("DefaultConfig().FileLoggingEnabled() = false, want true")
	}
}

func TestDynamicLevelUpdatesConsoleAndSplitFiles(t *testing.T) {
	dir := t.TempDir()
	var consoleBuf bytes.Buffer

	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.Level = "info"
	cfg.Format = "json"
	cfg.Sampling = false

	l, atomicLevel, cleanup, err := NewWithLevel(cfg, WithConsoleOutput(&consoleBuf))
	if err != nil {
		t.Fatalf("NewWithLevel: %v", err)
	}

	l.Debug("dbg-before")
	l.Info("info-1")

	atomicLevel.SetLevel(zapcore.DebugLevel)
	l.Debug("dbg-after")

	atomicLevel.SetLevel(zapcore.ErrorLevel)
	l.Warn("warn-suppressed")
	l.Error("err-kept")

	cleanup()

	consoleEntries := readRawJSONLines(t, consoleBuf.String())
	if len(consoleEntries) != 3 {
		t.Fatalf("console entries = %d, want 3 (%s)", len(consoleEntries), consoleBuf.String())
	}
	wantMsgs := []string{"info-1", "dbg-after", "err-kept"}
	for i, want := range wantMsgs {
		if consoleEntries[i]["msg"] != want {
			t.Fatalf("console entry[%d].msg = %v, want %q", i, consoleEntries[i]["msg"], want)
		}
	}

	infoEntries := readJSONLines(t, filepath.Join(dir, "info.log"))
	if len(infoEntries) != 2 || infoEntries[0].Msg != "info-1" || infoEntries[1].Msg != "dbg-after" {
		t.Fatalf("unexpected info.log entries: %+v", infoEntries)
	}

	errEntries := readJSONLines(t, filepath.Join(dir, "error.log"))
	if len(errEntries) != 1 || errEntries[0].Msg != "err-kept" {
		t.Fatalf("unexpected error.log entries: %+v", errEntries)
	}
}

func TestDisableGlobalAndDisableConsoleOptions(t *testing.T) {
	origZap := zap.L()
	origSlog := slog.Default()
	origLogFlags := log.Flags()

	var consoleBuf bytes.Buffer
	cfg := DefaultConfig()
	cfg.Dir = "off"
	cfg.DisableConsole = true

	l, _, cleanup, err := NewWithLevel(cfg, WithConsoleOutput(&consoleBuf), WithDisableGlobal())
	if err != nil {
		t.Fatalf("NewWithLevel: %v", err)
	}
	defer cleanup()

	l.Error("should-be-dropped")
	if consoleBuf.Len() != 0 {
		t.Fatalf("expected empty console buffer when DisableConsole=true, got %q", consoleBuf.String())
	}
	if zap.L() != origZap {
		t.Fatal("WithDisableGlobal() mutated zap.L()")
	}
	if slog.Default() != origSlog {
		t.Fatal("WithDisableGlobal() mutated slog.Default()")
	}
	if log.Flags() != origLogFlags {
		t.Fatal("WithDisableGlobal() mutated stdlib log flags")
	}
}

func TestSlogDefaultBridgeGroupsAndRestore(t *testing.T) {
	origZap := zap.L()
	origSlog := slog.Default()
	origLogFlags := log.Flags()
	origLogPrefix := log.Prefix()

	var consoleBuf bytes.Buffer
	cfg := DefaultConfig()
	cfg.Dir = "off"
	cfg.Level = "info"
	cfg.Format = "json"
	cfg.Sampling = false

	_, atomicLevel, cleanup, err := NewWithLevel(cfg, WithConsoleOutput(&consoleBuf))
	if err != nil {
		t.Fatalf("NewWithLevel: %v", err)
	}

	slog.Debug("slog-debug-filtered")
	slog.With("svc", "api").
		WithGroup("req").
		With("id", "req-1").
		WithGroup("meta").
		Info("handled",
			slog.Int("status", 200),
			slog.Any("err", errors.New("soft-warn")),
			slog.Any("build", buildinfo.Get()),
			slog.Group("", slog.String("inline", "yes")),
			slog.Group("empty_group"),
			slog.Attr{},
		)

	// Empty group chain must be omitted when no non-empty attributes exist.
	slog.Default().WithGroup("empty_outer").WithGroup("empty_inner").Info("no-attrs")

	// Dynamic level change affects slog.Default() as well.
	atomicLevel.SetLevel(zapcore.DebugLevel)
	slog.Debug("slog-debug-enabled")

	cleanup()

	if zap.L() != origZap {
		t.Fatal("cleanup did not restore zap.L()")
	}
	if slog.Default() != origSlog {
		t.Fatal("cleanup did not restore slog.Default()")
	}
	if log.Flags() != origLogFlags || log.Prefix() != origLogPrefix {
		t.Fatalf("cleanup did not restore stdlib log flags/prefix: got (%d, %q), want (%d, %q)", log.Flags(), log.Prefix(), origLogFlags, origLogPrefix)
	}

	entries := readRawJSONLines(t, consoleBuf.String())
	if len(entries) != 3 {
		t.Fatalf("slog entries = %d, want 3 (%s)", len(entries), consoleBuf.String())
	}

	first := entries[0]
	if first["msg"] != "handled" || first["svc"] != "api" || first["caller"] == "" {
		t.Fatalf("unexpected first slog entry: %#v", first)
	}
	req, ok := first["req"].(map[string]any)
	if !ok || req["id"] != "req-1" {
		t.Fatalf("unexpected req group: %#v", first["req"])
	}
	meta, ok := req["meta"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected req.meta group: %#v", req["meta"])
	}
	if meta["status"] != float64(200) || meta["err"] != "soft-warn" || meta["inline"] != "yes" {
		t.Fatalf("unexpected meta fields: %#v", meta)
	}
	if _, hasEmpty := meta["empty_group"]; hasEmpty {
		t.Fatalf("empty_group should have been omitted: %#v", meta)
	}
	buildMap, ok := meta["build"].(map[string]any)
	if !ok || buildMap["go_version"] == "" {
		t.Fatalf("expected resolved buildinfo.LogValue group, got %#v", meta["build"])
	}

	second := entries[1]
	if _, hasEmptyOuter := second["empty_outer"]; hasEmptyOuter {
		t.Fatalf("empty_outer should have been omitted: %#v", second)
	}

	third := entries[2]
	if third["msg"] != "slog-debug-enabled" || third["level"] != "debug" {
		t.Fatalf("unexpected third slog entry: %#v", third)
	}
}

func TestContextHelpers(t *testing.T) {
	if got := FromContext(context.TODO()); got != zap.L() {
		t.Fatalf("FromContext(empty) = %p, want zap.L() %p", got, zap.L())
	}

	var buf bytes.Buffer
	cfg := DefaultConfig()
	cfg.Dir = "off"
	cfg.Format = "json"
	cfg.Sampling = false

	base, cleanup, err := New(cfg, WithConsoleOutput(&buf), WithDisableGlobal())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer cleanup()

	ctx := IntoContext(context.Background(), base)
	ctx = With(ctx, zap.String("request_id", "abc-123"))
	FromContext(ctx).Info("ctx-log")

	// Passing nil logger must preserve existing context logger.
	ctxUnchanged := IntoContext(ctx, nil)
	if FromContext(ctxUnchanged) == zap.L() {
		t.Fatal("IntoContext(ctx, nil) unexpectedly cleared stored logger")
	}

	entries := readRawJSONLines(t, buf.String())
	if len(entries) != 1 || entries[0]["request_id"] != "abc-123" || entries[0]["msg"] != "ctx-log" {
		t.Fatalf("unexpected context log output: %#v", entries)
	}
}

func TestInvalidConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Dir = "off"
	cfg.Level = "trace"
	if _, _, err := New(cfg); err == nil {
		t.Fatal("expected error for invalid log level")
	}

	cfg = DefaultConfig()
	cfg.Dir = "off"
	cfg.Format = "yaml"
	if _, _, err := New(cfg); err == nil {
		t.Fatal("expected error for invalid log format")
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() = %v, want nil", err)
	}

	caseCfg := DefaultConfig()
	caseCfg.Level = "  WARN "
	caseCfg.Format = " JSON "
	if err := caseCfg.Validate(); err != nil {
		t.Fatalf("case-insensitive Validate() = %v, want nil", err)
	}

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "invalid level",
			mutate: func(c *Config) { c.Level = "trace" },
		},
		{
			name:   "invalid format",
			mutate: func(c *Config) { c.Format = "yaml" },
		},
		{
			name:   "non-positive max_size_mb",
			mutate: func(c *Config) { c.MaxSizeMB = 0 },
		},
		{
			name:   "negative max_size_mb",
			mutate: func(c *Config) { c.MaxSizeMB = -1 },
		},
		{
			name:   "negative max_backups",
			mutate: func(c *Config) { c.MaxBackups = -1 },
		},
		{
			name:   "negative max_age_days",
			mutate: func(c *Config) { c.MaxAgeDays = -1 },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() = nil for %s, want error", tc.name)
			}
		})
	}
}
