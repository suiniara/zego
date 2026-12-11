package buildinfo

import (
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
)

// Optional build-time version override via -ldflags "-X github.com/suiniara/zego/buildinfo.version=v1.0.0".
var version string

// Info describes build metadata extracted from runtime/debug.ReadBuildInfo.
type Info struct {
	Module    string `json:"module,omitempty"`
	Version   string `json:"version"`
	GoVersion string `json:"go_version"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
	Dirty     bool   `json:"dirty"`
}

var cachedInfo = sync.OnceValue(func() Info {
	bi, ok := debug.ReadBuildInfo()
	return readInfo(version, bi, ok)
})

func readInfo(overrideVersion string, bi *debug.BuildInfo, ok bool) Info {
	info := Info{
		Version:   "dev",
		GoVersion: runtime.Version(),
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		Commit:    "unknown",
		BuildTime: "unknown",
	}

	if overrideVersion != "" {
		info.Version = overrideVersion
	}

	if !ok || bi == nil {
		return info
	}

	if bi.Main.Path != "" {
		info.Module = bi.Main.Path
	}
	if bi.GoVersion != "" {
		info.GoVersion = bi.GoVersion
	}
	if overrideVersion == "" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		info.Version = bi.Main.Version
	}

	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			if s.Value != "" {
				info.Commit = s.Value
			}
		case "vcs.time":
			if s.Value != "" {
				info.BuildTime = s.Value
			}
		case "vcs.modified":
			info.Dirty = s.Value == "true"
		}
	}

	return info
}

// Get returns cached build and VCS metadata for the running binary.
func Get() Info {
	return cachedInfo()
}

// ShortCommit returns up to the first 12 characters of Commit.
func (i Info) ShortCommit() string {
	if len(i.Commit) <= 12 {
		return i.Commit
	}
	return i.Commit[:12]
}

// LogValue implements slog.LogValuer so build info logs as a structured group.
func (i Info) LogValue() slog.Value {
	attrs := make([]slog.Attr, 0, 8)
	if i.Module != "" {
		attrs = append(attrs, slog.String("module", i.Module))
	}
	attrs = append(attrs,
		slog.String("version", i.Version),
		slog.String("go_version", i.GoVersion),
		slog.String("goos", i.GOOS),
		slog.String("goarch", i.GOARCH),
		slog.String("commit", i.Commit),
		slog.String("build_time", i.BuildTime),
		slog.Bool("dirty", i.Dirty),
	)
	return slog.GroupValue(attrs...)
}

// String returns a concise single-line representation of the build info.
func (i Info) String() string {
	return fmt.Sprintf(
		"version=%s go=%s os=%s/%s commit=%s build_time=%s dirty=%t",
		i.Version, i.GoVersion, i.GOOS, i.GOARCH, i.Commit, i.BuildTime, i.Dirty,
	)
}
