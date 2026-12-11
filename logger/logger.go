package logger

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	bufferSize    = 256 * 1024
	flushInterval = 3 * time.Second
)

// Config configures structured logging, rotation, sampling, and crash output.
type Config struct {
	Level          string `koanf:"level" json:"level"`
	Format         string `koanf:"format" json:"format"`
	Dir            string `koanf:"dir" json:"dir"`
	MaxSizeMB      int    `koanf:"max_size_mb" json:"max_size_mb"`
	MaxBackups     int    `koanf:"max_backups" json:"max_backups"`
	MaxAgeDays     int    `koanf:"max_age_days" json:"max_age_days"`
	Compress       bool   `koanf:"compress" json:"compress"`
	Sampling       bool   `koanf:"sampling" json:"sampling"`
	DisableConsole bool   `koanf:"disable_console" json:"disable_console" yaml:"disable_console"`
}

// DefaultConfig returns sensible production defaults for logger configuration.
func DefaultConfig() Config {
	return Config{
		Level:      "info",
		Format:     "console",
		Dir:        "logs",
		MaxSizeMB:  100,
		MaxBackups: 15,
		MaxAgeDays: 14,
		Compress:   true,
		Sampling:   true,
	}
}

// Normalize canonicalizes case and whitespace on level and format fields.
func (c *Config) Normalize() {
	c.Level = strings.ToLower(strings.TrimSpace(c.Level))
	c.Format = strings.ToLower(strings.TrimSpace(c.Format))
}

// Validate checks that the logger configuration fields are within valid bounds.
func (c Config) Validate() error {
	c.Level = strings.ToLower(strings.TrimSpace(c.Level))
	c.Format = strings.ToLower(strings.TrimSpace(c.Format))
	return validation.ValidateStruct(&c,
		validation.Field(&c.Level, validation.Required, validation.In("debug", "info", "warn", "error", "dpanic", "panic", "fatal")),
		validation.Field(&c.Format, validation.Required, validation.In("console", "json")),
		validation.Field(&c.MaxSizeMB, validation.Required, validation.Min(0).Exclusive()),
		validation.Field(&c.MaxBackups, validation.Min(0)),
		validation.Field(&c.MaxAgeDays, validation.Min(0)),
	)
}

// FileLoggingEnabled reports whether file logging and crash.log output are enabled for c.Dir.
func (c Config) FileLoggingEnabled() bool {
	return isFileLoggingEnabled(strings.TrimSpace(c.Dir))
}

type newOptions struct {
	consoleWriter io.Writer
	consoleSet    bool
	disableGlobal bool
}

// Option customizes logger initialization in New and NewWithLevel.
type Option func(*newOptions)

// WithConsoleOutput overrides the console output writer (default os.Stderr).
// Passing nil disables the console core even when Config.DisableConsole is false.
func WithConsoleOutput(w io.Writer) Option {
	return func(o *newOptions) {
		o.consoleWriter = w
		o.consoleSet = true
	}
}

// WithDisableGlobal skips replacing zap.L(), stdlib log, and slog.Default().
func WithDisableGlobal() Option {
	return func(o *newOptions) {
		o.disableGlobal = true
	}
}

// New initializes the structured zap logger, optional rotating JSON files, and runtime crash output.
// The returned cleanup function is safe to call multiple times and flushes buffered logs before closing files.
func New(cfg Config, opts ...Option) (*zap.Logger, func(), error) {
	l, _, cleanup, err := NewWithLevel(cfg, opts...)
	return l, cleanup, err
}

// NewWithLevel initializes the structured zap logger together with a dynamic zap.AtomicLevel.
// Updating the returned AtomicLevel dynamically changes console, file, and bridged slog filtering.
func NewWithLevel(cfg Config, opts ...Option) (*zap.Logger, zap.AtomicLevel, func(), error) {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, zap.AtomicLevel{}, nil, err
	}

	lvl, err := zapcore.ParseLevel(cfg.Level)
	if err != nil {
		return nil, zap.AtomicLevel{}, nil, fmt.Errorf("invalid log level %q: %w", cfg.Level, err)
	}

	var o newOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	consoleWriter := io.Writer(os.Stderr)
	if o.consoleSet {
		consoleWriter = o.consoleWriter
	}
	if f, ok := consoleWriter.(*os.File); ok && f == nil {
		consoleWriter = nil
	}

	atomicLevel := zap.NewAtomicLevelAt(lvl)
	var cores []zapcore.Core

	if !cfg.DisableConsole && consoleWriter != nil {
		consoleEnc, encErr := newConsoleEncoder(cfg.Format)
		if encErr != nil {
			return nil, zap.AtomicLevel{}, nil, encErr
		}
		// Never Sync console writers (such as os.Stderr) during shutdown.
		cores = append(cores, zapcore.NewCore(consoleEnc, consoleWriteSyncer(consoleWriter), atomicLevel))
	}

	var (
		buffers        []*zapcore.BufferedWriteSyncer
		rotators       []*lumberjack.Logger
		hasCrashOutput bool
	)

	stopResources := func() {
		for _, b := range buffers {
			_ = b.Stop()
		}
		for _, r := range rotators {
			_ = r.Close()
		}
		if hasCrashOutput {
			_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
		}
	}

	if dir := strings.TrimSpace(cfg.Dir); isFileLoggingEnabled(dir) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, zap.AtomicLevel{}, nil, fmt.Errorf("create log dir %q: %w", dir, err)
		}

		fileEnc := zapcore.NewJSONEncoder(newBaseEncoderConfig())

		infoRot := newRotator(filepath.Join(dir, "info.log"), cfg)
		infoBuf := &zapcore.BufferedWriteSyncer{
			WS:            zapcore.AddSync(infoRot),
			Size:          bufferSize,
			FlushInterval: flushInterval,
		}
		errRot := newRotator(filepath.Join(dir, "error.log"), cfg)
		errBuf := &zapcore.BufferedWriteSyncer{
			WS:            zapcore.AddSync(errRot),
			Size:          bufferSize,
			FlushInterval: flushInterval,
		}
		buffers = append(buffers, infoBuf, errBuf)
		rotators = append(rotators, infoRot, errRot)

		infoEnabler := zap.LevelEnablerFunc(func(l zapcore.Level) bool {
			return atomicLevel.Enabled(l) && l < zapcore.ErrorLevel
		})
		errEnabler := zap.LevelEnablerFunc(func(l zapcore.Level) bool {
			return atomicLevel.Enabled(l) && l >= zapcore.ErrorLevel
		})
		cores = append(
			cores,
			zapcore.NewCore(fileEnc, infoBuf, infoEnabler),
			zapcore.NewCore(fileEnc, errBuf, errEnabler),
		)

		crashFile, err := os.OpenFile(filepath.Join(dir, "crash.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			stopResources()
			return nil, zap.AtomicLevel{}, nil, fmt.Errorf("open crash log: %w", err)
		}
		crashErr := debug.SetCrashOutput(crashFile, debug.CrashOptions{})
		_ = crashFile.Close()
		if crashErr != nil {
			stopResources()
			return nil, zap.AtomicLevel{}, nil, fmt.Errorf("set crash output: %w", crashErr)
		}
		hasCrashOutput = true
	}

	var core zapcore.Core
	if len(cores) == 0 {
		core = zapcore.NewNopCore()
	} else {
		core = zapcore.NewTee(cores...)
		if cfg.Sampling {
			core = zapcore.NewSamplerWithOptions(core, time.Second, 100, 100)
		}
	}

	l := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))

	var restoreGlobals func()
	var restoreStdLog func()
	var prevSlog *slog.Logger
	if !o.disableGlobal {
		restoreGlobals = zap.ReplaceGlobals(l)
		// Capture stdlib log output/flags before slog.SetDefault alters them.
		restoreStdLog = zap.RedirectStdLog(l)
		prevSlog = slog.Default()
		slog.SetDefault(slog.New(NewSlogHandler(core)))
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if !o.disableGlobal {
				slog.SetDefault(prevSlog)
				restoreStdLog()
				restoreGlobals()
			}
			stopResources()
		})
	}

	return l, atomicLevel, cleanup, nil
}

func consoleWriteSyncer(w io.Writer) zapcore.WriteSyncer {
	if f, ok := w.(*os.File); ok {
		return zapcore.Lock(f)
	}
	return zapcore.Lock(zapcore.AddSync(w))
}

func newBaseEncoderConfig() zapcore.EncoderConfig {
	enc := zap.NewProductionEncoderConfig()
	enc.EncodeTime = zapcore.ISO8601TimeEncoder
	enc.EncodeDuration = zapcore.StringDurationEncoder
	return enc
}

func newConsoleEncoder(format string) (zapcore.Encoder, error) {
	enc := newBaseEncoderConfig()
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "console":
		enc.EncodeLevel = zapcore.CapitalLevelEncoder
		return zapcore.NewConsoleEncoder(enc), nil
	case "json":
		return zapcore.NewJSONEncoder(enc), nil
	default:
		return nil, fmt.Errorf("invalid log format %q: expected console or json", format)
	}
}

func newRotator(filename string, cfg Config) *lumberjack.Logger {
	return &lumberjack.Logger{
		Filename:   filename,
		MaxSize:    cfg.MaxSizeMB,
		MaxBackups: cfg.MaxBackups,
		MaxAge:     cfg.MaxAgeDays,
		Compress:   cfg.Compress,
		LocalTime:  true,
	}
}

func isFileLoggingEnabled(dir string) bool {
	if dir == "" {
		return false
	}
	return !strings.EqualFold(dir, "off") && !strings.EqualFold(dir, "none")
}
