package egress

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/render"
)

type fakeSets struct {
	allowed    map[string][]core.PortalAllowedPair
	synced     map[string][]core.PortalAllowedPair
	unresolved map[string]map[UnresolvedEntry]time.Time
	fail       error
}

func (f *fakeSets) Allow(setName string, pairs []core.PortalAllowedPair) error {
	if f.fail != nil {
		return f.fail
	}
	if f.allowed == nil {
		f.allowed = map[string][]core.PortalAllowedPair{}
	}
	f.allowed[setName] = append(f.allowed[setName], pairs...)
	return nil
}

func (f *fakeSets) Sync(setName string, pairs []core.PortalAllowedPair) error {
	if f.fail != nil {
		return f.fail
	}
	if f.synced == nil {
		f.synced = map[string][]core.PortalAllowedPair{}
	}
	f.synced[setName] = append([]core.PortalAllowedPair(nil), pairs...)
	return nil
}

func (f *fakeSets) Unresolved(setName string) (map[UnresolvedEntry]time.Time, error) {
	return f.unresolved[setName], nil
}

func newTestHelper(t *testing.T, mode string) (*Helper, *fakeSets, *bytes.Buffer) {
	t.Helper()
	web := netip.MustParseAddr("10.44.1.3")
	data, err := json.Marshal(dns.Zone{
		Clients: []dns.Client{{
			From:       netip.MustParsePrefix("10.44.1.0/24"),
			Portal:     "web-egress",
			Identities: map[netip.Addr]string{web: "box:web"},
		}},
		Portals: map[string]dns.Portal{
			"web-egress": {Index: 0, Mode: mode, Exit: "direct"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	zoneFile := filepath.Join(t.TempDir(), "default.json")
	if err := os.WriteFile(zoneFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sets := &fakeSets{unresolved: map[string]map[UnresolvedEntry]time.Time{}}
	var events bytes.Buffer
	h := &Helper{File: zoneFile, Tenant: "default", Node: "local", Sets: sets, Events: &events}
	return h, sets, &events
}

func TestHandleDrainSyncAndMetrics(t *testing.T) {
	h, sets, events := newTestHelper(t, conf.Audit)
	web := netip.MustParseAddr("10.44.1.3")

	send := func(l dns.Lookup) error {
		b, _ := json.Marshal(l)
		return h.Handle(string(b))
	}

	// Audited lookup: public IP goes into p0_audited, private IP ignored.
	if err := send(dns.Lookup{
		Portal:     "web-egress",
		From:       web,
		Name:       "api.github.com",
		Type:       "A",
		Addresses:  []netip.Addr{netip.MustParseAddr("140.82.121.4"), netip.MustParseAddr("10.0.0.1")},
		Verdict:    conf.VerdictAudited,
		DurationMs: 12.5,
	}); err != nil {
		t.Fatal(err)
	}
	if got := sets.allowed[render.PortalAuditedSet(0)]; len(got) != 1 || got[0].DestIP.String() != "140.82.121.4" {
		t.Fatalf("audited set = %+v", got)
	}

	// Explicitly allowed lookup goes into p0_allowed.
	if err := send(dns.Lookup{
		Portal:      "web-egress",
		From:        web,
		Name:        "ok.example.com",
		Type:        "A",
		Addresses:   []netip.Addr{netip.MustParseAddr("93.184.216.34")},
		Verdict:     conf.VerdictAllowed,
		MatchedRule: "ok.example.com",
		DurationMs:  5.0,
	}); err != nil {
		t.Fatal(err)
	}
	if got := sets.allowed[render.PortalAllowedSet(0)]; len(got) != 1 || got[0].DestIP.String() != "93.184.216.34" {
		t.Fatalf("allowed set = %+v", got)
	}

	// Denied lookup does not add to sets, still records observation, metrics, and event log.
	if err := send(dns.Lookup{
		Portal:      "web-egress",
		From:        web,
		Name:        "bad.example.com",
		Type:        "A",
		Verdict:     conf.VerdictDenied,
		MatchedRule: "bad.example.com",
		DurationMs:  0.4,
	}); err != nil {
		t.Fatal(err)
	}

	// Structured JSON event logs emitted.
	if !strings.Contains(events.String(), `"msg":"portal_dns"`) || !strings.Contains(events.String(), `"bad.example.com"`) {
		t.Errorf("events log missing expected JSON lines: %s", events.String())
	}

	// Drain returns all 3 observed domains and 2 dns_cache entries.
	batch := h.Drain()
	if len(batch.Observed) != 3 {
		t.Fatalf("drained observed = %d, want 3: %+v", len(batch.Observed), batch.Observed)
	}
	if len(batch.DNSCache) != 2 {
		t.Fatalf("drained dns_cache = %d, want 2: %+v", len(batch.DNSCache), batch.DNSCache)
	}
	// Second drain is empty.
	if again := h.Drain(); len(again.Observed) != 0 || len(again.DNSCache) != 0 {
		t.Fatalf("second drain not empty: %+v", again)
	}

	// Sync replaces p0_allowed.
	wantPairs := []core.PortalAllowedPair{{ClientIP: web, DestIP: netip.MustParseAddr("140.82.121.4")}}
	if err := h.Sync("web-egress", wantPairs); err != nil {
		t.Fatal(err)
	}
	if got := sets.synced[render.PortalAllowedSet(0)]; len(got) != 1 || got[0] != wantPairs[0] {
		t.Fatalf("synced = %+v", got)
	}

	// Low-cardinality metrics snapshot.
	snap := h.Metrics()
	pm := snap.Portals["web-egress"]
	if pm.Lookups[conf.VerdictAudited] != 1 || pm.Lookups[conf.VerdictAllowed] != 1 || pm.Lookups[conf.VerdictDenied] != 1 {
		t.Fatalf("metrics lookups = %+v", pm.Lookups)
	}
	if pm.DNSDurationTotal != 3 {
		t.Fatalf("metrics duration total = %d, want 3", pm.DNSDurationTotal)
	}

	// Unresolved direct-IP collection.
	sets.unresolved[render.PortalUnresolvedSet(0)] = map[UnresolvedEntry]time.Time{
		{ClientIP: web, DestIP: netip.MustParseAddr("203.0.113.7"), Protocol: "tcp", Port: 443}: time.Now().Add(-5 * time.Second),
	}
	h.collect()
	ipBatch := h.Drain()
	if len(ipBatch.Observed) != 1 || ipBatch.Observed[0].Kind != "ip" || ipBatch.Observed[0].Port != 443 {
		t.Fatalf("ip batch = %+v", ipBatch.Observed)
	}
	if h.Metrics().Portals["web-egress"].UnresolvedPackets["audited"] != 1 {
		t.Errorf("unresolved metric = %+v", h.Metrics().Portals["web-egress"].UnresolvedPackets)
	}

	// Helper netlink failure surfaces error.
	sets.fail = errors.New("netlink down")
	if err := send(dns.Lookup{
		Portal:    "web-egress",
		From:      web,
		Name:      "fail.example.com",
		Type:      "A",
		Addresses: []netip.Addr{netip.MustParseAddr("1.2.3.4")},
		Verdict:   conf.VerdictAllowed,
	}); err == nil {
		t.Errorf("expected netlink error")
	}
}
