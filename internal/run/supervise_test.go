package run

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
)

// A supervisor reports its last state, answers on its socket while it
// runs, and takes the socket with it when it closes.
func TestSupervisor(t *testing.T) {
	var mu sync.Mutex
	var got []api.State
	r := &Runner{Dir: t.TempDir(), Report: func(kind, name string, st api.State) error {
		if kind != conf.KindBox || name != "a.default" {
			t.Errorf("report for %s %s", kind, name)
		}
		mu.Lock()
		got = append(got, st)
		mu.Unlock()
		return nil
	}}
	sup := r.supervise(conf.KindBox, "a.default")
	sup.set(api.Starting, "")
	if err := sup.serve(r.socket(conf.KindBox, "a.default")); err != nil {
		t.Fatal(err)
	}
	sup.op(api.OpReseeding)
	sup.set(api.Running, "")

	asked := map[string]api.State{}
	if err := r.Supervised(func(kind, name string, st api.State) { asked[kind+"/"+name] = st }); err != nil {
		t.Fatal(err)
	}
	if st := asked["box/a.default"]; st.Phase != api.Running || st.Op != "" || st.Since.IsZero() {
		t.Errorf("asked: %+v", asked)
	}

	sup.fail(errors.New("boom"))
	sup.set(api.Stopping, api.OpCleanup)
	sup.close()
	if last := got[len(got)-1]; last.Phase != api.Stopping || last.Op != api.OpCleanup || last.Error != "boom" {
		t.Errorf("last report %+v", last)
	}
	if _, err := os.Stat(r.socket(conf.KindBox, "a.default")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
	asked = map[string]api.State{}
	r.Supervised(func(kind, name string, st api.State) { asked[kind+"/"+name] = st })
	if len(asked) != 0 {
		t.Errorf("a closed supervisor answered: %v", asked)
	}
}

// Closing while reporting fails keeps retrying across the close window until
// the daemon answers (rather than giving up after one immediate retry).
func TestSupervisorCloseRetries(t *testing.T) {
	oldRetry, oldTimeout := retryEvery, closeTimeout
	retryEvery, closeTimeout = 5*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { retryEvery, closeTimeout = oldRetry, oldTimeout })

	var attempts atomic.Int32
	var delivered api.State
	r := &Runner{Dir: t.TempDir(), Report: func(_, _ string, st api.State) error {
		if attempts.Add(1) < 3 {
			return errors.New("daemon restarting")
		}
		delivered = st
		return nil
	}}
	sup := r.supervise(conf.KindBox, "a")
	sup.set(api.Stopped, "")
	sup.close()
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if delivered.Phase != api.Stopped {
		t.Errorf("delivered = %+v, want Stopped", delivered)
	}
}
