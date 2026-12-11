package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suiniara/zego/config"
)

func clearZegoEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, config.DefaultEnvPrefix) {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatalf("unset %s: %v", k, err)
			}
		}
	}
}

func TestDefaultAppConfigZeroConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	clearZegoEnv(t)

	cfg, err := config.LoadInto("", config.DefaultEnvPrefix, defaultAppConfig())
	if err != nil {
		t.Fatalf("LoadInto(\"\") failed: %v", err)
	}
	if cfg != defaultAppConfig() {
		t.Fatalf("LoadInto(\"\") = %+v, want %+v", cfg, defaultAppConfig())
	}
}

func TestLoadExampleConfig(t *testing.T) {
	clearZegoEnv(t)

	examplePath, err := filepath.Abs(filepath.Join("configs", "config.example.yaml"))
	if err != nil {
		t.Fatalf("abs example path: %v", err)
	}

	t.Chdir(t.TempDir())
	cfg, err := config.LoadInto(examplePath, config.DefaultEnvPrefix, defaultAppConfig(), config.WithStrictKeys())
	if err != nil {
		t.Fatalf("LoadInto(%q, WithStrictKeys()) failed: %v", examplePath, err)
	}
	if cfg != defaultAppConfig() {
		t.Fatalf("example config diverged from defaults: got=%+v want=%+v", cfg, defaultAppConfig())
	}
}

func TestAppConfigLayeringStrictAndRedactedJSON(t *testing.T) {
	t.Run("layering", func(t *testing.T) {
		workDir := t.TempDir()
		t.Chdir(workDir)
		clearZegoEnv(t)

		yamlContent := `
log:
  level: warn
  format: json
  max_size_mb: 256
diag:
  addr: 127.0.0.1:7070
  shutdown_timeout: 7s
`
		if err := os.WriteFile(filepath.Join(workDir, "config.yaml"), []byte(yamlContent), 0o600); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".env"), []byte("ZEGO_LOG__DIR=from-dotenv\nZEGO_DIAG__ENABLED=true\n"), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		t.Setenv("ZEGO_LOG__LEVEL", "  DEBUG ")
		t.Setenv("ZEGO_DIAG__ENABLED", "false")
		t.Setenv("ZEGO_RUNTIME__SHUTDOWN_DRAIN_DELAY", "2s")

		cfg, err := config.LoadInto("", config.DefaultEnvPrefix, defaultAppConfig(), config.WithStrictKeys())
		if err != nil {
			t.Fatalf("LoadInto failed: %v", err)
		}
		if cfg.Log.Level != "debug" || cfg.Log.Format != "json" || cfg.Log.MaxSizeMB != 256 || cfg.Log.Dir != "from-dotenv" {
			t.Fatalf("unexpected log config: %+v", cfg.Log)
		}
		if cfg.Diag.Enabled || cfg.Diag.Addr != "127.0.0.1:7070" || cfg.Diag.ShutdownTimeout != 7*time.Second {
			t.Fatalf("unexpected diag config: %+v", cfg.Diag)
		}
		if cfg.Runtime.ShutdownDrainDelay != 2*time.Second {
			t.Fatalf("unexpected runtime drain delay: %v", cfg.Runtime.ShutdownDrainDelay)
		}

		raw, err := config.MarshalRedactedJSON(cfg)
		if err != nil {
			t.Fatalf("MarshalRedactedJSON: %v", err)
		}
		var decoded AppConfig
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal MarshalRedactedJSON: %v", err)
		}
		if decoded != cfg {
			t.Fatalf("round-trip JSON mismatch: %+v vs %+v", decoded, cfg)
		}
	})

	t.Run("strict rejects typo", func(t *testing.T) {
		t.Chdir(t.TempDir())
		clearZegoEnv(t)
		t.Setenv("ZEGO_LOG__LEVL", "debug")

		if _, err := config.LoadInto("", config.DefaultEnvPrefix, defaultAppConfig(), config.WithStrictKeys()); err == nil {
			t.Fatal("expected WithStrictKeys() to reject ZEGO_LOG__LEVL typo")
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		tests := []struct {
			name string
			key  string
			val  string
		}{
			{name: "log.level", key: "ZEGO_LOG__LEVEL", val: "trace"},
			{name: "diag.addr", key: "ZEGO_DIAG__ADDR", val: "not-a-host-port"},
			{name: "diag.shutdown_timeout", key: "ZEGO_DIAG__SHUTDOWN_TIMEOUT", val: "0s"},
			{name: "diag.check_timeout", key: "ZEGO_DIAG__CHECK_TIMEOUT", val: "-1s"},
			{name: "diag.check_cache_ttl", key: "ZEGO_DIAG__CHECK_CACHE_TTL", val: "-1s"},
			{name: "runtime.mem_limit_ratio", key: "ZEGO_RUNTIME__MEM_LIMIT_RATIO", val: "1.5"},
			{name: "runtime.shutdown_drain_delay", key: "ZEGO_RUNTIME__SHUTDOWN_DRAIN_DELAY", val: "-1s"},
			{name: "runtime.shutdown_timeout", key: "ZEGO_RUNTIME__SHUTDOWN_TIMEOUT", val: "0s"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Chdir(t.TempDir())
				clearZegoEnv(t)
				t.Setenv(tc.key, tc.val)
				if _, err := config.LoadInto("", config.DefaultEnvPrefix, defaultAppConfig()); err == nil {
					t.Fatalf("expected validation error for %s=%q", tc.key, tc.val)
				}
			})
		}
	})
}
