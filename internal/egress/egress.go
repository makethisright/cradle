// Package egress runs inside each tenant's router netns (cradle-egress@<tenant>)
// to maintain portal nftables sets, emit structured JSON event logs, collect
// unresolved direct-IP attempts, and expose batched rollups and low-cardinality
// Prometheus metrics to cradle daemon (see docs/specs/portals.md).
package egress

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/helper"
	"github.com/makethisright/cradle/internal/portal"
	"github.com/makethisright/cradle/internal/render"
)

// Report tells the egress helper at the other end of c about lookup l.
func Report(c *helper.Client, l dns.Lookup) error {
	request, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return c.Call(string(request))
}

const (
	// maxNewDomainsPerHour caps distinct new observed domains per client per hour.
	maxNewDomainsPerHour = 4096
	maxBufferedObserved  = 32768
	maxBufferedDNSCache  = 65536
)

// DNSDurationBuckets are the histogram upper bounds (in seconds) for
// cradle_portal_dns_duration_seconds.
var DNSDurationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0}

// PortalMetrics holds low-cardinality counters and DNS latency histogram for
// one portal.
type PortalMetrics struct {
	Lookups            map[string]uint64 `json:"lookups"`            // by verdict: allowed, audited, denied
	UnresolvedPackets  map[string]uint64 `json:"unresolvedPackets"`  // by action: audited, dropped
	CardinalityDropped uint64            `json:"cardinalityDropped"` // lookups dropped from observed due to cap
	DNSDurationCounts  []uint64          `json:"dnsDurationCounts"`  // cumulative counts matching DNSDurationBuckets
	DNSDurationSum     float64           `json:"dnsDurationSum"`
	DNSDurationTotal   uint64            `json:"dnsDurationTotal"`
}

// MetricsSnapshot is returned by cradle-egress@<tenant> when scraped by cradle daemon.
type MetricsSnapshot struct {
	Tenant  string                   `json:"tenant"`
	Node    string                   `json:"node"`
	Portals map[string]PortalMetrics `json:"portals"`
}

// SetStore abstracts router nftables set operations for testing.
type SetStore interface {
	Allow(setName string, pairs []core.PortalAllowedPair) error
	Sync(setName string, pairs []core.PortalAllowedPair) error
	Unresolved(setName string) (map[UnresolvedEntry]time.Time, error)
}

// Helper serves one tenant inside cradle-rt-<tenant>.
type Helper struct {
	File   string // /run/cradle-dns/<tenant>.json
	Tenant string
	Node   string
	Sets   SetStore
	Events io.Writer // structured JSON event logs (defaults to os.Stdout)

	mu      sync.Mutex
	zone    dns.Zone
	loaded  time.Time
	failed  map[string]failure // by setName
	eventLg *slog.Logger

	// Per-client cardinality cap (new domains/hour).
	clientCaps map[string]*cardinalityWindow

	// Bounded in-memory rollup buffers drained by cradle daemon.
	observed map[obsKey]*portal.ObservedDelta
	dnsCache map[cacheKey]portal.DNSCacheDelta
	pending  *portal.DrainBatch // handed out, but not known to be saved
	instance string             // tells this process from the one before it
	batches  int

	// Deduplication for Collect of unresolved sets.
	recorded map[string]map[UnresolvedEntry]time.Time // by portal

	// Low-cardinality Prometheus metrics per portal.
	metrics map[string]*PortalMetrics
}

type failure struct {
	at  time.Time
	err error
}

type cardinalityWindow struct {
	resetAt time.Time
	seen    map[string]struct{}
}

type obsKey struct {
	portal, client, kind, target, proto string
	port                                int
}

type cacheKey struct {
	portal, clientIP, domain, ip string
}

func (h *Helper) node() string { return cmp.Or(h.Node, portal.DefaultNode) }

func (h *Helper) eventLogger() *slog.Logger {
	if h.eventLg == nil {
		w := h.Events
		if w == nil {
			w = os.Stdout
		}
		h.eventLg = slog.New(slog.NewJSONHandler(w, nil))
	}
	return h.eventLg
}

func (h *Helper) loadZoneLocked() (dns.Zone, error) {
	if time.Since(h.loaded) <= time.Second && (len(h.zone.Clients) > 0 || len(h.zone.Portals) > 0) {
		return h.zone, nil
	}
	z, err := dns.ReadZone(h.File)
	if err != nil {
		return dns.Zone{}, err
	}
	h.zone, h.loaded = z, time.Now()
	return z, nil
}

func (h *Helper) metricsLocked(portalName string) *PortalMetrics {
	if h.metrics == nil {
		h.metrics = map[string]*PortalMetrics{}
	}
	m := h.metrics[portalName]
	if m == nil {
		m = &PortalMetrics{
			Lookups:           map[string]uint64{},
			UnresolvedPackets: map[string]uint64{},
			DNSDurationCounts: make([]uint64, len(DNSDurationBuckets)),
		}
		h.metrics[portalName] = m
	}
	return m
}

// Handle carries out one dns.Lookup report from cradle-dns@<tenant>.
func (h *Helper) Handle(request string) error {
	var l dns.Lookup
	if err := json.Unmarshal([]byte(request), &l); err != nil {
		return err
	}
	now := time.Now().UTC()

	h.mu.Lock()
	defer h.mu.Unlock()

	z, err := h.loadZoneLocked()
	if err != nil {
		return err
	}
	p, ok := z.Portals[l.Portal]
	if !ok {
		return fmt.Errorf("unknown portal %q", l.Portal)
	}
	client := cmp.Or(z.ClientIdentity(l.From), l.From.String())

	// The resolver may have read the zone before the rules changed. A denied
	// lookup stays denied, as the client got no answer.
	outdated := false
	if l.Verdict != conf.VerdictDenied {
		l.Verdict, l.MatchedRule = conf.MatchPortalLists(l.Name, p.Allow, p.Deny, p.Mode)
		outdated = l.Verdict == conf.VerdictDenied
	}

	// Low-cardinality metrics.
	m := h.metricsLocked(l.Portal)
	m.Lookups[l.Verdict]++
	if l.DurationMs >= 0 {
		sec := l.DurationMs / 1000
		m.DNSDurationSum += sec
		m.DNSDurationTotal++
		for i, b := range DNSDurationBuckets {
			if sec <= b {
				m.DNSDurationCounts[i]++
			}
		}
	}

	// Extract distinct public IPv4 addresses.
	var public []netip.Addr
	var ipStrings []string
	for _, a := range l.Addresses {
		if render.Public(a) && !slices.Contains(public, a) {
			public = append(public, a)
			ipStrings = append(ipStrings, a.String())
		}
	}

	// Structured JSON event log (stdout/journald -> VictoriaLogs / SIEM).
	h.eventLogger().Info("portal_dns",
		"node", h.node(),
		"tenant", h.Tenant,
		"portal", l.Portal,
		"client", client,
		"domain", l.Name,
		"qtype", l.Type,
		"ips", ipStrings,
		"verdict", l.Verdict,
		"rule", l.MatchedRule,
	)

	// Record into bounded rollup and dns_cache buffers (subject to per-client cap).
	if h.allowCardinalityLocked(client, l.Name, now) {
		h.recordObservedLocked(obsKey{portal: l.Portal, client: client, kind: "domain", target: l.Name}, l.Verdict, ipStrings, now)
	} else {
		m.CardinalityDropped++
	}

	if l.Verdict != conf.VerdictDenied && len(public) > 0 {
		exp := now.Add(render.ResolvedFor).Unix()
		for _, a := range public {
			h.recordDNSCacheLocked(portal.DNSCacheDelta{
				Portal:    l.Portal,
				Node:      h.node(),
				ClientIP:  l.From.String(),
				Domain:    l.Name,
				IP:        a.String(),
				ExpiresAt: exp,
			})
		}
		pairs := make([]core.PortalAllowedPair, len(public))
		for i, a := range public {
			pairs[i] = core.PortalAllowedPair{ClientIP: l.From, DestIP: a}
		}
		setName := render.PortalAllowedSet(p.Index)
		if l.Verdict == conf.VerdictAudited {
			setName = render.PortalAuditedSet(p.Index)
		}
		if err := h.allowLocked(setName, pairs); err != nil {
			return fmt.Errorf("allowing on %s: %w", setName, err)
		}
	}
	if outdated {
		return fmt.Errorf("%s is no longer allowed on portal %s", l.Name, l.Portal)
	}
	return nil
}

func (h *Helper) allowCardinalityLocked(client, domain string, now time.Time) bool {
	if h.clientCaps == nil {
		h.clientCaps = map[string]*cardinalityWindow{}
	}
	w := h.clientCaps[client]
	if w == nil || now.After(w.resetAt) {
		w = &cardinalityWindow{resetAt: now.Add(time.Hour), seen: map[string]struct{}{}}
		h.clientCaps[client] = w
	}
	if _, ok := w.seen[domain]; ok {
		return true
	}
	if len(w.seen) >= maxNewDomainsPerHour {
		return false
	}
	w.seen[domain] = struct{}{}
	return true
}

func (h *Helper) recordObservedLocked(k obsKey, verdict string, ips []string, at time.Time) {
	if h.observed == nil {
		h.observed = map[obsKey]*portal.ObservedDelta{}
	}
	ts := at.Unix()
	d := h.observed[k]
	if d == nil {
		if len(h.observed) >= maxBufferedObserved {
			return
		}
		d = &portal.ObservedDelta{
			Portal:    k.portal,
			Node:      h.node(),
			Client:    k.client,
			Kind:      k.kind,
			Target:    k.target,
			Proto:     k.proto,
			Port:      k.port,
			FirstSeen: ts,
			LastSeen:  ts,
		}
		h.observed[k] = d
	}
	if ts < d.FirstSeen {
		d.FirstSeen = ts
	}
	if ts >= d.LastSeen {
		d.LastSeen = ts
		d.LastVerdict = verdict
		if len(ips) > 0 {
			d.LastIPs = ips
		}
	}
	switch verdict {
	case conf.VerdictAllowed:
		d.AllowedCount++
	case conf.VerdictAudited:
		d.AuditedCount++
	case conf.VerdictDenied:
		d.DeniedCount++
	}
}

func (h *Helper) recordDNSCacheLocked(c portal.DNSCacheDelta) {
	if h.dnsCache == nil {
		h.dnsCache = map[cacheKey]portal.DNSCacheDelta{}
	}
	k := cacheKey{c.Portal, c.ClientIP, c.Domain, c.IP}
	if _, exists := h.dnsCache[k]; !exists && len(h.dnsCache) >= maxBufferedDNSCache {
		return
	}
	h.dnsCache[k] = c
}

func (h *Helper) allowLocked(setName string, pairs []core.PortalAllowedPair) error {
	if h.Sets == nil {
		return errors.New("no nftables sets configured")
	}
	if f, ok := h.failed[setName]; ok && time.Since(f.at) < time.Second {
		return f.err
	}
	err := h.Sets.Allow(setName, pairs)
	if err == nil {
		delete(h.failed, setName)
		return nil
	}
	if h.failed == nil {
		h.failed = map[string]failure{}
	}
	h.failed[setName] = failure{time.Now(), err}
	return err
}

// Drain returns the buffered observed rollups and dns_cache deltas. It returns
// the same batch again until ack is its ID.
func (h *Helper) Drain(ack string) portal.DrainBatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.instance == "" {
		h.instance = rand.Text()
	}
	if h.pending != nil {
		if h.pending.ID != ack {
			return *h.pending
		}
		h.pending = nil
	}
	batch := portal.DrainBatch{Instance: h.instance}
	if len(h.observed) == 0 && len(h.dnsCache) == 0 {
		return batch
	}
	h.batches++
	batch.ID = fmt.Sprintf("%s-%d", h.instance, h.batches)
	for _, d := range h.observed {
		batch.Observed = append(batch.Observed, *d)
	}
	for _, c := range h.dnsCache {
		batch.DNSCache = append(batch.DNSCache, c)
	}
	h.observed = nil
	h.dnsCache = nil
	h.pending = &batch
	return batch
}

// undrainedLocked is the pairs of portalName that p's rules allow and that the
// daemon may not know yet.
func (h *Helper) undrainedLocked(portalName string, p dns.Portal) []core.PortalAllowedPair {
	var out []core.PortalAllowedPair
	add := func(c portal.DNSCacheDelta) {
		if c.Portal != portalName || c.ExpiresAt <= time.Now().Unix() {
			return
		}
		if verdict, _ := conf.MatchPortalLists(c.Domain, p.Allow, p.Deny, conf.Enforce); verdict != conf.VerdictAllowed {
			return
		}
		client, err1 := netip.ParseAddr(c.ClientIP)
		dest, err2 := netip.ParseAddr(c.IP)
		if err1 == nil && err2 == nil {
			out = append(out, core.PortalAllowedPair{ClientIP: client, DestIP: dest})
		}
	}
	for _, c := range h.dnsCache {
		add(c)
	}
	if h.pending != nil {
		for _, c := range h.pending.DNSCache {
			add(c)
		}
	}
	return out
}

// Sync makes portalName's @p<idx>_allowed nftables set hold pairs, and those
// from lookups that haven't been drained. Lookups wait for it, and then follow
// the rules it read.
func (h *Helper) Sync(portalName string, pairs []core.PortalAllowedPair) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loaded = time.Time{} // force fresh zone read so new portals/modes are visible
	z, err := h.loadZoneLocked()
	if err != nil {
		return err
	}
	p, ok := z.Portals[portalName]
	if !ok {
		return fmt.Errorf("unknown portal %q", portalName)
	}
	if h.Sets == nil {
		return nil
	}
	pairs = append(h.undrainedLocked(portalName, p), pairs...)
	if len(pairs) > render.PortalSetSize {
		log.Printf("portal %s has %d allowed pairs, more than its set can have: using the latest", portalName, len(pairs))
		pairs = pairs[:render.PortalSetSize]
	}
	return h.Sets.Sync(render.PortalAllowedSet(p.Index), pairs)
}

// Metrics returns a point-in-time snapshot of low-cardinality portal metrics.
func (h *Helper) Metrics() MetricsSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	snap := MetricsSnapshot{
		Tenant:  h.Tenant,
		Node:    h.node(),
		Portals: map[string]PortalMetrics{},
	}
	for name, m := range h.metrics {
		cp := PortalMetrics{
			Lookups:            map[string]uint64{},
			UnresolvedPackets:  map[string]uint64{},
			CardinalityDropped: m.CardinalityDropped,
			DNSDurationCounts:  slices.Clone(m.DNSDurationCounts),
			DNSDurationSum:     m.DNSDurationSum,
			DNSDurationTotal:   m.DNSDurationTotal,
		}
		for k, v := range m.Lookups {
			cp.Lookups[k] = v
		}
		for k, v := range m.UnresolvedPackets {
			cp.UnresolvedPackets[k] = v
		}
		snap.Portals[name] = cp
	}
	return snap
}

// Collect polls each portal's unresolved nftables set every 10 seconds until
// ctx ends.
func (h *Helper) Collect(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		h.collect()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *Helper) collect() {
	if h.Sets == nil {
		return
	}
	z, err := dns.ReadZone(h.File)
	if err != nil {
		log.Print(err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	nowRec := map[string]map[UnresolvedEntry]time.Time{}
	for portalName, p := range z.Portals {
		found, err := h.Sets.Unresolved(render.PortalUnresolvedSet(p.Index))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			log.Printf("reading unresolved connections of portal %s: %v", portalName, err)
			nowRec[portalName] = h.recorded[portalName]
			continue
		}
		nowRec[portalName] = map[UnresolvedEntry]time.Time{}
		verdict := conf.VerdictAudited
		action := "audited"
		if p.Mode == conf.Enforce {
			verdict = conf.VerdictDenied
			action = "dropped"
		}
		m := h.metricsLocked(portalName)
		for u, first := range found {
			if old, ok := h.recorded[portalName][u]; !ok || first.Sub(old) >= time.Minute {
				client := cmp.Or(z.ClientIdentity(u.ClientIP), u.ClientIP.String())
				m.UnresolvedPackets[action]++
				h.eventLogger().Info("portal_ip",
					"node", h.node(),
					"tenant", h.Tenant,
					"portal", portalName,
					"client", client,
					"dest_ip", u.DestIP.String(),
					"proto", u.Protocol,
					"port", u.Port,
					"verdict", verdict,
				)
				h.recordObservedLocked(obsKey{
					portal: portalName,
					client: client,
					kind:   "ip",
					target: u.DestIP.String(),
					proto:  u.Protocol,
					port:   int(u.Port),
				}, verdict, nil, first.UTC())
			}
			nowRec[portalName][u] = first
		}
	}
	h.recorded = nowRec
}
