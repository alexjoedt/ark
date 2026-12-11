package version

import (
	"runtime/debug"
	"testing"
)

func TestInfo(t *testing.T) {
	build := func(v string, settings ...debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: v}, Settings: settings}
	}
	vcs := []debug.BuildSetting{
		{Key: "vcs.revision", Value: "abc1234"},
		{Key: "vcs.time", Value: "2026-12-11"},
	}
	tests := []struct {
		name                string
		ldVersion           string
		bi                  *debug.BuildInfo
		version, commit, at string
	}{
		{"install build", "", build("v1.2.3"), "v1.2.3", "unknown", "unknown"},
		{"tree build", "", build("(devel)", vcs...), "(devel)", "abc1234", "2026-12-11"},
		{"pseudo", "", build("v0.0.0-x+dirty", vcs...), "v0.0.0-x+dirty", "abc1234", "2026-12-11"},
		{"no build info", "", nil, "(devel)", "unknown", "unknown"},
		{"release without v", "0.5.0", build("(devel)"), "v0.5.0", "unknown", "unknown"},
		{"release with v", "v0.5.0", nil, "v0.5.0", "unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ArkVersion = tt.ldVersion
			t.Cleanup(func() { ArkVersion = "" })
			got := info(tt.bi)
			if got.Version != tt.version || got.Commit != tt.commit || got.Date != tt.at {
				t.Fatalf("got %+v, want %s %s %s", got, tt.version, tt.commit, tt.at)
			}
		})
	}
}
