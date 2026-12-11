package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/oklog/run"
	"go.uber.org/zap"

	"github.com/suiniara/zego/buildinfo"
	"github.com/suiniara/zego/config"
	"github.com/suiniara/zego/diag"
	"github.com/suiniara/zego/logger"
	"github.com/suiniara/zego/runtimex"
	"github.com/suiniara/zego/runx"
)

// AppConfig composes zego module configurations for the service starter.
type AppConfig struct {
	Log     logger.Config        `koanf:"log" json:"log"`
	Diag    diag.Config          `koanf:"diag" json:"diag"`
	Runtime config.RuntimeConfig `koanf:"runtime" json:"runtime"`
}

func defaultAppConfig() AppConfig {
	return AppConfig{
		Log:     logger.DefaultConfig(),
		Diag:    diag.DefaultConfig(),
		Runtime: config.DefaultRuntimeConfig(),
	}
}

// Validate validates all nested configuration sections.
func (c AppConfig) Validate() error {
	return validation.ValidateStruct(&c,
		validation.Field(&c.Log),
		validation.Field(&c.Diag),
		validation.Field(&c.Runtime),
	)
}

func main() {
	var (
		configPath  = flag.String("config", "", "path to config file (.yaml, .yml, .toml, .json)")
		checkConfig = flag.Bool("check-config", false, "validate resolved configuration (strict) and exit")
		printConfig = flag.Bool("print-config", false, "print resolved configuration (redacted JSON) and exit")
		strictKeys  = flag.Bool("strict", false, "fail on unknown configuration keys")
		showVersion = flag.Bool("version", false, "print build information and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(buildinfo.Get().String())
		return
	}

	var loadOpts []config.LoadOption
	if *strictKeys || *checkConfig {
		loadOpts = append(loadOpts, config.WithStrictKeys())
	}

	cfg, err := config.LoadInto(*configPath, config.DefaultEnvPrefix, defaultAppConfig(), loadOpts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		os.Exit(1)
	}

	if *printConfig {
		payload, err := config.MarshalRedactedJSON(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal config failed: %v\n", err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(payload)
		return
	}

	if *checkConfig {
		fmt.Println("config ok")
		return
	}

	if err := runApp(cfg); err != nil {
		os.Exit(1)
	}
}

func runApp(cfg AppConfig) error {
	log, logLevel, closeLog, err := logger.NewWithLevel(cfg.Log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init logger failed: %v\n", err)
		return err
	}
	defer closeLog()

	runtimex.Apply(cfg.Runtime, log)

	var diagSrv *diag.Server
	var g run.Group
	g.Add(runx.SignalHandler(context.Background(), runx.SignalOptions{
		DrainDelay: cfg.Runtime.ShutdownDrainDelay,
		OnSignal: func(sig os.Signal) {
			if diagSrv != nil {
				diagSrv.SetReady(false)
			}
			log.Info("shutdown signal received",
				zap.String("signal", sig.String()),
				zap.Duration("drain_delay", cfg.Runtime.ShutdownDrainDelay),
			)
		},
	}))

	if cfg.Diag.Enabled {
		diagSrv, err = diag.New(cfg.Diag, log)
		if err != nil {
			log.Error("init diag server failed", zap.Error(err))
			return err
		}
		diagSrv.RegisterLogLevel(logLevel)
		defer func() {
			if closeErr := diagSrv.Close(); closeErr != nil {
				log.Warn("close diag server failed", zap.Error(closeErr))
			}
		}()
		g.Add(diagSrv.Actor())
	}

	runx.Context(&g, func(ctx context.Context) error {
		if diagSrv != nil {
			diagSrv.SetReady(true)
		}
		log.Info("application started",
			zap.String("version", buildinfo.Get().Version),
			zap.Int("pid", os.Getpid()),
		)

		<-ctx.Done()

		if diagSrv != nil {
			diagSrv.SetReady(false)
		}
		log.Info("draining application resources")
		return runx.Shutdown(cfg.Runtime.ShutdownTimeout, func(shutdownCtx context.Context) error {
			// Close or drain application workers/servers using shutdownCtx.
			_ = shutdownCtx
			return nil
		})
	})

	err = g.Run()
	if errors.Is(err, run.ErrSignal) {
		var sigErr *run.SignalError
		if errors.As(err, &sigErr) && sigErr != nil && sigErr.Signal != nil {
			log.Info("exited on signal", zap.String("signal", sigErr.Signal.String()))
		} else {
			log.Info("exited on signal", zap.Error(err))
		}
		return nil
	}
	if err != nil {
		log.Error("application exited with error", zap.Error(err))
		return err
	}
	return nil
}
