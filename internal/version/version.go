// Package version exposes the embedded huan version string and VCS provenance.
package version

import (
	"fmt"
	"runtime/debug"
	"strings"

	_ "embed"
)

//go:embed VERSION
var versionString string

func init() { versionString = strings.TrimSpace(versionString) }

// String returns the embedded huan version string.
func String() string { return versionString }

// VCSInfo carries git provenance extracted from debug.ReadBuildInfo.
type VCSInfo struct {
	SHA        string
	Dirty      bool
	CommitTime string
	Available  bool
}

// VCS returns embedded VCS provenance from Go build info.
func VCS() VCSInfo {
	if info, ok := debug.ReadBuildInfo(); ok {
		return parseVCSSettings(info.Settings)
	}
	return VCSInfo{}
}

func parseVCSSettings(settings []debug.BuildSetting) VCSInfo {
	var out VCSInfo
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			out.Available = true
			out.SHA = s.Value[:min(len(s.Value), 7)]
		case "vcs.modified":
			out.Available = true
			out.Dirty = s.Value == "true"
		case "vcs.time":
			out.Available = true
			out.CommitTime = s.Value
		}
	}
	return out
}

// StringWithVCS returns the version suffixed with short SHA (and -dirty) when available.
func StringWithVCS() string { return formatVersionWithVCS(versionString, VCS()) }

func formatVersionWithVCS(v string, info VCSInfo) string {
	if !info.Available || info.SHA == "" {
		return v
	}
	if info.Dirty {
		return fmt.Sprintf("%s (%s-dirty)", v, info.SHA)
	}
	return fmt.Sprintf("%s (%s)", v, info.SHA)
}
