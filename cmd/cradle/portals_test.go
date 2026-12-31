package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/egress"
	"github.com/makethisright/cradle/internal/portal"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
)

// memorySets stands in for the router's nftables sets, and for its mode.
type memorySets struct {
	mode func() string

	mu    sync.Mutex
	pairs map[string][]core.PortalAllowedPair
	fail  error
	log   []string // the portal's mode at each Sync, if it had pairs
}

func (s *memorySets) Allow(set string, pairs []core.PortalAllowedPair) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairs[set] = append(s.pairs[set], pairs...)
	return nil
}

func (s *memorySets) Sync(set string, pairs []core.PortalAllowedPair) error {
	mode := s.mode()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.pairs[set] = slices.Clone(pairs)
	if len(pairs) > 0 {
		s.log = append(s.log, mode)
	}
	return nil
}

func (s *memorySets) Unresolved(string) (map[egress.UnresolvedEntry]time.Time, error) {
	return nil, nil
}

func (s *memorySets) allows(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.pairs["p0_allowed"], func(p core.PortalAllowedPair) bool { return p.DestIP.String() == addr })
}

// portalHost is the daemon's portals and a tenant's egress helper, which talk
// over its control socket.
type portalHost struct {
	*portal.Plugin
	objs    *objects.Objects
	sock    string
	helper  *egress.Helper
	sets    *memorySets
	stop    func()
	drained func() // runs once, when the daemon has a batch that isn't saved yet
}

func newPortalHost(t *testing.T) *portalHost {
	t.Helper()
	dir := t.TempDir()
	h := &portalHost{sock: filepath.Join(dir, "ctrl.sock")}
	h.objs = &objects.Objects{
		State: must(state.Open(filepath.Join(dir, "state.db"))), Run: &run.Runner{State: dir, Dir: filepath.Join(dir, "run")},
		Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
	st := must(portal.OpenStore(filepath.Join(dir, "portals.db")))
	t.Cleanup(func() { h.objs.State.Close(); st.Close() })
	h.Plugin = newPortals(st, h.objs)
	sync, drain := portalHooks(st, h.objs, func(string) string { return h.sock })
	h.SetHooks(sync, func(ctx context.Context, tenant, ack string) (portal.DrainBatch, error) {
		b, err := drain(ctx, tenant, ack)
		if fn := h.drained; fn != nil {
			h.drained = nil
			fn()
		}
		return b, err
	})
	must(h.objs.Apply(core.Change{Put: []conf.Object{
		{Kind: conf.KindPortal, Name: "out.default", Settings: []conf.Setting{{Key: "Route", Value: "default service:direct"}}},
		{Kind: conf.KindNetwork, Name: "dev.default", Settings: []conf.Setting{{Key: "Route", Value: "default portal:out"}}},
	}}))
	h.start(t)
	return h
}

// start runs a new helper with empty sets, as after a restart of the router.
func (h *portalHost) start(t *testing.T) {
	t.Helper()
	if h.stop != nil {
		h.stop()
	}
	h.sets = &memorySets{mode: h.mode, pairs: map[string][]core.PortalAllowedPair{}}
	h.helper = &egress.Helper{File: dns.Path(h.objs.Zones, conf.DefaultTenant), Tenant: conf.DefaultTenant, Sets: h.sets, Events: io.Discard}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- egress.ServeControl(ctx, h.sock, h.helper) }()
	h.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(h.stop)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := egress.ScrapeMetrics(ctx, h.sock); err == nil {
			return
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

func (h *portalHost) mode() string { return must(h.objs.Load()).Config.Portals["out.default"].Mode }

func (h *portalHost) lookup(t *testing.T, name, verdict, addr string) {
	t.Helper()
	data := must(json.Marshal(dns.Lookup{
		Portal: "out.default", From: netip.MustParseAddr("10.44.0.3"), Name: name, Type: "A",
		Verdict: verdict, Addresses: []netip.Addr{netip.MustParseAddr(addr)},
	}))
	if err := h.helper.Handle(string(data)); err != nil {
		t.Fatal(err)
	}
}

func (h *portalHost) decide(ctx context.Context, domain, action string) error {
	return h.Decide(ctx, core.PortalDecision{Portal: "out.default", Changes: []core.PortalRuleChange{{Pattern: domain, Action: action}}})
}

func TestPortalLifecycle(t *testing.T) {
	h, ctx := newPortalHost(t), t.Context()
	h.lookup(t, "a.example.com", conf.VerdictAudited, "93.184.216.1")
	h.lookup(t, "b.example.com", conf.VerdictAudited, "93.184.216.2")
	if err := h.decide(ctx, "b.example.com", conf.ActionDeny); err != nil {
		t.Fatal(err)
	}

	res, err := h.AllowObserved(ctx, core.AllowObservedRequest{Portal: "out.default", Enforce: true})
	if err != nil || h.mode() != conf.Enforce || !slices.Equal(res.Allowed, []string{"a.example.com"}) {
		t.Fatalf("%+v, %v, mode %s", res, err, h.mode())
	}
	if len(h.sets.log) == 0 || h.sets.log[0] != conf.Audit {
		t.Errorf("modes when the set was filled: %q, want audit first", h.sets.log)
	}
	if !h.sets.allows("93.184.216.1") || h.sets.allows("93.184.216.2") {
		t.Errorf("allowed %v", h.sets.pairs)
	}

	h.start(t)
	if _, err := h.Observe(ctx, core.PortalQuery{Portal: "out.default"}); err != nil { // drains, as Run does
		t.Fatal(err)
	}
	if !h.sets.allows("93.184.216.1") || h.sets.allows("93.184.216.2") {
		t.Errorf("allowed after a restart: %v", h.sets.pairs)
	}

	if err := h.decide(ctx, "a.example.com", conf.ActionDeny); err != nil {
		t.Fatal(err)
	}
	if h.sets.allows("93.184.216.1") {
		t.Error("still allowed after a deny")
	}

	h.stop()
	if err := h.decide(ctx, "a.example.com", conf.ActionAllow); err != nil {
		t.Errorf("without a helper: %v", err)
	}
}

// A lookup that comes during a change keeps its address.
func TestPortalLookupDuringChange(t *testing.T) {
	h, ctx := newPortalHost(t), t.Context()
	if err := h.decide(ctx, "a.example.com", conf.ActionAllow); err != nil {
		t.Fatal(err)
	}
	h.drained = func() { h.lookup(t, "a.example.com", conf.VerdictAllowed, "93.184.216.1") }
	if err := h.decide(ctx, "c.example.com", conf.ActionAllow); err != nil {
		t.Fatal(err)
	}
	if !h.sets.allows("93.184.216.1") {
		t.Errorf("allowed %v", h.sets.pairs)
	}
}

func TestPortalSyncFails(t *testing.T) {
	h, ctx := newPortalHost(t), t.Context()
	h.lookup(t, "a.example.com", conf.VerdictAudited, "93.184.216.1")
	h.sets.fail = errors.New("no space")
	if err := h.decide(ctx, "a.example.com", conf.ActionAllow); !errors.Is(err, core.ErrNotApplied) {
		t.Errorf("a rule that the router doesn't follow: %v", err)
	}
	if err := h.SetMode(ctx, "out.default", conf.Enforce, core.AuditActor{}); err == nil || h.mode() != conf.Audit {
		t.Errorf("enforces without the allowed addresses: %v, mode %s", err, h.mode())
	}
	h.sets.fail = nil
	if _, err := h.Observe(ctx, core.PortalQuery{Portal: "out.default"}); err != nil {
		t.Fatal(err)
	}
	if !h.sets.allows("93.184.216.1") {
		t.Error("the next drain doesn't try again")
	}
}
