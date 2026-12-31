package version

import (
	"runtime/debug"
	"testing"
)

func TestRevision(t *testing.T) {
	noInfo := func() (*debug.BuildInfo, bool) { return nil, false }
	vcsInfo := func(rev, modified string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: rev},
				{Key: "vcs.modified", Value: modified},
			}}, true
		}
	}

	cases := []struct {
		name   string
		commit string
		read   func() (*debug.BuildInfo, bool)
		want   string
	}{
		{"ldflags short", "092066c", noInfo, "092066c"},
		{"ldflags short dirty", "092066c-dirty", noInfo, "092066c-dirty"},
		{"ldflags full", "092066cdd15c4d7076b425ab57805ab22e16c4bb", noInfo, "092066c"},
		{"ldflags full dirty", "092066cdd15c4d7076b425ab57805ab22e16c4bb-dirty", noInfo, "092066c-dirty"},
		{"ldflags dirty only", "dirty", noInfo, "dirty"},
		{"ldflags overrides vcs", "abcdef1", vcsInfo("092066cdd15c4d7076b425ab57805ab22e16c4bb", "true"), "abcdef1"},
		{"vcs clean", "", vcsInfo("092066cdd15c4d7076b425ab57805ab22e16c4bb", "false"), "092066c"},
		{"vcs dirty", "", vcsInfo("092066cdd15c4d7076b425ab57805ab22e16c4bb", "true"), "092066c-dirty"},
		{"vcs absent", "", noInfo, ""},
		{"vcs empty", "", vcsInfo("", "true"), ""},
	}
	for _, tc := range cases {
		if got := revision(tc.commit, tc.read); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFormat(t *testing.T) {
	if got := format("0.1.1", "092066c"); got != "0.1.1 (092066c)" {
		t.Errorf("got %q", got)
	}
	if got := format("0.1.1", ""); got != "0.1.1" {
		t.Errorf("got %q", got)
	}
	if got := format("dev", "092066c-dirty"); got != "dev (092066c-dirty)" {
		t.Errorf("got %q", got)
	}
}
