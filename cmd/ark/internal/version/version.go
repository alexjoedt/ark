// Package version holds the build information of the ark binary.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/alexjoedt/ark/internal/repoformat"
)

// Set at build time by a release build, see Taskfile.yml and
// .goreleaser.yaml; a plain go build or go install leaves them empty and the
// build info of the binary answers instead.
var (
	ArkVersion = ""
	BuildDate  = ""
	CommitHash = ""
)

// Info is the JSON shape of ark version --json.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Go      string `json:"go"`
	Format  int    `json:"format"`
}

// GetVersion returns the version string alone.
func GetVersion() string { return Get().Version }

// Get returns the build information.
func Get() Info {
	bi, _ := debug.ReadBuildInfo()
	return info(bi)
}

// info reads the version, commit and date from the ldflags values, then from
// bi, which may be nil. The version has a leading v whichever way it was set;
// what no source knows is "unknown", and a build without a module version is
// "(devel)".
func info(bi *debug.BuildInfo) Info {
	i := Info{
		Version: ArkVersion,
		Commit:  CommitHash,
		Date:    BuildDate,
		Go:      runtime.Version(),
		Format:  repoformat.Version,
	}
	if bi != nil {
		if i.Version == "" && bi.Main.Version != "" {
			i.Version = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch {
			case s.Key == "vcs.revision" && i.Commit == "":
				i.Commit = s.Value
			case s.Key == "vcs.time" && i.Date == "":
				i.Date = s.Value
			}
		}
	}
	switch {
	case i.Version == "":
		i.Version = "(devel)"
	case i.Version != "(devel)" && !strings.HasPrefix(i.Version, "v"):
		i.Version = "v" + i.Version
	}
	if i.Commit == "" {
		i.Commit = "unknown"
	}
	if i.Date == "" {
		i.Date = "unknown"
	}
	return i
}

// Line renders the one line ark version and ark --version print.
func Line() string {
	i := Get()
	return fmt.Sprintf("ark %s (%s, %s, %s)", i.Version, i.Go, i.Date, i.Commit)
}
