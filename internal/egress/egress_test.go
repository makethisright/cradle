package egress

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
			Portal:     "web-egress.default",
			Identities: map[netip.Addr]string{web: "box:web.default"},
		}},
		Portals: map[string]dns.Portal{
			"web-egress.default": {Index: 0, Mode: mode, Exit: "direct.default", Allow: []string{"ok.example.com"}},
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
		Portal:     "web-egress.default",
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
		Portal:      "web-egress.default",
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
		Portal:      "web-egress.default",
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
	batch := h.Drain("")
	if len(batch.Observed) != 3 {
		t.Fatalf("drained observed = %d, want 3: %+v", len(batch.Observed), batch.Observed)
	}
	if len(batch.DNSCache) != 2 {
		t.Fatalf("drained dns_cache = %d, want 2: %+v", len(batch.DNSCache), batch.DNSCache)
	}
	// Second drain is empty.
	if again := h.Drain(batch.ID); len(again.Observed) != 0 || len(again.DNSCache) != 0 {
		t.Fatalf("second drain not empty: %+v", again)
	}

	// Sync fills p0_allowed.
	wantPairs := []core.PortalAllowedPair{{ClientIP: web, DestIP: netip.MustParseAddr("140.82.121.4")}}
	if err := h.Sync("web-egress.default", wantPairs); err != nil {
		t.Fatal(err)
	}
	if got := sets.synced[render.PortalAllowedSet(0)]; len(got) != 1 || got[0] != wantPairs[0] {
		t.Fatalf("synced = %+v", got)
	}

	// Low-cardinality metrics snapshot.
	snap := h.Metrics()
	pm := snap.Portals["web-egress.default"]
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
	ipBatch := h.Drain("")
	if len(ipBatch.Observed) != 1 || ipBatch.Observed[0].Kind != "ip" || ipBatch.Observed[0].Port != 443 {
		t.Fatalf("ip batch = %+v", ipBatch.Observed)
	}
	if h.Metrics().Portals["web-egress.default"].UnresolvedPackets["audited"] != 1 {
		t.Errorf("unresolved metric = %+v", h.Metrics().Portals["web-egress.default"].UnresolvedPackets)
	}

	// Helper netlink failure surfaces error.
	sets.fail = errors.New("netlink down")
	if err := send(dns.Lookup{
		Portal:    "web-egress.default",
		From:      web,
		Name:      "ok.example.com",
		Type:      "A",
		Addresses: []netip.Addr{netip.MustParseAddr("1.2.3.4")},
		Verdict:   conf.VerdictAllowed,
	}); err == nil {
		t.Errorf("expected netlink error")
	}
}

// A batch comes again until it is acknowledged, so that a lost answer or a
// failed write loses nothing.
func TestDrainUntilAcknowledged(t *testing.T) {
	h, _, _ := newTestHelper(t, conf.Audit)
	report(t, h, "a.example.com", conf.VerdictAudited, "93.184.216.1")
	first := h.Drain("")
	report(t, h, "b.example.com", conf.VerdictAudited, "93.184.216.2")
	if again := h.Drain("another"); !reflect.DeepEqual(again, first) {
		t.Errorf("not acknowledged: got %+v, want %+v", again, first)
	}
	second := h.Drain(first.ID)
	if len(second.DNSCache) != 1 || second.DNSCache[0].Domain != "b.example.com" || second.Instance != first.Instance {
		t.Errorf("after the acknowledgement: %+v", second)
	}
	if last := h.Drain(second.ID); last.ID != "" || last.Instance != first.Instance {
		t.Errorf("with nothing left: %+v", last)
	}
}

// The resolver can still have the rules from before a change.
func TestOutdatedVerdict(t *testing.T) {
	h, sets, _ := newTestHelper(t, conf.Enforce)
	l := dns.Lookup{
		Portal: "web-egress.default", From: testBox, Name: "revoked.example.com", Type: "A",
		Verdict: conf.VerdictAllowed, Addresses: []netip.Addr{netip.MustParseAddr("93.184.216.1")},
	}
	data, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Handle(string(data)); err == nil {
		t.Error("no error for a domain that isn't allowed anymore")
	}
	if len(sets.allowed) != 0 {
		t.Errorf("allowed %+v", sets.allowed)
	}
	if b := h.Drain(""); len(b.DNSCache) != 0 || len(b.Observed) != 1 || b.Observed[0].DeniedCount != 1 {
		t.Errorf("recorded %+v", b)
	}
}

// Sync must not remove what the daemon can't know of yet.
func TestSyncKeepsUndrained(t *testing.T) {
	h, sets, _ := newTestHelper(t, conf.Enforce)
	report(t, h, "ok.example.com", conf.VerdictAllowed, "93.184.216.1")
	h.Drain("") // on its way to the daemon
	report(t, h, "ok.example.com", conf.VerdictAllowed, "93.184.216.2")
	if err := h.Sync("web-egress.default", nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range sets.synced[render.PortalAllowedSet(0)] {
		got = append(got, p.DestIP.String())
	}
	slices.Sort(got)
	if want := []string{"93.184.216.1", "93.184.216.2"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestControlClosesConnections(t *testing.T) {
	h, _, _ := newTestHelper(t, conf.Audit)
	sock := filepath.Join(t.TempDir(), "ctrl.sock")
	if _, err := Drain(t.Context(), sock, ""); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("without a helper: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- ServeControl(t.Context(), sock, h) }()
	open := func() int {
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(fds)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := Drain(t.Context(), sock, ""); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	before := open()
	for range 50 {
		if _, err := Drain(t.Context(), sock, ""); err != nil {
			t.Fatal(err)
		}
	}
	for open() > before+5 { // the server closes its end a bit later
		if time.Now().After(deadline) {
			t.Fatalf("%d open files after 50 calls, %d before", open(), before)
		}
		time.Sleep(time.Millisecond)
	}
}

var testBox = netip.MustParseAddr("10.44.1.3")

func report(t *testing.T, h *Helper, name, verdict, addr string) {
	t.Helper()
	data, err := json.Marshal(dns.Lookup{
		Portal: "web-egress.default", From: testBox, Name: name, Type: "A",
		Verdict: verdict, Addresses: []netip.Addr{netip.MustParseAddr(addr)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Handle(string(data)); err != nil {
		t.Fatal(err)
	}
}
