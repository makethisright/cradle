// Package metrics is a plugin that asks the running boxes what they measure in
// themselves, and takes back the memory that they don't use.
package metrics

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
)

const (
	// every is how often poll asks each running box.
	every = 10 * time.Second
	// silentAfter is how long a box's agent may go without answering
	// before the box counts as unresponsive.
	silentAfter = 30 * time.Second
)

// Plugin adds metrics to the list of boxes, and resizes their balloons.
type Plugin struct {
	objects core.Objects
	boxes   core.Boxes

	now             func() time.Time
	pressureBackoff time.Duration

	watchWG sync.WaitGroup

	mu      sync.Mutex
	watches map[string]*watch // by box, as poll last saw them
}

func New(objects core.Objects, boxes core.Boxes) *Plugin {
	p := &Plugin{
		objects:         objects,
		boxes:           boxes,
		now:             time.Now,
		pressureBackoff: time.Second,
		watches:         map[string]*watch{},
	}
	boxes.Describe(p.describe)
	return p
}

func (p *Plugin) Routes(_, _ *http.ServeMux) {}

func (p *Plugin) Run(ctx context.Context) error {
	defer p.stopWatchers()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.pollContext(ctx)
		}
	}
}

func (p *Plugin) stopWatchers() {
	p.mu.Lock()
	var cancels []context.CancelFunc
	for _, w := range p.watches {
		if w.cancel != nil {
			cancels = append(cancels, w.cancel)
			w.cancel = nil
		}
	}
	p.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	p.watchWG.Wait()
}

func (p *Plugin) describe(boxes []api.Box) error {
	for i := range boxes {
		b := &boxes[i]
		b.Metrics, b.Unresponsive = p.watched(b.Name, b.State)
	}
	return nil
}

// watch is what poll knows of one run of a box.
type watch struct {
	since          time.Time          // when this run started running, or was first seen to
	guessed        bool               // since is when it was first seen; its supervisor hasn't said
	last           *api.Metrics       // the last answer, nil until one comes
	silent         bool               // logged as unresponsive
	memSize        uint64             // boot-time guest RAM size from the VMM, in bytes
	minBytes       uint64             // minimum guest RAM floor, in bytes
	balloon        uint64             // last known desired_balloon, in bytes
	balloonInit    bool               // whether we have reconciled the balloon from the VMM
	noBalloon      bool               // VMM confirmed the VM has no balloon device
	lastPressure   time.Time          // last time a pressure event triggered deflation
	noPressure     bool               // guest agent returned 404 for /pressure
	pressureActive bool               // whether a pressure watcher goroutine is running
	cancel         context.CancelFunc // cancels this run's pressure watcher
	resizeMu       sync.Mutex         // serializes balloon init/resize for this run
}

// unresponsive reports whether w's box has had silentAfter to answer,
// from the start of its run or its last answer, and hasn't.
func (w *watch) unresponsive(now time.Time) bool {
	from := w.since
	if w.last != nil && w.last.At.After(from) {
		from = w.last.At
	}
	return now.Sub(from) > silentAfter
}

// poll asks every running box for its metrics once, and keeps the
// answers for listing. A box whose agent stays silent is logged, and
// listed, as unresponsive: a watchdog that only tells, for now.
func (p *Plugin) poll() {
	p.pollContext(context.Background())
}

func (p *Plugin) pollContext(ctx context.Context) {
	saved, err := p.objects.Load()
	if err != nil {
		slog.Error("metrics", "error", err)
		return
	}
	now := p.now()
	var cancels []context.CancelFunc
	p.mu.Lock()
	running := map[string]*watch{}
	for name := range saved.Config.Boxes {
		st := p.boxes.State(name)
		if st.Phase != api.Running {
			continue
		}
		w := p.watches[name]
		switch {
		case w == nil || st.Since.After(w.since): // a new run
			w = &watch{since: st.Since}
			if st.Since.IsZero() { // running before its supervisor spoke
				w.since, w.guessed = now, true
			}
		case w.guessed && !st.Since.IsZero(): // and now it has
			w.since, w.guessed = st.Since, false
		}
		running[name] = w
	}
	for name, old := range p.watches {
		if running[name] != old && old.cancel != nil {
			cancels = append(cancels, old.cancel)
			old.cancel = nil
		}
	}
	p.watches = running // a box that stopped is forgotten
	p.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	var wg sync.WaitGroup
	for name, w := range running {
		box := saved.Config.Boxes[name]
		wg.Go(func() { p.pollBox(ctx, name, box, w) })
	}
	wg.Wait()
}

func (p *Plugin) pollBox(ctx context.Context, name string, box *conf.Box, w *watch) {
	met, err := p.boxes.Metrics(name)
	if errors.Is(err, core.ErrNotRunning) {
		return
	}
	met.At = p.now()
	p.mu.Lock()
	switch {
	case err == nil:
		w.last = &met
		if w.silent {
			slog.Info("box answers again", "box", name)
			w.silent = false
		}
	case !w.silent && w.unresponsive(met.At):
		slog.Warn("box unresponsive", "box", name, "error", err)
		w.silent = true
	}
	p.mu.Unlock()

	if err != nil {
		p.deflateBalloon(name, w)
		return
	}
	maxMB := cmp.Or(box.Workload.MemoryMB, conf.DefaultMemoryMB)
	minMB := box.MemoryMinMB
	if minMB == 0 {
		minMB = conf.DefaultMemoryMinMB(maxMB)
	}
	p.adjustBalloon(ctx, name, w, uint64(maxMB)<<20, uint64(minMB)<<20, met)
}

const (
	balloonAlign       = 1 << 20   // 1 MiB
	balloonMinStep     = 64 << 20  // 64 MiB deadband and minimum step
	balloonMaxInflate  = 256 << 20 // 256 MiB max inflation per poll tick
	balloonMinHead     = 256 << 20 // 256 MiB minimum MemAvailable headroom
	balloonMaxHead     = 512 << 20 // 512 MiB maximum MemAvailable headroom
	pressureCooldown   = 60 * time.Second
	pressureMaxBackoff = 5 * time.Second
)

func balloonHeadroom(maxBytes uint64) uint64 {
	return min(max(maxBytes/8, balloonMinHead), balloonMaxHead)
}

// sameRun reports whether box name is still on the same run that w was
// created for (not stopped or restarted since w was captured).
func (p *Plugin) sameRun(name string, w *watch) bool {
	st := p.boxes.State(name)
	if st.Phase != api.Running {
		return false
	}
	p.mu.Lock()
	ok := p.watches[name] == w && !st.Since.After(w.since)
	p.mu.Unlock()
	return ok
}

// initBalloonLocked reconciles w's balloon state from the VMM once per run,
// returning whether the VM has a balloon device and its state is known.
// Callers must hold w.resizeMu.
func (p *Plugin) initBalloonLocked(name string, w *watch) bool {
	if !p.sameRun(name, w) {
		return false
	}
	p.mu.Lock()
	if w.noBalloon {
		p.mu.Unlock()
		return false
	}
	if w.balloonInit {
		p.mu.Unlock()
		return true
	}
	p.mu.Unlock()

	info, err := p.boxes.BalloonInfo(name)
	if errors.Is(err, driver.ErrNoBalloon) {
		p.mu.Lock()
		w.noBalloon = true
		p.mu.Unlock()
		return false
	}
	if err != nil {
		slog.Warn("balloon info failed", "box", name, "error", err)
		return false
	}
	if !p.sameRun(name, w) {
		return false
	}
	p.mu.Lock()
	w.memSize = info.MemSize
	w.balloon = info.BalloonSize
	w.balloonInit = true
	p.mu.Unlock()
	return true
}

// adjustBalloon inflates or deflates box name's memory balloon based on its
// last metrics, keeping MemAvailable near headroom without going below minBytes.
func (p *Plugin) adjustBalloon(ctx context.Context, name string, w *watch, maxBytes, minBytes uint64, met api.Metrics) {
	w.resizeMu.Lock()
	defer w.resizeMu.Unlock()

	if !p.initBalloonLocked(name, w) {
		return
	}
	p.mu.Lock()
	cur, memSize, lastPressure := w.balloon, w.memSize, w.lastPressure
	if memSize > 0 {
		maxBytes = memSize
	}
	minBytes = min(minBytes, maxBytes)
	w.minBytes = minBytes
	p.mu.Unlock()

	p.ensurePressureWatcher(ctx, name, w, balloonHeadroom(maxBytes))

	if target, change := nextBalloon(cur, maxBytes, minBytes, met.MemAvailable); change {
		if target > cur && !lastPressure.IsZero() && p.now().Sub(lastPressure) < pressureCooldown {
			return
		}
		p.resizeBalloonLocked(name, w, target)
	}
}

func (p *Plugin) ensurePressureWatcher(ctx context.Context, name string, w *watch, headroom uint64) {
	p.mu.Lock()
	if w.noBalloon || w.noPressure || w.pressureActive || !w.balloonInit || p.watches[name] != w {
		p.mu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.pressureActive = true
	p.watchWG.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.watchWG.Done()
		p.watchPressure(wctx, cancel, name, w, headroom)
	}()
}

func (p *Plugin) watchPressure(ctx context.Context, cancel context.CancelFunc, name string, w *watch, headroom uint64) {
	defer func() {
		cancel()
		p.mu.Lock()
		w.pressureActive = false
		p.mu.Unlock()
	}()
	baseBackoff := cmp.Or(p.pressureBackoff, time.Second)
	backoff := baseBackoff
	for {
		if ctx.Err() != nil || !p.sameRun(name, w) {
			return
		}
		started := p.now()
		gotEvent := false
		err := p.boxes.WatchPressure(ctx, name, headroom, func(ev agent.PressureEvent) {
			gotEvent = true
			p.handlePressure(ctx, name, w, ev)
		})
		if ctx.Err() != nil || !p.sameRun(name, w) {
			return
		}
		if errors.Is(err, agent.ErrUnsupported) {
			p.mu.Lock()
			w.noPressure = true
			p.mu.Unlock()
			return
		}
		if errors.Is(err, core.ErrNotRunning) {
			return
		}
		if err != nil {
			slog.Debug("pressure watch disconnected", "box", name, "error", err)
		}
		if gotEvent || p.now().Sub(started) > 10*time.Second {
			backoff = baseBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, pressureMaxBackoff)
	}
}

func (p *Plugin) handlePressure(ctx context.Context, name string, w *watch, ev agent.PressureEvent) {
	w.resizeMu.Lock()
	defer w.resizeMu.Unlock()

	if ctx.Err() != nil || !p.sameRun(name, w) {
		return
	}

	switch ev.Level {
	case "full", "some":
		inited := p.initBalloonLocked(name, w)
		p.mu.Lock()
		noBalloon := w.noBalloon
		cur := w.balloon
		if !noBalloon {
			w.lastPressure = p.now()
		}
		p.mu.Unlock()
		if noBalloon || (inited && cur == 0) {
			return
		}
		p.resizeBalloonLocked(name, w, 0)
	case "low":
		if !p.initBalloonLocked(name, w) {
			return
		}
		p.mu.Lock()
		cur, memSize, minBytes := w.balloon, w.memSize, w.minBytes
		p.mu.Unlock()
		if cur == 0 {
			return
		}
		target, change := nextBalloon(cur, memSize, min(minBytes, memSize), ev.MemAvailable)
		if !change || target >= cur {
			return
		}
		p.mu.Lock()
		w.lastPressure = p.now()
		p.mu.Unlock()
		p.resizeBalloonLocked(name, w, target)
	}
}

// deflateBalloon drops the balloon to 0 when a VM's agent stops answering,
// in case it is thrashing under memory pressure.
func (p *Plugin) deflateBalloon(name string, w *watch) {
	w.resizeMu.Lock()
	defer w.resizeMu.Unlock()

	inited := p.initBalloonLocked(name, w)
	p.mu.Lock()
	skip := w.noBalloon || (inited && w.balloon == 0)
	p.mu.Unlock()
	if !skip {
		p.resizeBalloonLocked(name, w, 0)
	}
}

func (p *Plugin) resizeBalloonLocked(name string, w *watch, target uint64) {
	if !p.sameRun(name, w) {
		return
	}
	if err := p.boxes.ResizeBalloon(name, target); err != nil {
		p.mu.Lock()
		if errors.Is(err, driver.ErrNoBalloon) {
			w.noBalloon = true
		} else {
			// The VMM may have applied target before the error/timeout; force
			// reconciliation on the next poll instead of trusting cached state.
			w.balloonInit = false
		}
		p.mu.Unlock()
		if !errors.Is(err, driver.ErrNoBalloon) {
			slog.Warn("balloon resize failed", "box", name, "bytes", target, "error", err)
		}
		return
	}
	p.mu.Lock()
	w.balloon = target
	p.mu.Unlock()
}

// nextBalloon picks the next virtio-balloon target in bytes given the
// current target, the box's memory bounds, and the guest's MemAvailable.
// It deflates aggressively when available memory drops below headroom
// (straight to 0 below half headroom) and inflates gradually when idle.
func nextBalloon(current, maxBytes, minBytes, memAvail uint64) (uint64, bool) {
	if maxBytes <= minBytes {
		return 0, current != 0
	}
	maxBalloon := (maxBytes - minBytes) &^ (balloonAlign - 1)
	headroom := balloonHeadroom(maxBytes)

	if memAvail < headroom/2 {
		return 0, current != 0
	}
	if memAvail < headroom {
		if current == 0 {
			return 0, false
		}
		deflate := max((headroom-memAvail)*2, balloonMinStep)
		if deflate >= current {
			return 0, true
		}
		target := min((current-deflate)&^(balloonAlign-1), maxBalloon)
		return target, target != current
	}
	if current > maxBalloon {
		return maxBalloon, true
	}
	if current == maxBalloon {
		return current, false
	}
	step := min((memAvail-headroom)/4, balloonMaxInflate) &^ (balloonAlign - 1)
	if step < balloonMinStep {
		return current, false
	}
	target := min(current+step, maxBalloon) &^ (balloonAlign - 1)
	if target <= current || (target-current < balloonMinStep && target < maxBalloon) {
		return current, false
	}
	return target, true
}

// watched is what poll last learned of box name's run in state st:
// nothing if it doesn't run, or runs anew since the last poll.
func (p *Plugin) watched(name string, st api.State) (last *api.Metrics, unresponsive bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.watches[name]
	if w == nil || st.Phase != api.Running || st.Since.After(w.since) {
		return nil, false
	}
	return w.last, w.unresponsive(p.now())
}
