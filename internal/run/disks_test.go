package run

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
)

// diskRunner is the daemon's runner on testStore, and its box a from img.
func diskRunner(t *testing.T) (r *Runner, a *conf.Box, dev string) {
	t.Helper()
	st, dev, img, _ := testStore(t)
	return &Runner{State: st.Dir, Dataset: "tank"}, &conf.Box{Name: "a.default", Workload: conf.Workload{Image: img, DiskMB: 1}}, dev
}

func noOp(string) {}

// stuckRegistry returns an image that is never served, and a channel that gets
// a value when someone asks for it.
func stuckRegistry(t *testing.T) (ref string, asked <-chan struct{}) {
	t.Helper()
	c := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		c <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/img:1", c
}

// While a box's disks are worked on, a reseed and an export fail at once, and
// another start waits.
func TestDisksBusy(t *testing.T) {
	r, a, _ := diskRunner(t)
	if _, err := r.PrepareBox(t.Context(), a, noOp); err != nil {
		t.Fatal(err)
	}
	unlock, err := r.lock(t.Context(), "a.default")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.MarkReseed("a.default", api.Reseed{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("reseed: %v", err)
	}
	if _, err := r.ExportBox("a.default"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("export: %v", err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.PrepareBox(ended, a, noOp); !errors.Is(err, context.Canceled) {
		t.Errorf("start: %v", err)
	}
	unlock()
	if err := r.MarkReseed("a.default", api.Reseed{}); err != nil {
		t.Errorf("reseed after the lock was released: %v", err)
	}
}

// A box with a disk doesn't need its image. A daemon that stops cancels a pull.
func TestPullImage(t *testing.T) {
	r, a, _ := diskRunner(t)
	if err := r.PullImage(a); err != nil {
		t.Errorf("an image that is there: %v", err)
	}
	if _, err := r.PrepareBox(t.Context(), a, noOp); err != nil {
		t.Fatal(err)
	}
	ref, asked := stuckRegistry(t)
	a.Workload.Image = ref
	if err := r.PullImage(a); err != nil || len(asked) > 0 {
		t.Errorf("a box with a disk: %v, asked %d times", err, len(asked))
	}

	done := make(chan error, 1)
	go func() { done <- r.PullImage(&conf.Box{Name: "b.default", Workload: a.Workload}) }()
	<-asked
	r.Close()
	if err := <-done; err == nil {
		t.Error("a pull that was cancelled succeeded")
	}
}

type runningRuntime struct{ driver.Runtime }

func (runningRuntime) Running(*driver.Machine) bool { return true }

func TestPrepareRunning(t *testing.T) {
	r, a, dev := diskRunner(t)
	r.Runtime = runningRuntime{}
	if _, err := r.PrepareBox(t.Context(), a, noOp); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dev, "tank/boxes")); !os.IsNotExist(err) {
		t.Errorf("made disks: %v", err)
	}
}

// Work ends when its caller goes away or the daemon stops, and only the
// latter says to ask again. The next start is a first start again.
func TestPrepareCancelled(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(r *Runner, cancel func())
		want error
	}{
		{"the box stops", func(_ *Runner, cancel func()) { cancel() }, context.Canceled},
		{"the daemon stops", func(r *Runner, _ func()) { r.Close() }, ErrClosing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, a, _ := diskRunner(t)
			img := a.Workload.Image
			ref, asked := stuckRegistry(t)
			a.Workload.Image = ref
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.PrepareBox(ctx, a, noOp)
				done <- err
			}()
			<-asked
			tc.stop(r, cancel)
			if err := <-done; !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}

			a.Workload.Image = img
			next := &Runner{State: r.State, Dataset: r.Dataset}
			if b, err := next.PrepareBox(t.Context(), a, noOp); err != nil || b.Image != img {
				t.Errorf("the next start: %+v, %v", b, err)
			}
		})
	}
}

func TestPrepareAfterClose(t *testing.T) {
	r, a, _ := diskRunner(t)
	r.Close()
	if _, err := r.PrepareBox(t.Context(), a, noOp); !errors.Is(err, ErrClosing) {
		t.Errorf("got %v", err)
	}
}

// Image reads a record once, until the disk changes.
func TestImageRemembers(t *testing.T) {
	r, a, _ := diskRunner(t)
	if b := r.Image("a.default"); b != nil {
		t.Errorf("a record before the first start: %+v", b)
	}
	first, err := r.PrepareBox(t.Context(), a, noOp)
	if err != nil {
		t.Fatal(err)
	}
	if b := r.Image("a.default"); b != first {
		t.Errorf("got %+v, want what the start made", b)
	}

	r = &Runner{State: r.State, Dataset: r.Dataset}
	read := r.Image("a.default")
	if read == nil || read.MachineID != first.MachineID {
		t.Fatalf("after a restart: %+v", read)
	}
	if b := r.Image("a.default"); b != read {
		t.Error("read twice")
	}
	err = r.edit("a.default", func(st box.Store, b *box.Record) error {
		b.MachineID = "changed"
		return st.SetRecord(b)
	})
	if err != nil {
		t.Fatal(err)
	}
	if b := r.Image("a.default"); b == nil || b.MachineID != "changed" {
		t.Errorf("after a change: %+v", b)
	}
	if err := r.DestroyDisks("a.default"); err != nil {
		t.Fatal(err)
	}
}
