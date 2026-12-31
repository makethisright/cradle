package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

const (
	drainEvery  = 2 * time.Second
	pruneEvery  = time.Hour
	observedTTL = 30 * 24 * time.Hour
)

// SyncFunc pushes updated DNS zone files and syncs router nftables sets for
// tenant after a portal's rules or mode change, or a restart of its helper. It
// does nothing for a helper that doesn't run.
type SyncFunc func(ctx context.Context, tenant string) error

// DrainFunc drains buffered observations and DNS cache deltas from
// cradle-egress@<tenant>. ack is the ID of the last batch that was saved.
type DrainFunc func(ctx context.Context, tenant, ack string) (DrainBatch, error)

// Plugin implements core.Portals and core.Plugin.
type Plugin struct {
	store   *Store
	objects core.Objects
	node    string
	sync    SyncFunc
	drain   DrainFunc

	// mu is held from a drain until what it returned is saved, and during a
	// sync, which would otherwise remove addresses that are in between.
	mu     sync.Mutex
	acked  map[string]string // by tenant: the last batch that was saved
	synced map[string]string // by tenant: the helper instance whose sets are complete
}

// Options configures a portal Plugin.
type Options struct {
	Store   *Store
	Objects core.Objects
	Node    string
	Sync    SyncFunc
	Drain   DrainFunc
}

// New constructs the portal plugin and registers its observer on Objects.
func New(o Options) *Plugin {
	p := &Plugin{
		store:   o.Store,
		objects: o.Objects,
		node:    cmp.Or(o.Node, DefaultNode),
		sync:    o.Sync,
		drain:   o.Drain,
		acked:   map[string]string{},
		synced:  map[string]string{},
	}
	if o.Objects != nil {
		o.Objects.Observe(core.Observer{
			Changed: p.onChanged,
		})
	}
	return p
}

// Store returns the underlying Store for router zone writing and set hydration.
func (p *Plugin) Store() *Store { return p.store }

// SetHooks sets the zone/set sync and telemetry drain hooks after wiring.
func (p *Plugin) SetHooks(sync SyncFunc, drain DrainFunc) {
	p.sync, p.drain = sync, drain
}

func (p *Plugin) onChanged(ev *core.Event) error {
	var errs []error
	for _, k := range ev.Remove {
		if k.Kind != conf.KindPortal {
			continue
		}
		if err := p.store.DeletePortal(k.Name, core.AuditActor{Actor: "host", Source: "core", Reason: "portal removed"}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Routes registers the daemon's host-side portal API routes for the CLI.
func (p *Plugin) Routes(api, _ *http.ServeMux) {
	api.HandleFunc("GET /v1/portals/{name}/observed", httpapi.JSON(p.handleObserved))
	api.HandleFunc("GET /v1/portals/{name}/rules", httpapi.JSON(p.handleRules))
	api.HandleFunc("GET /v1/portals/{name}/audit", httpapi.JSON(p.handleAudit))
	api.HandleFunc("POST /v1/portals/{name}/decide", httpapi.JSON(p.handleDecide))
	api.HandleFunc("POST /v1/portals/{name}/allow-observed", httpapi.JSON(p.handleAllowObserved))
	api.HandleFunc("POST /v1/portals/{name}/mode", httpapi.JSON(p.handleSetMode))
	api.HandleFunc("POST /v1/portals/{name}/clear-observed", httpapi.JSON(p.handleClearObserved))
}

// Run periodically drains telemetry from tenant egress helpers and prunes
// expired dns_cache / stale observed rows.
func (p *Plugin) Run(ctx context.Context) error {
	drainTick := time.NewTicker(drainEvery)
	pruneTick := time.NewTicker(pruneEvery)
	defer drainTick.Stop()
	defer pruneTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-drainTick.C:
			p.drainAll(ctx)
		case <-pruneTick.C:
			if err := p.store.Prune(observedTTL); err != nil {
				slog.Warn("pruning portal store", "error", err)
			}
		}
	}
}

func (p *Plugin) drainAll(ctx context.Context) {
	if p.drain == nil || p.objects == nil {
		return
	}
	st, err := p.objects.Load()
	if err != nil {
		return
	}
	for _, tenant := range st.Config.RouterTenants() {
		p.drainTenant(ctx, tenant)
	}
}

func (p *Plugin) drainTenant(ctx context.Context, tenant string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drainLocked(ctx, tenant)
}

// drainLocked saves what tenant's helper has recorded, and fills the sets of a
// helper that is new.
func (p *Plugin) drainLocked(ctx context.Context, tenant string) {
	if p.drain == nil {
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	batch, err := p.drain(dctx, tenant, p.acked[tenant])
	if err != nil {
		return
	}
	for i := range batch.Observed {
		batch.Observed[i].Node = p.node
	}
	for i := range batch.DNSCache {
		batch.DNSCache[i].Node = p.node
	}
	if err := p.store.Ingest(batch); err != nil {
		slog.Warn("ingesting portal telemetry", "tenant", tenant, "error", err)
		return // the helper sends it again
	}
	if batch.ID != "" {
		p.acked[tenant] = batch.ID
	}
	if batch.Instance == p.synced[tenant] {
		return
	}
	if err := p.syncLocked(ctx, tenant); err != nil {
		slog.Warn("restoring portal allowed sets", "tenant", tenant, "error", err)
		return
	}
	p.synced[tenant] = batch.Instance
}

func (p *Plugin) requirePortal(name string) (*conf.Portal, error) {
	if p.objects == nil {
		return nil, fmt.Errorf("no portal %q", name)
	}
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	portal := st.Config.Portals[name]
	if portal == nil {
		if prob := st.Problem(conf.KindPortal, name); prob != nil {
			return nil, prob
		}
		return nil, fmt.Errorf("no portal %q", name)
	}
	return portal, nil
}

// syncLocked updates tenant's zone and sets. If it fails, the next drain tries
// again.
func (p *Plugin) syncLocked(ctx context.Context, tenant string) error {
	if p.sync == nil {
		return nil
	}
	err := p.sync(ctx, tenant)
	if err != nil {
		delete(p.synced, tenant)
	}
	return err
}

// resync makes the resolver and the router of tenant follow what is saved.
func (p *Plugin) resync(ctx context.Context, tenant string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drainLocked(ctx, tenant)
	return p.syncLocked(ctx, tenant)
}

// update saves a change of portal's rules with fn, and makes the resolver and
// the router follow it.
func (p *Plugin) update(ctx context.Context, portal string, fn func() error) error {
	tenant := conf.TenantOf(portal)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drainLocked(ctx, tenant)
	if err := fn(); err != nil {
		return err
	}
	if err := p.syncLocked(ctx, tenant); err != nil {
		return fmt.Errorf("%w: %w", core.ErrNotApplied, err)
	}
	return nil
}

// Observe implements core.Portals.
func (p *Plugin) Observe(ctx context.Context, q core.PortalQuery) (core.PortalObservationPage, error) {
	if _, err := p.requirePortal(q.Portal); err != nil {
		return core.PortalObservationPage{}, err
	}
	p.drainTenant(ctx, conf.TenantOf(q.Portal))
	return p.store.Observe(q)
}

// Rules implements core.Portals.
func (p *Plugin) Rules(_ context.Context, portal string) ([]core.PortalRule, error) {
	if _, err := p.requirePortal(portal); err != nil {
		return nil, err
	}
	return p.store.Rules(portal)
}

// AuditLog implements core.Portals.
func (p *Plugin) AuditLog(_ context.Context, portal string, limit int, beforeID int64) ([]core.PortalAuditEntry, error) {
	return p.store.AuditLog(portal, limit, beforeID)
}

// Decide implements core.Portals.
func (p *Plugin) Decide(ctx context.Context, req core.PortalDecision) error {
	if _, err := p.requirePortal(req.Portal); err != nil {
		return err
	}
	return p.update(ctx, req.Portal, func() error { return p.store.Decide(req) })
}

// AllowObserved implements core.Portals.
func (p *Plugin) AllowObserved(ctx context.Context, req core.AllowObservedRequest) (core.AllowObservedResult, error) {
	portal, err := p.requirePortal(req.Portal)
	if err != nil {
		return core.AllowObservedResult{}, err
	}
	mode := portal.Mode
	var allowed []string
	err = p.update(ctx, req.Portal, func() (err error) {
		allowed, err = p.store.AllowObserved(req)
		return err
	})
	if err != nil {
		return core.AllowObservedResult{Allowed: allowed, Mode: mode}, err
	}
	if req.Enforce && mode != conf.Enforce {
		if err := p.SetMode(ctx, req.Portal, conf.Enforce, req.Actor); err != nil {
			return core.AllowObservedResult{Allowed: allowed, Mode: mode}, err
		}
		return core.AllowObservedResult{Allowed: allowed, Mode: conf.Enforce}, nil
	}
	return core.AllowObservedResult{Allowed: allowed, Mode: mode}, nil
}

// SetMode implements core.Portals. It enforces only once the router has the
// addresses that the rules allow.
func (p *Plugin) SetMode(ctx context.Context, name, mode string, actor core.AuditActor) error {
	if mode != conf.Audit && mode != conf.Enforce {
		return fmt.Errorf("invalid mode %q: want audit or enforce", mode)
	}
	if mode == conf.Enforce {
		if err := p.resync(ctx, conf.TenantOf(name)); err != nil {
			return fmt.Errorf("portal %s doesn't enforce yet, as its allowed addresses can't be set: %w", name, err)
		}
	}
	var oldMode string
	_, _, err := core.Update(p.objects, func(st *core.State) (core.Change, error) {
		o, err := st.Object(conf.KindPortal, name)
		if err != nil {
			return core.Change{}, err
		}
		oldMode = conf.Audit
		if v := o.Get("Mode"); len(v) > 0 && v[0] != "" {
			oldMode = v[0]
		}
		o.Set("Mode", mode)
		return core.Change{Put: []conf.Object{o}}, nil
	})
	if err != nil && !errors.Is(err, core.ErrNotApplied) {
		return err
	}
	if oldMode != mode {
		if rerr := p.store.RecordModeChange(name, oldMode, mode, actor); rerr != nil {
			slog.Warn("recording portal mode change", "portal", name, "error", rerr)
		}
	}
	if serr := p.resync(ctx, conf.TenantOf(name)); serr != nil {
		err = errors.Join(err, fmt.Errorf("%w: %w", core.ErrNotApplied, serr))
	}
	return err
}

// ClearObserved implements core.Portals.
func (p *Plugin) ClearObserved(_ context.Context, portal string, _ core.AuditActor) error {
	if _, err := p.requirePortal(portal); err != nil {
		return err
	}
	return p.store.ClearObserved(portal)
}

// Summary implements core.Portals.
func (p *Plugin) Summary(_ context.Context, portal string) (core.PortalSummary, error) {
	return p.store.Summary(portal)
}

func (p *Plugin) handleObserved(r *http.Request) (any, error) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	return p.Observe(r.Context(), core.PortalQuery{
		Portal: r.PathValue("name"),
		Kind:   q.Get("kind"),
		Status: q.Get("status"),
		Search: q.Get("search"),
		Client: q.Get("client"),
		Sort:   q.Get("sort"),
		Limit:  limit,
		Offset: offset,
	})
}

func (p *Plugin) handleRules(r *http.Request) (any, error) {
	return p.Rules(r.Context(), r.PathValue("name"))
}

func (p *Plugin) handleAudit(r *http.Request) (any, error) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	beforeID, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	return p.AuditLog(r.Context(), r.PathValue("name"), limit, beforeID)
}

func (p *Plugin) handleDecide(r *http.Request) (any, error) {
	req, err := httpapi.Decode[core.PortalDecision](r.Body)
	if err != nil {
		return nil, err
	}
	req.Portal = r.PathValue("name")
	req.Actor.Actor = cmp.Or(req.Actor.Actor, "host")
	req.Actor.Source = cmp.Or(req.Actor.Source, "cli")
	return nil, p.Decide(r.Context(), req)
}

func (p *Plugin) handleAllowObserved(r *http.Request) (any, error) {
	req, err := httpapi.Decode[core.AllowObservedRequest](r.Body)
	if err != nil {
		return nil, err
	}
	req.Portal = r.PathValue("name")
	req.Actor.Actor = cmp.Or(req.Actor.Actor, "host")
	req.Actor.Source = cmp.Or(req.Actor.Source, "cli")
	return p.AllowObserved(r.Context(), req)
}

func (p *Plugin) handleSetMode(r *http.Request) (any, error) {
	var body struct {
		Mode   string          `json:"mode"`
		Reason string          `json:"reason,omitempty"`
		Actor  core.AuditActor `json:"actor,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	actor := body.Actor
	actor.Actor = cmp.Or(actor.Actor, "host")
	actor.Source = cmp.Or(actor.Source, "cli")
	actor.Reason = cmp.Or(strings.TrimSpace(actor.Reason), strings.TrimSpace(body.Reason))
	return nil, p.SetMode(r.Context(), r.PathValue("name"), body.Mode, actor)
}

func (p *Plugin) handleClearObserved(r *http.Request) (any, error) {
	return nil, p.ClearObserved(r.Context(), r.PathValue("name"), core.AuditActor{Actor: "host", Source: "cli"})
}
