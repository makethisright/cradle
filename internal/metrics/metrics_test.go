package metrics

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
)

// A box is unresponsive once silentAfter passes from the start of its run
// or its last answer.
func TestUnresponsive(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name string
		w    *watch
		want bool
	}{
		{"booting", &watch{since: ago(10 * time.Second)}, false},
		{"never answered", &watch{since: ago(time.Minute)}, true},
		{"answered lately", &watch{since: ago(time.Hour), last: &api.Metrics{At: ago(10 * time.Second)}}, false},
		{"silent since", &watch{since: ago(time.Hour), last: &api.Metrics{At: ago(time.Minute)}}, true},
	} {
		if got := tc.w.unresponsive(now); got != tc.want {
			t.Errorf("%s: unresponsive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeVM has the boxes a, which runs, without a balloon, and b, which doesn't.
// a's agent answers until it hangs.
type fakeVM struct {
	core.Boxes
	hung  bool
	avail uint64
	since time.Time // of a's run
}

func (f *fakeVM) State(name string) api.State {
	if name == "a" {
		return api.State{Phase: api.Running, Since: f.since}
	}
	return api.State{Phase: api.Stopped}
}
func (*fakeVM) Describe(func([]api.Box) error) {}
func (*fakeVM) BalloonInfo(string) (driver.BalloonInfo, error) {
	return driver.BalloonInfo{}, driver.ErrNoBalloon
}
func (*fakeVM) WatchPressure(context.Context, string, uint64, func(agent.PressureEvent)) error {
	return agent.ErrUnsupported
}
func (f *fakeVM) Metrics(string) (api.Metrics, error) {
	if f.hung {
		return api.Metrics{}, errors.New("no answer")
	}
	if f.avail > 0 {
		return api.Metrics{MemTotal: 1024 << 20, MemAvailable: f.avail}, nil
	}
	return api.Metrics{MemTotal: 2, MemAvailable: 1}, nil
}

type fakeObjects struct{ core.Objects }

func (fakeObjects) Load() (*core.State, error) {
	return &core.State{Config: &conf.Config{Boxes: map[string]*conf.Box{"a": {}, "b": {}}}}, nil
}

// poll keeps the last answer for listing, and a box that stops
// answering shows as unresponsive once silentAfter has passed.
func TestPoll(t *testing.T) {
	vm := &fakeVM{}
	p := New(fakeObjects{}, vm)
	list := func() (a, b api.Box) {
		boxes := []api.Box{{Name: "a", State: vm.State("a")}, {Name: "b", State: vm.State("b")}}
		if err := p.describe(boxes); err != nil {
			t.Fatal(err)
		}
		return boxes[0], boxes[1]
	}

	p.poll()
	a, b := list()
	if a.Metrics == nil || a.Metrics.MemAvailable != 1 || a.Unresponsive {
		t.Fatalf("a = %+v", a)
	}
	if b.Metrics != nil || b.Unresponsive {
		t.Errorf("stopped b = %+v", b)
	}

	vm.hung = true
	// As if a minute passed since the run started and the agent last answered.
	p.watches["a"].since = time.Now().Add(-time.Minute)
	p.watches["a"].last.At = time.Now().Add(-time.Minute)
	p.poll()
	if a, _ := list(); !a.Unresponsive || a.Metrics == nil {
		t.Errorf("hung a = %+v", a)
	}
}

// The watchdog counts from when the supervisor says the run started, also
// when it says so only after the first poll, and a run that stopped, or
// started anew, shows none of the last one's metrics.
func TestWatchedRun(t *testing.T) {
	vm := &fakeVM{}
	p := New(fakeObjects{}, vm)

	p.poll() // before the supervisor spoke: a guessed start, now
	vm.hung = true
	vm.since = time.Now().Add(-time.Minute)
	p.watches["a"].last.At = vm.since // its one answer, a minute ago
	p.poll()
	if last, unresp := p.watched("a", vm.State("a")); last == nil || !unresp {
		t.Errorf("silent for a minute: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := p.watched("a", api.State{Phase: api.Stopped}); last != nil || unresp {
		t.Errorf("stopped: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := p.watched("a", api.State{Phase: api.Running, Since: time.Now()}); last != nil || unresp {
		t.Errorf("a new run: %v, unresponsive %v", last, unresp)
	}
}

func TestNextBalloon(t *testing.T) {
	const MiB = 1 << 20
	for _, tc := range []struct {
		name       string
		cur        uint64
		maxB, minB uint64
		avail      uint64
		want       uint64
		wantChange bool
	}{
		{
			name: "idle inflates gradually",
			cur:  0, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 3500 * MiB,
			want: 256 * MiB, wantChange: true,
		},
		{
			name: "caps at max minus min",
			cur:  2900 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 2000 * MiB,
			want: 3072 * MiB, wantChange: true,
		},
		{
			name: "deadband holds steady",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 550 * MiB,
			want: 1024 * MiB, wantChange: false,
		},
		{
			name: "below headroom deflates",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 400 * MiB,
			want: 800 * MiB, wantChange: true,
		},
		{
			name: "below half headroom drops to zero",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 200 * MiB,
			want: 0, wantChange: true,
		},
		{
			name: "min equals max disables inflation",
			cur:  0, maxB: 1024 * MiB, minB: 1024 * MiB, avail: 900 * MiB,
			want: 0, wantChange: false,
		},
		{
			name: "min raised above current shrinks balloon",
			cur:  2048 * MiB, maxB: 4096 * MiB, minB: 3072 * MiB, avail: 1000 * MiB,
			want: 1024 * MiB, wantChange: true,
		},
		{
			name: "min raised above current in low memory respects ceiling",
			cur:  2048 * MiB, maxB: 4096 * MiB, minB: 3072 * MiB, avail: 400 * MiB,
			want: 1024 * MiB, wantChange: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, change := nextBalloon(tc.cur, tc.maxB, tc.minB, tc.avail)
			if got != tc.want || change != tc.wantChange {
				t.Errorf("nextBalloon = (%d, %v), want (%d, %v)", got, change, tc.want, tc.wantChange)
			}
		})
	}
}

type fakeBalloonVM struct {
	fakeVM
	mu      sync.Mutex
	stopped bool
	memSize uint64
	balloon uint64
	infoErr error
	resizes []uint64
	fail    error
	watchFn func(ctx context.Context, headroom uint64, onEvent func(agent.PressureEvent)) error
}

func (f *fakeBalloonVM) State(name string) api.State {
	f.mu.Lock()
	stopped := f.stopped
	since := f.since
	f.mu.Unlock()
	if name == "a" && !stopped {
		return api.State{Phase: api.Running, Since: since}
	}
	return api.State{Phase: api.Stopped}
}

func (f *fakeBalloonVM) Metrics(string) (api.Metrics, error) {
	f.mu.Lock()
	hung, avail := f.hung, f.avail
	f.mu.Unlock()
	if hung {
		return api.Metrics{}, errors.New("no answer")
	}
	if avail > 0 {
		return api.Metrics{MemTotal: 1024 << 20, MemAvailable: avail}, nil
	}
	return api.Metrics{MemTotal: 2, MemAvailable: 1}, nil
}

func (f *fakeBalloonVM) BalloonInfo(string) (driver.BalloonInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.infoErr != nil {
		return driver.BalloonInfo{}, f.infoErr
	}
	return driver.BalloonInfo{MemSize: f.memSize, BalloonSize: f.balloon}, nil
}
func (f *fakeBalloonVM) ResizeBalloon(_ string, bytes uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.balloon = bytes
	f.resizes = append(f.resizes, bytes)
	return nil
}
func (f *fakeBalloonVM) WatchPressure(ctx context.Context, _ string, headroom uint64, onEvent func(agent.PressureEvent)) error {
	if f.watchFn != nil {
		return f.watchFn(ctx, headroom, onEvent)
	}
	return agent.ErrUnsupported
}
func (f *fakeBalloonVM) getResizes() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]uint64, len(f.resizes))
	copy(out, f.resizes)
	return out
}

func TestPollMetricsBalloon(t *testing.T) {
	vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 900 << 20}, memSize: 1024 << 20}
	p := New(fakeObjects{}, vm)

	// Idle 1G box inflates on first poll.
	p.poll()
	if len(vm.resizes) != 1 || vm.resizes[0] == 0 {
		t.Fatalf("after idle poll: resizes = %v, want one non-zero inflate", vm.resizes)
	}

	// Transient resize error does not disable ballooning or emergency deflation.
	vm.fail = errors.New("i/o timeout")
	p.poll()
	if p.watches["a"].noBalloon {
		t.Fatalf("transient resize error should not set noBalloon")
	}

	// Agent stops answering after transient error clears: balloon deflates to 0.
	vm.fail = nil
	vm.hung = true
	p.poll()
	if len(vm.resizes) != 2 || vm.resizes[1] != 0 {
		t.Fatalf("after hung poll: resizes = %v, want deflate to 0", vm.resizes)
	}
}

func TestPollMetricsBalloonReconcileAfterRestart(t *testing.T) {
	const MiB = 1 << 20

	t.Run("deadband then low memory deflates adopted balloon", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 550 * MiB}, memSize: 4096 * MiB, balloon: 1024 * MiB}
		p := New(fakeObjects{}, vm)
		p.poll()
		if len(vm.resizes) != 0 {
			t.Fatalf("deadband poll resized: %v", vm.resizes)
		}
		vm.avail = 200 * MiB
		p.poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("low-memory poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("failed first metrics poll deflates adopted balloon", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{hung: true}, memSize: 4096 * MiB, balloon: 1024 * MiB}
		New(fakeObjects{}, vm).poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("hung first poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("missing balloon device disables controller", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 900 * MiB}, infoErr: driver.ErrNoBalloon}
		p := New(fakeObjects{}, vm)
		p.poll()
		if !p.watches["a"].noBalloon || len(vm.resizes) != 0 {
			t.Fatalf("noBalloon=%v resizes=%v, want true and empty", p.watches["a"].noBalloon, vm.resizes)
		}
	})

	t.Run("timed-out first inflate reconciles and still deflates", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 3500 * MiB}, memSize: 4096 * MiB, fail: errors.New("i/o timeout")}
		p := New(fakeObjects{}, vm)
		p.poll()
		vm.balloon = 256 * MiB
		if p.watches["a"].balloonInit {
			t.Fatalf("balloonInit should be false after uncertain resize error")
		}
		vm.fail = nil
		vm.hung = true
		p.poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("stale watch does not resize replacement VM run", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 3500 * MiB}, memSize: 4096 * MiB}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)
		vm.mu.Lock()
		vm.since = time.Now().Add(-time.Minute)
		vm.mu.Unlock()
		p.poll()
		oldWatch := p.watches["a"]

		vm.mu.Lock()
		vm.since = time.Now()
		vm.resizes = nil
		vm.mu.Unlock()
		p.adjustBalloon(context.Background(), "a", oldWatch, 4096*MiB, 1024*MiB, api.Metrics{MemAvailable: 3500 * MiB})
		if r := vm.getResizes(); len(r) != 0 {
			t.Fatalf("stale watch resized replacement VM: %v", r)
		}
	})
}

func TestPressureDeflationAndCooldown(t *testing.T) {
	const MiB = 1 << 20

	waitResizes := func(t *testing.T, vm *fakeBalloonVM, want int) []uint64 {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			r := vm.getResizes()
			if len(r) >= want {
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d resizes; got %v", want, r)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	t.Run("some and full deflate immediately to zero", func(t *testing.T) {
		for _, level := range []string{"some", "full"} {
			t.Run(level, func(t *testing.T) {
				events := make(chan agent.PressureEvent, 4)
				var gotHeadroom atomic.Uint64
				vm := &fakeBalloonVM{
					fakeVM:  fakeVM{avail: 550 * MiB},
					memSize: 4096 * MiB,
					balloon: 1024 * MiB,
					watchFn: func(ctx context.Context, headroom uint64, onEvent func(agent.PressureEvent)) error {
						gotHeadroom.Store(headroom)
						for {
							select {
							case <-ctx.Done():
								return ctx.Err()
							case ev := <-events:
								onEvent(ev)
							}
						}
					},
				}
				p := New(fakeObjects{}, vm)
				t.Cleanup(p.stopWatchers)

				p.poll()
				events <- agent.PressureEvent{Level: level, MemAvailable: 300 * MiB}
				resizes := waitResizes(t, vm, 1)
				if resizes[0] != 0 {
					t.Fatalf("level=%s: resizes = %v, want [0]", level, resizes)
				}
				if gotHeadroom.Load() != 512*MiB {
					t.Errorf("headroom = %d, want %d", gotHeadroom.Load(), uint64(512*MiB))
				}

				// Second event while balloon == 0 is a no-op.
				events <- agent.PressureEvent{Level: level, MemAvailable: 100 * MiB}
				time.Sleep(30 * time.Millisecond)
				if r := vm.getResizes(); len(r) != 1 {
					t.Fatalf("expected no-op when balloon == 0, got resizes = %v", r)
				}
			})
		}
	})

	t.Run("low deflates via nextBalloon and never inflates", func(t *testing.T) {
		events := make(chan agent.PressureEvent, 4)
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, onEvent func(agent.PressureEvent)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case ev := <-events:
						onEvent(ev)
					}
				}
			},
		}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)

		p.poll()
		// High MemAvailable in a "low" event must NOT inflate.
		events <- agent.PressureEvent{Level: "low", MemAvailable: 3500 * MiB}
		time.Sleep(30 * time.Millisecond)
		if r := vm.getResizes(); len(r) != 0 {
			t.Fatalf("low event inflated balloon: %v", r)
		}

		// Below headroom (512 MiB) but above half headroom (256 MiB): partial deflate.
		events <- agent.PressureEvent{Level: "low", MemAvailable: 400 * MiB}
		resizes := waitResizes(t, vm, 1)
		if resizes[0] != 800*MiB {
			t.Fatalf("low event resizes = %v, want [800 MiB]", resizes)
		}
	})

	t.Run("cooldown suppresses inflation but still allows deflation", func(t *testing.T) {
		now := time.Now()
		events := make(chan agent.PressureEvent, 4)
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, onEvent func(agent.PressureEvent)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case ev := <-events:
						onEvent(ev)
					}
				}
			},
		}
		p := New(fakeObjects{}, vm)
		p.now = func() time.Time { return now }
		t.Cleanup(p.stopWatchers)

		p.poll()
		events <- agent.PressureEvent{Level: "low", MemAvailable: 400 * MiB}
		waitResizes(t, vm, 1) // deflated to 800 MiB

		// Poll with plenty of free memory during cooldown: must NOT inflate.
		vm.mu.Lock()
		vm.avail = 3500 * MiB
		vm.mu.Unlock()
		now = now.Add(30 * time.Second)
		p.poll()
		if r := vm.getResizes(); len(r) != 1 {
			t.Fatalf("inflated during cooldown: %v", r)
		}

		// Poll with low memory during cooldown: deflation IS still allowed.
		vm.mu.Lock()
		vm.avail = 200 * MiB
		vm.mu.Unlock()
		p.poll()
		if r := vm.getResizes(); len(r) != 2 || r[1] != 0 {
			t.Fatalf("deflation blocked during cooldown: %v", r)
		}

		// After cooldown elapses, inflation resumes.
		vm.mu.Lock()
		vm.avail = 3500 * MiB
		vm.mu.Unlock()
		now = now.Add(31 * time.Second)
		p.poll()
		if r := vm.getResizes(); len(r) != 3 || r[2] == 0 {
			t.Fatalf("did not resume inflation after cooldown: %v", r)
		}
	})

	t.Run("404 disables pressure watcher for the run", func(t *testing.T) {
		var calls atomic.Int32
		done := make(chan struct{})
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(context.Context, uint64, func(agent.PressureEvent)) error {
				if calls.Add(1) == 1 {
					defer close(done)
				}
				return agent.ErrUnsupported
			},
		}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)

		p.poll()
		<-done
		deadline := time.Now().Add(time.Second)
		for {
			p.mu.Lock()
			noP := p.watches["a"].noPressure
			p.mu.Unlock()
			if noP {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for noPressure to be set")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Subsequent polls must not restart the watcher.
		p.poll()
		time.Sleep(20 * time.Millisecond)
		if got := calls.Load(); got != 1 {
			t.Fatalf("WatchPressure called %d times, want 1", got)
		}
	})

	t.Run("reconnects on transient error and stops when box stops", func(t *testing.T) {
		var calls atomic.Int32
		secondStarted := make(chan struct{})
		secondCanceled := make(chan struct{})
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, _ func(agent.PressureEvent)) error {
				if calls.Add(1) == 1 {
					return errors.New("transient eof")
				}
				close(secondStarted)
				<-ctx.Done()
				close(secondCanceled)
				return ctx.Err()
			},
		}
		p := New(fakeObjects{}, vm)
		p.pressureBackoff = 5 * time.Millisecond
		t.Cleanup(p.stopWatchers)

		p.poll()
		select {
		case <-secondStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reconnect")
		}

		// Stopping the box cancels the watcher on the next poll.
		vm.mu.Lock()
		vm.stopped = true
		vm.mu.Unlock()
		p.poll()
		select {
		case <-secondCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for watcher cancel on box stop")
		}
	})

	t.Run("continuing pressure extends cooldown even when balloon is already 0", func(t *testing.T) {
		var nowMu sync.Mutex
		now := time.Now()
		events := make(chan agent.PressureEvent, 4)
		handled := make(chan struct{}, 4)
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, onEvent func(agent.PressureEvent)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case ev := <-events:
						onEvent(ev)
						handled <- struct{}{}
					}
				}
			},
		}
		p := New(fakeObjects{}, vm)
		p.now = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		t.Cleanup(p.stopWatchers)

		p.poll()
		events <- agent.PressureEvent{Level: "full", MemAvailable: 100 * MiB}
		<-handled
		if r := vm.getResizes(); len(r) != 1 || r[0] != 0 {
			t.Fatalf("initial full resizes = %v, want [0]", r)
		}

		// 50s later, another "full" event while balloon == 0 must extend cooldown.
		nowMu.Lock()
		now = now.Add(50 * time.Second)
		nowMu.Unlock()
		events <- agent.PressureEvent{Level: "full", MemAvailable: 100 * MiB}
		<-handled
		if r := vm.getResizes(); len(r) != 1 {
			t.Fatalf("unexpected resize when balloon == 0: %v", r)
		}

		// 20s later (70s after first event, 20s after second): still in cooldown.
		nowMu.Lock()
		now = now.Add(20 * time.Second)
		nowMu.Unlock()
		vm.mu.Lock()
		vm.avail = 3500 * MiB
		vm.mu.Unlock()
		p.poll()
		if r := vm.getResizes(); len(r) != 1 {
			t.Fatalf("inflated during extended cooldown: %v", r)
		}
	})

	t.Run("some and full still deflate when BalloonInfo fails after resize error", func(t *testing.T) {
		events := make(chan agent.PressureEvent, 4)
		handled := make(chan struct{}, 4)
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, onEvent func(agent.PressureEvent)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case ev := <-events:
						onEvent(ev)
						handled <- struct{}{}
					}
				}
			},
		}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)

		p.poll()
		// Simulate uncertain balloon state + failing BalloonInfo.
		p.mu.Lock()
		p.watches["a"].balloonInit = false
		p.mu.Unlock()
		vm.mu.Lock()
		vm.infoErr = errors.New("vmm busy")
		vm.mu.Unlock()

		events <- agent.PressureEvent{Level: "full", MemAvailable: 50 * MiB}
		<-handled
		if r := vm.getResizes(); len(r) != 1 || r[0] != 0 {
			t.Fatalf("full with failing BalloonInfo: resizes = %v, want [0]", r)
		}
	})

	t.Run("concurrent poll with since update and pressure events is race-free", func(t *testing.T) {
		events := make(chan agent.PressureEvent, 64)
		handled := make(chan struct{}, 64)
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 3500 * MiB},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, onEvent func(agent.PressureEvent)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case ev := <-events:
						onEvent(ev)
						handled <- struct{}{}
					}
				}
			},
		}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)

		// Start with guessed since (zero), then update to reported since concurrently.
		p.poll()
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 20 {
				events <- agent.PressureEvent{Level: "low", MemAvailable: 350 * MiB}
				events <- agent.PressureEvent{Level: "some", MemAvailable: 200 * MiB}
			}
		})
		wg.Go(func() {
			vm.mu.Lock()
			vm.since = time.Now().Add(-time.Minute)
			vm.mu.Unlock()
			for range 20 {
				p.poll()
			}
		})
		wg.Wait()
		for range 40 {
			<-handled
		}
	})

	t.Run("box restart replaces watcher and cancels old one", func(t *testing.T) {
		var calls atomic.Int32
		firstStarted := make(chan struct{})
		firstCanceled := make(chan struct{})
		secondStarted := make(chan struct{})
		vm := &fakeBalloonVM{
			fakeVM:  fakeVM{avail: 550 * MiB, since: time.Now().Add(-time.Minute)},
			memSize: 4096 * MiB,
			balloon: 1024 * MiB,
			watchFn: func(ctx context.Context, _ uint64, _ func(agent.PressureEvent)) error {
				if calls.Add(1) == 1 {
					close(firstStarted)
					<-ctx.Done()
					close(firstCanceled)
					return ctx.Err()
				}
				close(secondStarted)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		p := New(fakeObjects{}, vm)
		t.Cleanup(p.stopWatchers)

		p.poll()
		select {
		case <-firstStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first watcher start")
		}
		vm.mu.Lock()
		vm.since = time.Now()
		vm.mu.Unlock()
		p.poll()

		select {
		case <-firstCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for old watcher cancel on box restart")
		}
		select {
		case <-secondStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for new watcher start on box restart")
		}
	})
}
