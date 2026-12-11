package config

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/go-viper/mapstructure/v2"
	"github.com/joho/godotenv"
	kjson "github.com/knadh/koanf/parsers/json"
	"github.com/knadh/koanf/parsers/toml/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"
)

const (
	// DefaultEnvPrefix is the default environment variable prefix used by LoadInto.
	DefaultEnvPrefix = "ZEGO_"

	redactedValue = "[REDACTED]"
)

var defaultConfigCandidates = []string{
	"config.yaml",
	"config.yml",
	"config.toml",
	"config.json",
}

// Secret masks sensitive string values during formatting and serialization.
type Secret string

// Expose returns the underlying plaintext secret value.
func (s Secret) Expose() string {
	return string(s)
}

// String implements fmt.Stringer without leaking the secret value.
func (Secret) String() string {
	return redactedValue
}

// GoString implements fmt.GoStringer without leaking the secret value.
func (Secret) GoString() string {
	return redactedValue
}

// MarshalText implements encoding.TextMarshaler without leaking the secret value.
func (Secret) MarshalText() ([]byte, error) {
	return []byte(redactedValue), nil
}

// MarshalJSON implements json.Marshaler without leaking the secret value.
func (Secret) MarshalJSON() ([]byte, error) {
	return stdjson.Marshal(redactedValue)
}

// MarshalYAML implements yaml.Marshaler without leaking the secret value.
func (Secret) MarshalYAML() (any, error) {
	return redactedValue, nil
}

// SecretFile holds a path to a file containing a sensitive value (e.g. Kubernetes/Docker Secret mount).
type SecretFile string

// Read loads the secret file content, trims trailing CR/LF characters, and returns it as a Secret.
// Returns an empty Secret and nil error when the path is empty.
func (f SecretFile) Read() (Secret, error) {
	p := strings.TrimSpace(string(f))
	if p == "" {
		return "", nil
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("stat secret file %q: %w", p, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("secret file %q is a directory", p)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("read secret file %q: %w", p, err)
	}
	return Secret(strings.TrimRight(string(raw), "\r\n")), nil
}

// Validate checks that a non-empty SecretFile points to a readable non-directory file.
func (f SecretFile) Validate() error {
	p := strings.TrimSpace(string(f))
	if p == "" {
		return nil
	}
	info, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("stat secret file %q: %w", p, err)
	}
	if info.IsDir() {
		return fmt.Errorf("secret file %q is a directory", p)
	}
	file, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("open secret file %q: %w", p, err)
	}
	_ = file.Close()
	return nil
}

// MarshalRedactedJSON serializes cfg to indented JSON with Secret fields redacted.
func MarshalRedactedJSON(cfg any) ([]byte, error) {
	data, err := stdjson.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal redacted config: %w", err)
	}
	return append(data, '\n'), nil
}

// Normalizer is optionally implemented by configuration structs to canonicalize
// fields before validation runs.
type Normalizer interface {
	Normalize()
}

// Validator validates resolved configuration fields after normalization.
type Validator = validation.Validatable

// RuntimeConfig configures Go runtime memory limit, profiling rates, and graceful shutdown timings.
type RuntimeConfig struct {
	MemLimitRatio        float64       `koanf:"mem_limit_ratio" json:"mem_limit_ratio"`
	MutexProfileFraction int           `koanf:"mutex_profile_fraction" json:"mutex_profile_fraction"`
	BlockProfileRate     int           `koanf:"block_profile_rate" json:"block_profile_rate"`
	ShutdownDrainDelay   time.Duration `koanf:"shutdown_drain_delay" json:"shutdown_drain_delay"`
	ShutdownTimeout      time.Duration `koanf:"shutdown_timeout" json:"shutdown_timeout"`
}

// DefaultRuntimeConfig returns sensible production defaults for RuntimeConfig.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		MemLimitRatio:      0.9,
		ShutdownDrainDelay: 0,
		ShutdownTimeout:    15 * time.Second,
	}
}

// Validate checks that RuntimeConfig fields are within valid bounds.
func (c RuntimeConfig) Validate() error {
	return validation.ValidateStruct(&c,
		validation.Field(&c.MemLimitRatio, validation.Required, validation.By(validateFiniteFloat), validation.Min(0.0).Exclusive(), validation.Max(1.0)),
		validation.Field(&c.MutexProfileFraction, validation.Min(0)),
		validation.Field(&c.BlockProfileRate, validation.Min(0)),
		validation.Field(&c.ShutdownDrainDelay, validation.Min(time.Duration(0))),
		validation.Field(&c.ShutdownTimeout, validation.Required, validation.Min(time.Duration(0)).Exclusive()),
	)
}

func validateFiniteFloat(value any) error {
	f, ok := value.(float64)
	if !ok {
		return fmt.Errorf("expected float64, got %T", value)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("must be a finite number")
	}
	return nil
}

type loadOptions struct {
	strictKeys     bool
	disableDotEnv  bool
	dotEnvPath     string
	dotEnvExplicit bool
}

// LoadOption configures optional behavior of LoadInto.
type LoadOption func(*loadOptions)

// WithStrictKeys causes LoadInto to fail if any unknown or misspelled key is present
// in the resolved configuration sources (files, .env, or prefixed environment variables).
func WithStrictKeys() LoadOption {
	return func(o *loadOptions) {
		o.strictKeys = true
	}
}

// WithDisableDotEnv disables loading any .env file.
func WithDisableDotEnv() LoadOption {
	return func(o *loadOptions) {
		o.disableDotEnv = true
	}
}

// WithDotEnvPath specifies an explicit .env file path instead of the default optional ".env".
// When path is non-empty and the file does not exist, LoadInto returns an error.
func WithDotEnvPath(path string) LoadOption {
	return func(o *loadOptions) {
		o.disableDotEnv = false
		o.dotEnvPath = path
		o.dotEnvExplicit = true
	}
}

// LoadInto resolves an arbitrary configuration struct T in ascending precedence:
// defaults -> config file -> .env -> <envPrefix>* env vars -> Normalize (if implemented) -> Validate (if implemented).
func LoadInto[T any](configPath, envPrefix string, defaults T, opts ...LoadOption) (T, error) {
	var zero T
	if reflect.ValueOf(&defaults).Elem().Kind() != reflect.Struct {
		return zero, fmt.Errorf("config root type %T must be a struct", defaults)
	}

	o := loadOptions{
		dotEnvPath: ".env",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	k := koanf.New(".")
	if err := k.Load(structs.Provider(defaults, "koanf"), nil); err != nil {
		return zero, fmt.Errorf("load defaults: %w", err)
	}

	if err := loadFileLayer(k, configPath); err != nil {
		return zero, err
	}

	if err := loadEnvLayer(k, envPrefix, o); err != nil {
		return zero, err
	}

	var cfg T
	if o.strictKeys {
		err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{
			Tag: "koanf",
			DecoderConfig: &mapstructure.DecoderConfig{
				ErrorUnused:      true,
				WeaklyTypedInput: true,
				TagName:          "koanf",
				DecodeHook: mapstructure.ComposeDecodeHookFunc(
					mapstructure.StringToTimeDurationHookFunc(),
					mapstructure.TextUnmarshallerHookFunc(),
				),
			},
		})
		if err != nil {
			return zero, fmt.Errorf("unmarshal config: %w", err)
		}
	} else if err := k.Unmarshal("", &cfg); err != nil {
		return zero, fmt.Errorf("unmarshal config: %w", err)
	}

	root := reflect.ValueOf(&cfg).Elem()
	walkNormalize(root)

	if err := validateConfig(&cfg, root); err != nil {
		return zero, err
	}

	return cfg, nil
}

func loadFileLayer(k *koanf.Koanf, configPath string) error {
	target := configPath
	if target == "" {
		for _, candidate := range defaultConfigCandidates {
			_, err := os.Stat(candidate)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("stat config file %q: %w", candidate, err)
			}
			target = candidate
			break
		}
		if target == "" {
			return nil
		}
	}

	parser, err := parserForPath(target)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(target)
	if err != nil {
		return fmt.Errorf("load config file %q: %w", target, err)
	}

	if err := k.Load(rawbytes.Provider(data), parser); err != nil {
		return fmt.Errorf("load config file %q: %w", target, err)
	}
	return nil
}

func parserForPath(path string) (koanf.Parser, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		return yaml.Parser(), nil
	case ".toml":
		return toml.Parser(), nil
	case ".json":
		return kjson.Parser(), nil
	default:
		return nil, fmt.Errorf("unsupported config file extension %q: expected .yaml, .yml, .toml, or .json", filepath.Ext(path))
	}
}

func loadEnvLayer(k *koanf.Koanf, envPrefix string, o loadOptions) error {
	var dotenvEnviron []string
	if !o.disableDotEnv {
		if o.dotEnvExplicit {
			if o.dotEnvPath != "" {
				vars, readErr := godotenv.Read(o.dotEnvPath)
				if readErr != nil {
					return fmt.Errorf("load .env %q: %w", o.dotEnvPath, readErr)
				}
				dotenvEnviron = mapToEnviron(vars)
			}
		} else {
			if _, err := os.Stat(o.dotEnvPath); err == nil {
				vars, readErr := godotenv.Read(o.dotEnvPath)
				if readErr != nil {
					return fmt.Errorf("load .env: %w", readErr)
				}
				dotenvEnviron = mapToEnviron(vars)
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("stat .env: %w", err)
			}
		}
	}

	if envPrefix == "" {
		return nil
	}

	transform := func(key, val string) (string, any) {
		trimmed := strings.TrimPrefix(key, envPrefix)
		if trimmed == "" {
			return "", nil
		}
		mapped := strings.ReplaceAll(strings.ToLower(trimmed), "__", ".")
		return mapped, val
	}

	if len(dotenvEnviron) > 0 {
		if err := k.Load(env.Provider(".", env.Opt{
			Prefix:        envPrefix,
			EnvironFunc:   func() []string { return dotenvEnviron },
			TransformFunc: transform,
		}), nil); err != nil {
			return fmt.Errorf("load .env config: %w", err)
		}
	}

	if err := k.Load(env.Provider(".", env.Opt{
		Prefix:        envPrefix,
		TransformFunc: transform,
	}), nil); err != nil {
		return fmt.Errorf("load env config: %w", err)
	}
	return nil
}

func mapToEnviron(vars map[string]string) []string {
	if len(vars) == 0 {
		return nil
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	environ := make([]string, 0, len(keys))
	for _, k := range keys {
		environ = append(environ, k+"="+vars[k])
	}
	return environ
}

func walkNormalize(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			walkNormalize(v.Elem())
		}
		return
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			sf := t.Field(i)
			if !sf.IsExported() && (!sf.Anonymous || sf.Type.Kind() != reflect.Struct) {
				continue
			}
			walkNormalize(v.Field(i))
		}
	case reflect.Slice:
		for i := range v.Len() {
			walkNormalize(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		iter := v.MapRange()
		for iter.Next() {
			elem := reflect.New(v.Type().Elem()).Elem()
			elem.Set(iter.Value())
			walkNormalize(elem)
			v.SetMapIndex(iter.Key(), elem)
		}
	}

	if v.CanAddr() && v.CanInterface() && v.Addr().CanInterface() {
		if n, ok := v.Addr().Interface().(Normalizer); ok {
			n.Normalize()
		}
	}
}

func validateConfig(cfgPtr any, root reflect.Value) error {
	if v, ok := cfgPtr.(validation.Validatable); ok {
		if err := validation.Validate(v); err != nil {
			return fmt.Errorf("invalid config: %w", err)
		}
		return nil
	}
	if err := validateStructFields(root); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	return nil
}

func validateStructFields(v reflect.Value) error {
	if v.Kind() != reflect.Struct {
		return nil
	}

	t := v.Type()
	errs := validation.Errors{}
	for i := range t.NumField() {
		sf := t.Field(i)
		fv := v.Field(i)
		if !sf.IsExported() {
			if sf.Anonymous && sf.Type.Kind() == reflect.Struct {
				if subErr := validateStructFields(fv); subErr != nil {
					mergeValidationErrors(errs, subErr)
				}
			}
			continue
		}

		if sf.Anonymous && !hasFieldTag(sf) {
			target := derefStruct(fv)
			if target.IsValid() && target.Kind() == reflect.Struct {
				var subErr error
				if val, ok := validatableInterface(target); ok {
					subErr = validation.Validate(val)
				} else {
					subErr = validateStructFields(target)
				}
				if subErr != nil {
					mergeValidationErrors(errs, subErr)
				}
				continue
			}
		}

		key := fieldErrorKey(sf)
		if key == "-" {
			continue
		}

		if val, ok := validatableInterface(fv); ok {
			if err := validation.Validate(val); err != nil {
				errs[key] = err
			}
			continue
		}

		if fv.Kind() == reflect.Slice || fv.Kind() == reflect.Array || fv.Kind() == reflect.Map {
			if fv.CanInterface() {
				if err := validation.Validate(fv.Interface()); err != nil {
					errs[key] = err
				}
			}
			continue
		}

		if target := derefStruct(fv); target.IsValid() && target.Kind() == reflect.Struct {
			if val, ok := validatableInterface(target); ok {
				if err := validation.Validate(val); err != nil {
					errs[key] = err
				}
			} else if err := validateStructFields(target); err != nil {
				errs[key] = err
			}
		}
	}

	return errs.Filter()
}

func validatableInterface(v reflect.Value) (validation.Validatable, bool) {
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return nil, false
	}
	if v.CanInterface() {
		if val, ok := v.Interface().(validation.Validatable); ok {
			return val, true
		}
	}
	if v.CanAddr() && v.Addr().CanInterface() {
		if val, ok := v.Addr().Interface().(validation.Validatable); ok {
			return val, true
		}
	}
	return nil, false
}

func derefStruct(v reflect.Value) reflect.Value {
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

func mergeValidationErrors(dst validation.Errors, err error) {
	var es validation.Errors
	if errors.As(err, &es) {
		for k, v := range es {
			dst[k] = v
		}
		return
	}
	dst[""] = err
}

func hasFieldTag(sf reflect.StructField) bool {
	for _, tagName := range []string{"json", "koanf"} {
		if raw, exists := sf.Tag.Lookup(tagName); exists {
			name, _, _ := strings.Cut(raw, ",")
			if name != "" {
				return true
			}
		}
	}
	return false
}

func fieldErrorKey(sf reflect.StructField) string {
	for _, tagName := range []string{"json", "koanf"} {
		if raw, exists := sf.Tag.Lookup(tagName); exists {
			name, _, _ := strings.Cut(raw, ",")
			if name == "-" {
				return "-"
			}
			if name != "" {
				return name
			}
		}
	}
	return sf.Name
}
