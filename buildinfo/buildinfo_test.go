package buildinfo

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestGetCachedAndPopulated(t *testing.T) {
	first := Get()
	second := Get()
	if first != second {
		t.Fatalf("Get() not deterministic: %+v vs %+v", first, second)
	}
	if first.Version == "" {
		t.Fatal("Version should not be empty")
	}
	if first.GoVersion == "" {
		t.Fatal("GoVersion should not be empty")
	}
	if first.GOOS != runtime.GOOS || first.GOARCH != runtime.GOARCH {
		t.Fatalf("unexpected platform %s/%s, want %s/%s", first.GOOS, first.GOARCH, runtime.GOOS, runtime.GOARCH)
	}
	if first.Commit == "" || first.BuildTime == "" {
		t.Fatalf("Commit/BuildTime should default when absent: %+v", first)
	}
}

func TestReadInfoVariants(t *testing.T) {
	t.Run("missing build info", func(t *testing.T) {
		got := readInfo("", nil, false)
		if got.Version != "dev" || got.Commit != "unknown" || got.BuildTime != "unknown" || got.Dirty {
			t.Fatalf("unexpected fallback info: %+v", got)
		}
		if got.GOOS != runtime.GOOS || got.GOARCH != runtime.GOARCH || got.GoVersion != runtime.Version() {
			t.Fatalf("unexpected runtime fields: %+v", got)
		}
	})

	t.Run("module version and vcs settings", func(t *testing.T) {
		bi := &debug.BuildInfo{
			GoVersion: "go1.27.5",
			Main: debug.Module{
				Path:    "example.com/svc",
				Version: "v1.2.3",
			},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "0123456789abcdef0123"},
				{Key: "vcs.time", Value: "2026-01-02T03:04:05Z"},
				{Key: "vcs.modified", Value: "true"},
			},
		}
		got := readInfo("", bi, true)
		if got.Module != "example.com/svc" || got.Version != "v1.2.3" || got.GoVersion != "go1.27.5" {
			t.Fatalf("unexpected info: %+v", got)
		}
		if got.Commit != "0123456789abcdef0123" || got.ShortCommit() != "0123456789ab" {
			t.Fatalf("unexpected commit/short: %q / %q", got.Commit, got.ShortCommit())
		}
		if got.BuildTime != "2026-01-02T03:04:05Z" || !got.Dirty {
			t.Fatalf("unexpected vcs metadata: %+v", got)
		}
	})

	t.Run("ldflags override beats devel and main version", func(t *testing.T) {
		bi := &debug.BuildInfo{
			Main: debug.Module{
				Path:    "example.com/svc",
				Version: "(devel)",
			},
		}
		if got := readInfo("", bi, true); got.Version != "dev" {
			t.Fatalf("devel version = %q, want dev", got.Version)
		}
		bi.Main.Version = "v0.1.0"
		if got := readInfo("v9.9.9", bi, true); got.Version != "v9.9.9" {
			t.Fatalf("override version = %q, want v9.9.9", got.Version)
		}
	})
}

func TestShortCommitStringAndLogValue(t *testing.T) {
	info := Info{
		Module:    "github.com/suiniara/zego",
		Version:   "v0.2.0",
		GoVersion: "go1.27.5",
		GOOS:      "linux",
		GOARCH:    "amd64",
		Commit:    "abcdef1234567890",
		BuildTime: "2026-05-01T00:00:00Z",
		Dirty:     true,
	}

	if got := info.ShortCommit(); got != "abcdef123456" {
		t.Fatalf("ShortCommit() = %q, want abcdef123456", got)
	}
	if got := (Info{Commit: "unknown"}).ShortCommit(); got != "unknown" {
		t.Fatalf("ShortCommit(short) = %q, want unknown", got)
	}

	str := info.String()
	for _, token := range []string{
		"version=v0.2.0",
		"go=go1.27.5",
		"os=linux/amd64",
		"commit=abcdef1234567890",
		"build_time=2026-05-01T00:00:00Z",
		"dirty=true",
	} {
		if !strings.Contains(str, token) {
			t.Fatalf("String() = %q, missing %q", str, token)
		}
	}

	var buf bytes.Buffer
	l := slog.New(slog.NewJSONHandler(&buf, nil))
	l.Info("startup", "build", info)

	var payload map[string]any
	if err := json.Unmarshal(buf.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal slog JSON: %v (%s)", err, buf.String())
	}
	buildMap, ok := payload["build"].(map[string]any)
	if !ok {
		t.Fatalf("expected build group object in slog output: %#v", payload)
	}
	if buildMap["module"] != info.Module ||
		buildMap["version"] != info.Version ||
		buildMap["go_version"] != info.GoVersion ||
		buildMap["goos"] != info.GOOS ||
		buildMap["goarch"] != info.GOARCH ||
		buildMap["commit"] != info.Commit ||
		buildMap["build_time"] != info.BuildTime ||
		buildMap["dirty"] != true {
		t.Fatalf("unexpected slog build group: %#v", buildMap)
	}
}
