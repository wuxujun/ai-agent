package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestRuntimeVersions(t *testing.T) {
	revision := debug.BuildSetting{Key: "vcs.revision", Value: "abc123"}
	for _, tc := range []struct {
		name      string
		info      *debug.BuildInfo
		commit    string
		goVersion string
	}{
		{name: "unavailable", commit: "unknown", goVersion: "unknown"},
		{
			name: "both values",
			info: &debug.BuildInfo{
				GoVersion: "go1.26.11",
				Settings:  []debug.BuildSetting{{Key: "vcs", Value: "git"}, revision},
			},
			commit: "abc123", goVersion: "go1.26.11",
		},
		{
			name: "no revision", info: &debug.BuildInfo{GoVersion: "go1.26.11"},
			commit: "unknown", goVersion: "go1.26.11",
		},
		{
			name: "empty revision",
			info: &debug.BuildInfo{
				GoVersion: "go1.26.11",
				Settings:  []debug.BuildSetting{{Key: "vcs.revision"}},
			},
			commit: "unknown", goVersion: "go1.26.11",
		},
		{
			name: "empty Go version", info: &debug.BuildInfo{Settings: []debug.BuildSetting{revision}},
			commit: "abc123", goVersion: "unknown",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commit, goVersion := runtimeVersions(tc.info)
			if commit != tc.commit || goVersion != tc.goVersion {
				t.Fatalf("runtimeVersions() = %q, %q, want %q, %q", commit, goVersion, tc.commit, tc.goVersion)
			}
		})
	}
}
