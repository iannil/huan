// Package version exposes the embedded huan version string and VCS provenance.
package version

import (
	_ "embed"
	"fmt"
	"runtime/debug"
	"strings"
)

//go:embed VERSION
var versionString string

func init()                 { versionString = strings.TrimSpace(versionString) }
func String() string        { return versionString }
func StringWithVCS() string { return formatVersionWithVCS(versionString, VCS()) }

type VCSInfo struct {
	SHA, CommitTime  string
	Dirty, Available bool
}

func VCS() VCSInfo {
	if info, ok := debug.ReadBuildInfo(); ok {
		return parseVCSSettings(info.Settings)
	}
	return VCSInfo{}
}
func parseVCSSettings(settings []debug.BuildSetting) (out VCSInfo) {
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			out.Available, out.SHA = true, s.Value[:min(len(s.Value), 7)]
		case "vcs.modified":
			out.Available, out.Dirty = true, s.Value == "true"
		case "vcs.time":
			out.Available, out.CommitTime = true, s.Value
		}
	}
	return out
}
func formatVersionWithVCS(v string, info VCSInfo) string {
	if !info.Available || info.SHA == "" {
		return v
	}
	if info.Dirty {
		return fmt.Sprintf("%s (%s-dirty)", v, info.SHA)
	}
	return fmt.Sprintf("%s (%s)", v, info.SHA)
}
