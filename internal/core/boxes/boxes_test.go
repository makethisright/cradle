package boxes

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/run"
)

type stubObjects struct {
	core.Objects
	st *core.State
}

func (s stubObjects) Load() (*core.State, error) { return s.st, nil }

// A stale report doesn't overwrite a newer one, and an error stays until
// the next start.
func TestSetState(t *testing.T) {
	b := &Boxes{Run: &run.Runner{State: t.TempDir()}}
	if st := b.State("a"); st.Phase != api.Stopped {
		t.Errorf("unreported: %+v", st)
	}
	b.Report("a", api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "boom"})
	b.Recovered("box", "a", api.State{Phase: api.Running})
	b.Report("a", api.State{Phase: api.Stopped})
	if st := b.State("a"); st.Phase != api.Stopped || st.Error != "boom" {
		t.Errorf("after stop: %+v", st)
	}
	// Starting was skipped: the next start's first report is Running.
	b.Report("a", api.State{Phase: api.Running})
	if st := b.State("a"); st.Error != "" {
		t.Errorf("error outlived a start: %+v", st)
	}
}

// A running box whose config has a problem can still be stopped.
func TestStopBrokenBox(t *testing.T) {
	st := &core.State{
		Objects:  []conf.Object{{Kind: conf.KindBox, Name: "broken"}},
		Config:   &conf.Config{},
		Problems: []conf.Problem{{Kind: conf.KindBox, Name: "broken", Err: errors.New("bad config")}},
	}
	var calls []string
	b := &Boxes{
		Objects:   stubObjects{st: st},
		Run:       &run.Runner{State: t.TempDir()},
		Systemctl: func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil },
	}
	b.Report("broken", api.State{Phase: api.Running})
	if err := b.Stop("broken", false); err != nil {
		t.Fatalf("Stop broken box: %v", err)
	}
	if !slices.Equal(calls, []string{"stop --no-block cradle-box@broken.service"}) {
		t.Errorf("systemctl calls = %q", calls)
	}
	if err := b.Stop("missing", false); err == nil {
		t.Errorf("Stop missing stopped box succeeded")
	}
}
