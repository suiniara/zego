package config

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"go.yaml.in/yaml/v3"
)

func clearPrefixedEnv(t *testing.T, prefix string) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, prefix) {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatalf("unset %s: %v", k, err)
			}
		}
	}
}

type testWorker struct {
	Name        string        `koanf:"name" json:"name"`
	Concurrency int           `koanf:"concurrency" json:"concurrency"`
	Interval    time.Duration `koanf:"interval" json:"interval"`
	Token       Secret        `koanf:"token" json:"token"`
	TokenFile   SecretFile    `koanf:"token_file" json:"token_file"`
}

func (w *testWorker) Normalize() {
	w.Name = strings.ToLower(strings.TrimSpace(w.Name))
}

func (w testWorker) Validate() error {
	return validation.ValidateStruct(&w,
		validation.Field(&w.Name, validation.Required),
		validation.Field(&w.Concurrency, validation.Required, validation.Min(0).Exclusive()),
		validation.Field(&w.Interval, validation.Required, validation.Min(time.Duration(0)).Exclusive()),
		validation.Field(&w.TokenFile),
	)
}

type testAppConfig struct {
	ServiceName string        `koanf:"service_name" json:"service_name"`
	Runtime     RuntimeConfig `koanf:"runtime" json:"runtime"`
	Worker      testWorker    `koanf:"worker" json:"worker"`
	Enabled     bool          `koanf:"enabled" json:"enabled"`
}

func (c *testAppConfig) Normalize() {
	c.ServiceName = strings.TrimSpace(c.ServiceName)
}

type testAppWithRootValidate struct {
	Runtime RuntimeConfig `koanf:"runtime" json:"runtime"`
	Worker  testWorker    `koanf:"worker" json:"worker"`
}

func (c testAppWithRootValidate) Validate() error {
	return validation.ValidateStruct(&c,
		validation.Field(&c.Runtime),
		validation.Field(&c.Worker),
	)
}

func defaultTestAppConfig() testAppConfig {
	return testAppConfig{
		ServiceName: "demo",
		Runtime:     DefaultRuntimeConfig(),
		Worker: testWorker{
			Name:        "default-worker",
			Concurrency: 4,
			Interval:    2 * time.Second,
			Token:       Secret("default-secret"),
		},
		Enabled: true,
	}
}

func TestLoadIntoZeroConfigDefaults(t *testing.T) {
	t.Chdir(t.TempDir())
	clearPrefixedEnv(t, DefaultEnvPrefix)

	cfg, err := LoadInto("", DefaultEnvPrefix, defaultTestAppConfig())
	if err != nil {
		t.Fatalf("LoadInto(\"\") failed: %v", err)
	}
	if cfg != defaultTestAppConfig() {
		t.Fatalf("LoadInto(\"\") = %+v, want %+v", cfg, defaultTestAppConfig())
	}
}

func TestLoadIntoLayeringPrecedenceAndDotenvIsolation(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	clearPrefixedEnv(t, "CUSTOM_")

	yamlContent := `
service_name: "  from-yaml  "
runtime:
  mem_limit_ratio: 0.75
  shutdown_timeout: 22s
worker:
  name: "YamlWorker"
  concurrency: 8
  interval: 4s
`
	if err := os.WriteFile(filepath.Join(workDir, "config.yaml"), []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	dotenvContent := "" +
		"CUSTOM_WORKER__CONCURRENCY=12\n" +
		"CUSTOM_WORKER__TOKEN=from-dotenv\n" +
		"CUSTOM_WORKER__NAME=  EnvWorker  \n" +
		"CUSTOM_ONLY_IN_DOTENV=should-not-leak-to-process-env\n"
	if err := os.WriteFile(filepath.Join(workDir, ".env"), []byte(dotenvContent), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	// Process env must override .env and config.yaml.
	t.Setenv("CUSTOM_WORKER__CONCURRENCY", "16")
	t.Setenv("CUSTOM_RUNTIME__SHUTDOWN_DRAIN_DELAY", "3s")
	t.Setenv("CUSTOM_ENABLED", "false")
	// Unknown prefixed env var must be ignored cleanly in default (non-strict) mode.
	t.Setenv("CUSTOM_UNKNOWN__NESTED", "ignored")

	cfg, err := LoadInto("", "CUSTOM_", defaultTestAppConfig())
	if err != nil {
		t.Fatalf("LoadInto failed: %v", err)
	}

	// Verify .env did NOT mutate os.Environ().
	if _, leaked := os.LookupEnv("CUSTOM_ONLY_IN_DOTENV"); leaked {
		t.Fatal(".env leaked into process os.Environ()")
	}

	if cfg.ServiceName != "from-yaml" {
		t.Fatalf("ServiceName = %q, want from-yaml", cfg.ServiceName)
	}
	if cfg.Runtime.MemLimitRatio != 0.75 || cfg.Runtime.ShutdownTimeout != 22*time.Second || cfg.Runtime.ShutdownDrainDelay != 3*time.Second {
		t.Fatalf("unexpected Runtime: %+v", cfg.Runtime)
	}
	if cfg.Worker.Name != "envworker" {
		t.Fatalf("Worker.Name = %q, want envworker (normalized)", cfg.Worker.Name)
	}
	if cfg.Worker.Concurrency != 16 {
		t.Fatalf("Worker.Concurrency = %d, want 16 (process env override)", cfg.Worker.Concurrency)
	}
	if cfg.Worker.Token.Expose() != "from-dotenv" {
		t.Fatalf("Worker.Token = %q, want from-dotenv", cfg.Worker.Token.Expose())
	}
	if cfg.Worker.Interval != 4*time.Second {
		t.Fatalf("Worker.Interval = %v, want 4s", cfg.Worker.Interval)
	}
	if cfg.Enabled {
		t.Fatal("Enabled = true, want false")
	}
}

func TestLoadIntoStrictKeysAndDotEnvOptions(t *testing.T) {
	t.Run("strict accepts valid yaml env and durations", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, "STRICT_")

		yamlContent := `
service_name: "strict-svc"
runtime:
  shutdown_timeout: 20s
worker:
  interval: 6s
  token: "yaml-secret"
`
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("STRICT_WORKER__CONCURRENCY", "9")
		t.Setenv("STRICT_ENABLED", "false")

		cfg, err := LoadInto("", "STRICT_", defaultTestAppConfig(), WithStrictKeys())
		if err != nil {
			t.Fatalf("LoadInto(WithStrictKeys) failed: %v", err)
		}
		if cfg.Runtime.ShutdownTimeout != 20*time.Second || cfg.Worker.Interval != 6*time.Second || cfg.Worker.Concurrency != 9 || cfg.Enabled {
			t.Fatalf("unexpected strict cfg: %+v", cfg)
		}
	})

	t.Run("strict rejects unknown yaml key", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, DefaultEnvPrefix)

		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("runtime:\n  unknown_field: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadInto("", DefaultEnvPrefix, defaultTestAppConfig(), WithStrictKeys()); err == nil {
			t.Fatal("expected error for unknown YAML key under WithStrictKeys")
		}
	})

	t.Run("strict rejects unknown dotenv key", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, "STRICT_")

		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("STRICT_TYPO=abc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadInto("", "STRICT_", defaultTestAppConfig(), WithStrictKeys()); err == nil {
			t.Fatal("expected error for unknown .env key under WithStrictKeys")
		}
	})

	t.Run("strict rejects unknown prefixed env var", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, "STRICT_")
		t.Setenv("STRICT_RUNTIME__TYPO", "1")

		if _, err := LoadInto("", "STRICT_", defaultTestAppConfig(), WithStrictKeys()); err == nil {
			t.Fatal("expected error for unknown env var under WithStrictKeys")
		}
	})

	t.Run("WithDisableDotEnv ignores .env", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, "NOENV_")

		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("NOENV_SERVICE_NAME=from-dotenv\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("NOENV_WORKER__CONCURRENCY", "11")

		cfg, err := LoadInto("", "NOENV_", defaultTestAppConfig(), WithDisableDotEnv())
		if err != nil {
			t.Fatalf("LoadInto(WithDisableDotEnv) failed: %v", err)
		}
		if cfg.ServiceName != "demo" {
			t.Fatalf("ServiceName = %q, want demo (.env should be disabled)", cfg.ServiceName)
		}
		if cfg.Worker.Concurrency != 11 {
			t.Fatalf("Worker.Concurrency = %d, want 11 (process env should still apply)", cfg.Worker.Concurrency)
		}
	})

	t.Run("WithDotEnvPath loads custom file and errors when missing", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, "CUSTOMENV_")

		customEnv := filepath.Join(dir, "custom.env")
		if err := os.WriteFile(customEnv, []byte("CUSTOMENV_SERVICE_NAME=from-custom-env\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadInto("", "CUSTOMENV_", defaultTestAppConfig(), WithDotEnvPath(customEnv))
		if err != nil {
			t.Fatalf("LoadInto(WithDotEnvPath) failed: %v", err)
		}
		if cfg.ServiceName != "from-custom-env" {
			t.Fatalf("ServiceName = %q, want from-custom-env", cfg.ServiceName)
		}

		if _, err := LoadInto("", "CUSTOMENV_", defaultTestAppConfig(), WithDotEnvPath(filepath.Join(dir, "missing.env"))); err == nil {
			t.Fatal("expected error when explicit WithDotEnvPath file does not exist")
		}
	})
}

func TestSecretFileAndRedactedJSON(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	clearPrefixedEnv(t, DefaultEnvPrefix)

	// Empty SecretFile is valid and reads as empty.
	var empty SecretFile
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty SecretFile.Validate() = %v, want nil", err)
	}
	if sec, err := empty.Read(); err != nil || sec.Expose() != "" {
		t.Fatalf("empty SecretFile.Read() = (%q, %v), want empty", sec.Expose(), err)
	}

	// Valid secret file trims trailing CR/LF.
	secPath := filepath.Join(dir, "token.secret")
	if err := os.WriteFile(secPath, []byte("file-secret-value\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sf := SecretFile(secPath)
	if err := sf.Validate(); err != nil {
		t.Fatalf("SecretFile.Validate() = %v, want nil", err)
	}
	sec, err := sf.Read()
	if err != nil || sec.Expose() != "file-secret-value" {
		t.Fatalf("SecretFile.Read() = (%q, %v), want file-secret-value", sec.Expose(), err)
	}

	// Missing file and directory fail Validate and Read.
	for _, bad := range []SecretFile{SecretFile(filepath.Join(dir, "nope.secret")), SecretFile(dir)} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected Validate() error for %q", bad)
		}
		if _, err := bad.Read(); err == nil {
			t.Fatalf("expected Read() error for %q", bad)
		}
	}

	// Integration with LoadInto validation + MarshalRedactedJSON.
	t.Setenv("ZEGO_WORKER__TOKEN_FILE", secPath)
	cfg, err := LoadInto("", DefaultEnvPrefix, defaultTestAppConfig())
	if err != nil {
		t.Fatalf("LoadInto with valid TokenFile failed: %v", err)
	}
	resolved, err := cfg.Worker.TokenFile.Read()
	if err != nil || resolved.Expose() != "file-secret-value" {
		t.Fatalf("loaded TokenFile.Read() = (%q, %v)", resolved.Expose(), err)
	}

	rawJSON, err := MarshalRedactedJSON(cfg)
	if err != nil {
		t.Fatalf("MarshalRedactedJSON: %v", err)
	}
	if !strings.HasSuffix(string(rawJSON), "\n") {
		t.Fatal("MarshalRedactedJSON should end with newline")
	}
	if strings.Contains(string(rawJSON), "default-secret") || !strings.Contains(string(rawJSON), redactedValue) {
		t.Fatalf("MarshalRedactedJSON leaked or missed redaction:\n%s", string(rawJSON))
	}
	var decoded map[string]any
	if err := stdjson.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("MarshalRedactedJSON invalid JSON: %v", err)
	}

	t.Setenv("ZEGO_WORKER__TOKEN_FILE", filepath.Join(dir, "missing.secret"))
	if _, err := LoadInto("", DefaultEnvPrefix, defaultTestAppConfig()); err == nil {
		t.Fatal("expected LoadInto to fail validation on missing token_file")
	}
}

func TestLoadIntoExplicitFormatsAndErrors(t *testing.T) {
	t.Run("toml", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, DefaultEnvPrefix)

		p := filepath.Join(dir, "custom.toml")
		content := "unknown_top = true\n[runtime]\nblock_profile_rate = 100\nshutdown_timeout = \"25s\"\n"
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write custom.toml: %v", err)
		}
		cfg, err := LoadInto(p, DefaultEnvPrefix, defaultTestAppConfig())
		if err != nil {
			t.Fatalf("LoadInto(%q): %v", p, err)
		}
		if cfg.Runtime.BlockProfileRate != 100 || cfg.Runtime.ShutdownTimeout != 25*time.Second {
			t.Fatalf("unexpected toml runtime config: %+v", cfg.Runtime)
		}
	})

	t.Run("empty toml and yaml", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, DefaultEnvPrefix)

		for _, name := range []string{"empty.toml", "empty.yaml"} {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("# comment only\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			cfg, err := LoadInto(p, DefaultEnvPrefix, defaultTestAppConfig())
			if err != nil {
				t.Fatalf("LoadInto(%q): %v", p, err)
			}
			if cfg.Runtime != DefaultRuntimeConfig() {
				t.Fatalf("%s altered defaults: %+v", name, cfg.Runtime)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, DefaultEnvPrefix)

		p := filepath.Join(dir, "custom.json")
		content := `{"unknown":123,"runtime":{"block_profile_rate":200,"shutdown_timeout":"30s"},"worker":{"interval":"5s","token":"from-json"}}`
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write custom.json: %v", err)
		}
		cfg, err := LoadInto(p, DefaultEnvPrefix, defaultTestAppConfig())
		if err != nil {
			t.Fatalf("LoadInto(%q): %v", p, err)
		}
		if cfg.Runtime.BlockProfileRate != 200 || cfg.Runtime.ShutdownTimeout != 30*time.Second || cfg.Worker.Interval != 5*time.Second || cfg.Worker.Token.Expose() != "from-json" {
			t.Fatalf("unexpected json config: %+v", cfg)
		}
	})

	t.Run("invalid explicit files", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearPrefixedEnv(t, DefaultEnvPrefix)

		if _, err := LoadInto("does-not-exist.yaml", DefaultEnvPrefix, defaultTestAppConfig()); err == nil {
			t.Fatal("expected error for missing explicit config file")
		}

		badExt := filepath.Join(dir, "config.ini")
		if err := os.WriteFile(badExt, []byte("a=b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadInto(badExt, DefaultEnvPrefix, defaultTestAppConfig()); err == nil {
			t.Fatal("expected error for unsupported extension")
		}

		for _, tc := range []struct {
			name    string
			content string
		}{
			{name: "array.json", content: "[1,2]"},
			{name: "bad.json", content: "{bad}"},
		} {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadInto(p, DefaultEnvPrefix, defaultTestAppConfig()); err == nil {
				t.Fatalf("expected error for invalid JSON %s", tc.name)
			}
		}
	})

	t.Run("non-struct type parameter rejected", func(t *testing.T) {
		if _, err := LoadInto("", DefaultEnvPrefix, "not-a-struct"); err == nil {
			t.Fatal("expected error when T is not a struct")
		}
	})

	t.Run("validation errors without root Validate", func(t *testing.T) {
		t.Chdir(t.TempDir())

		tests := []struct {
			name   string
			envKey string
			envVal string
			want   string
		}{
			{name: "mem_limit_ratio > 1", envKey: "ZEGO_RUNTIME__MEM_LIMIT_RATIO", envVal: "1.5", want: "runtime"},
			{name: "mem_limit_ratio <= 0", envKey: "ZEGO_RUNTIME__MEM_LIMIT_RATIO", envVal: "0", want: "runtime"},
			{name: "negative mem_limit_ratio", envKey: "ZEGO_RUNTIME__MEM_LIMIT_RATIO", envVal: "-0.2", want: "runtime"},
			{name: "negative shutdown_drain_delay", envKey: "ZEGO_RUNTIME__SHUTDOWN_DRAIN_DELAY", envVal: "-1s", want: "runtime"},
			{name: "zero shutdown_timeout", envKey: "ZEGO_RUNTIME__SHUTDOWN_TIMEOUT", envVal: "0s", want: "runtime"},
			{name: "negative shutdown_timeout", envKey: "ZEGO_RUNTIME__SHUTDOWN_TIMEOUT", envVal: "-5s", want: "runtime"},
			{name: "negative mutex_profile_fraction", envKey: "ZEGO_RUNTIME__MUTEX_PROFILE_FRACTION", envVal: "-1", want: "runtime"},
			{name: "negative block_profile_rate", envKey: "ZEGO_RUNTIME__BLOCK_PROFILE_RATE", envVal: "-1", want: "runtime"},
			{name: "invalid duration syntax", envKey: "ZEGO_RUNTIME__SHUTDOWN_TIMEOUT", envVal: "not-a-duration", want: ""},
			{name: "child validator field", envKey: "ZEGO_WORKER__CONCURRENCY", envVal: "0", want: "worker"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				clearPrefixedEnv(t, DefaultEnvPrefix)
				t.Setenv(tc.envKey, tc.envVal)
				_, err := LoadInto("", DefaultEnvPrefix, defaultTestAppConfig())
				if err == nil {
					t.Fatalf("expected error for %s=%q", tc.envKey, tc.envVal)
				}
				if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
				}
			})
		}
	})

	t.Run("root Validate", func(t *testing.T) {
		t.Chdir(t.TempDir())
		clearPrefixedEnv(t, DefaultEnvPrefix)
		t.Setenv("ZEGO_WORKER__CONCURRENCY", "-2")

		defaults := testAppWithRootValidate{
			Runtime: DefaultRuntimeConfig(),
			Worker:  defaultTestAppConfig().Worker,
		}
		_, err := LoadInto("", DefaultEnvPrefix, defaults)
		if err == nil {
			t.Fatal("expected validation error from root Validate()")
		}
		var ve validation.Errors
		if !errors.As(err, &ve) {
			t.Fatalf("expected validation.Errors inside error, got %T: %v", err, err)
		}
	})
}

func TestRuntimeConfigValidateEdgeCases(t *testing.T) {
	if err := DefaultRuntimeConfig().Validate(); err != nil {
		t.Fatalf("DefaultRuntimeConfig().Validate() = %v, want nil", err)
	}

	for _, invalid := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, -0.1, 1.1} {
		rt := DefaultRuntimeConfig()
		rt.MemLimitRatio = invalid
		if err := rt.Validate(); err == nil {
			t.Fatalf("expected Validate() error for MemLimitRatio=%v", invalid)
		}
	}
}

func TestSecretRedaction(t *testing.T) {
	s := Secret("super-secret-token")

	if got := s.Expose(); got != "super-secret-token" {
		t.Fatalf("Expose() = %q, want plaintext", got)
	}
	if got := fmt.Sprint(s); got != redactedValue {
		t.Fatalf("fmt.Sprint(s) = %q, want %q", got, redactedValue)
	}
	if got := fmt.Sprintf("%#v", s); got != redactedValue {
		t.Fatalf("fmt.Sprintf(%%#v, s) = %q, want %q", got, redactedValue)
	}
	text, err := s.MarshalText()
	if err != nil || string(text) != redactedValue {
		t.Fatalf("MarshalText() = (%q, %v), want %q", string(text), err, redactedValue)
	}
	rawJSON, err := stdjson.Marshal(struct {
		Token Secret `json:"token"`
	}{Token: s})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if string(rawJSON) != `{"token":"[REDACTED]"}` {
		t.Fatalf("json.Marshal = %s, want {\"token\":\"[REDACTED]\"}", string(rawJSON))
	}
	rawYAML, err := yaml.Marshal(struct {
		Token Secret `yaml:"token"`
	}{Token: s})
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if !strings.Contains(string(rawYAML), redactedValue) || strings.Contains(string(rawYAML), "super-secret-token") {
		t.Fatalf("yaml.Marshal leaked or missed redaction: %q", string(rawYAML))
	}
}
