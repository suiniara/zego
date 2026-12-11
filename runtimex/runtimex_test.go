package runtimex

import (
	"errors"
	"runtime"
	"testing"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/suiniara/zego/config"
)

func TestApplyWithMemLimitOutcomes(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		rt := config.DefaultRuntimeConfig()
		res := applyWith(rt, zap.New(core), func(...memlimit.Option) (int64, error) {
			return 512 * 1024 * 1024, nil
		})
		if !res.MemLimitSet || res.MemLimitBytes != 512*1024*1024 || res.MemLimitErr != nil {
			t.Fatalf("unexpected result: %+v", res)
		}
		entries := logs.All()
		if len(entries) != 1 || entries[0].Level != zapcore.InfoLevel || entries[0].Message != "configured GOMEMLIMIT" {
			t.Fatalf("unexpected logs: %+v", entries)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "cgroups unsupported", err: memlimit.ErrCgroupsNotSupported},
		{name: "no cgroup", err: memlimit.ErrNoCgroup},
		{name: "no limit", err: memlimit.ErrNoLimit},
	} {
		t.Run("skip/"+tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			res := applyWith(config.DefaultRuntimeConfig(), zap.New(core), func(...memlimit.Option) (int64, error) {
				return 0, tc.err
			})
			if res.MemLimitSet || !errors.Is(res.MemLimitErr, tc.err) {
				t.Fatalf("unexpected result: %+v", res)
			}
			entries := logs.All()
			if len(entries) != 1 || entries[0].Level != zapcore.DebugLevel {
				t.Fatalf("expected single Debug log, got %+v", entries)
			}
		})
	}

	t.Run("unexpected error logs warn", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		boom := errors.New("cgroup read failure")
		res := applyWith(config.DefaultRuntimeConfig(), zap.New(core), func(...memlimit.Option) (int64, error) {
			return 0, boom
		})
		if res.MemLimitSet || !errors.Is(res.MemLimitErr, boom) {
			t.Fatalf("unexpected result: %+v", res)
		}
		entries := logs.All()
		if len(entries) != 1 || entries[0].Level != zapcore.WarnLevel {
			t.Fatalf("expected single Warn log, got %+v", entries)
		}
	})

	t.Run("nil logger is safe", func(t *testing.T) {
		res := applyWith(config.DefaultRuntimeConfig(), nil, func(...memlimit.Option) (int64, error) {
			return 1024, nil
		})
		if !res.MemLimitSet || res.MemLimitBytes != 1024 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
}

func TestApplyProfilingRatesAndRealApply(t *testing.T) {
	prevMutex := runtime.SetMutexProfileFraction(-1)
	t.Cleanup(func() {
		runtime.SetMutexProfileFraction(prevMutex)
		runtime.SetBlockProfileRate(0)
	})

	rt := config.DefaultRuntimeConfig()
	rt.MutexProfileFraction = 7
	rt.BlockProfileRate = 100

	res := Apply(rt, nil)
	if res.MemLimitSet && res.MemLimitBytes <= 0 {
		t.Fatalf("expected positive MemLimitBytes when set, got %+v", res)
	}
	if got := runtime.SetMutexProfileFraction(-1); got != 7 {
		t.Fatalf("MutexProfileFraction = %d, want 7", got)
	}
}
