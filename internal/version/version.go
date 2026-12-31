// Package version holds the release and VCS commit embedded at build time.
package version

import (
	"runtime/debug"
	"strings"
)

// Release and Commit are set at build time with -ldflags:
//
//	-X github.com/makethisright/cradle/internal/version.Release=...
//	-X github.com/makethisright/cradle/internal/version.Commit=...
//
// When Commit is empty, Revision falls back to Go's embedded VCS build info
// (populated by `go build` in a git checkout).
var (
	Release = "dev"
	Commit  = ""
)

// Revision returns the short commit ID (with a "-dirty" suffix if the working
// tree had uncommitted changes), or "" if no commit was embedded.
func Revision() string {
	return revision(Commit, debug.ReadBuildInfo)
}

// String formats Release and Revision for humans, e.g. "0.1.1 (092066c)" or
// "0.1.1" when no commit is known.
func String() string {
	return format(Release, Revision())
}

func revision(commit string, read func() (*debug.BuildInfo, bool)) string {
	if commit != "" {
		return shorten(commit, false)
	}
	info, ok := read()
	if !ok || info == nil {
		return ""
	}
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return ""
	}
	return shorten(rev, dirty)
}

func shorten(rev string, dirty bool) string {
	rev, cut := strings.CutSuffix(rev, "-dirty")
	if cut {
		dirty = true
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if dirty {
		if rev == "" {
			return "dirty"
		}
		return rev + "-dirty"
	}
	return rev
}

func format(release, rev string) string {
	if rev == "" {
		return release
	}
	return release + " (" + rev + ")"
}
