package runtimex

import (
	"errors"
	"runtime"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"go.uber.org/zap"

	"github.com/suiniara/zego/config"
)

// Result describes the outcome of applying runtime memory and profiling configuration.
type Result struct {
	MemLimitBytes int64
	MemLimitSet   bool
	MemLimitErr   error
}

// Apply configures cgroup-aware GOMEMLIMIT and optional mutex/block profiling rates from rt.
func Apply(rt config.RuntimeConfig, log *zap.Logger) Result {
	return applyWith(rt, log, memlimit.Set)
}

func applyWith(rt config.RuntimeConfig, log *zap.Logger, setMemLimit func(...memlimit.Option) (int64, error)) Result {
	if log == nil {
		log = zap.NewNop()
	}

	limit, err := setMemLimit(memlimit.WithRatio(rt.MemLimitRatio))
	switch {
	case err == nil:
		log.Info("configured GOMEMLIMIT",
			zap.Int64("limit_bytes", limit),
			zap.Float64("ratio", rt.MemLimitRatio),
		)
	case errors.Is(err, memlimit.ErrCgroupsNotSupported),
		errors.Is(err, memlimit.ErrNoCgroup),
		errors.Is(err, memlimit.ErrNoLimit):
		log.Debug("skipping cgroup GOMEMLIMIT auto-configuration", zap.Error(err))
	default:
		log.Warn("failed to configure GOMEMLIMIT", zap.Error(err))
	}

	if rt.MutexProfileFraction > 0 {
		runtime.SetMutexProfileFraction(rt.MutexProfileFraction)
	}
	if rt.BlockProfileRate > 0 {
		runtime.SetBlockProfileRate(rt.BlockProfileRate)
	}

	return Result{
		MemLimitBytes: limit,
		MemLimitSet:   err == nil,
		MemLimitErr:   err,
	}
}
