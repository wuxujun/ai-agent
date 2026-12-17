// Package buildinfo exposes immutable metadata embedded in release binaries.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Version is overridden by release builds with:
//
//	-X github.com/wuxujun/ai-agent/internal/buildinfo.Version=<version>
//
// Keep a non-empty development value so every log record has app_version.
var Version = "dev"

// Current returns the embedded release version. Module builds may provide a
// version through Go build information; local source builds fall back to dev.
func Current() string {
	if version := strings.TrimSpace(Version); version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if version := strings.TrimSpace(info.Main.Version); version != "" && version != "(devel)" {
			return version
		}
	}
	return "dev"
}

// RuntimeVersions returns the VCS revision and Go toolchain version embedded
// in the binary. Each missing value is reported as "unknown".
func RuntimeVersions() (commit, goVersion string) {
	info, _ := debug.ReadBuildInfo()
	return runtimeVersions(info)
}

func runtimeVersions(info *debug.BuildInfo) (commit, goVersion string) {
	commit, goVersion = "unknown", "unknown"
	if info == nil {
		return commit, goVersion
	}
	if info.GoVersion != "" {
		goVersion = info.GoVersion
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			commit = setting.Value
			break
		}
	}
	return commit, goVersion
}
