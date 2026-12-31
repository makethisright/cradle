package portal_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/portal"
)

func openTestStore(t *testing.T) *portal.Store {
	t.Helper()
	st, err := portal.OpenStore(filepath.Join(t.TempDir(), "portals.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestStoreDecideAndAuditLog(t *testing.T) {
	st := openTestStore(t)
	actor := core.AuditActor{Actor: "oidc:alice@example.com", Source: "panel", Reason: "initial setup"}

	if err := st.Decide(core.PortalDecision{
		Portal: "web",
		Changes: []core.PortalRuleChange{
			{Pattern: "*.GitHub.com.", Action: conf.ActionAllow},
			{Pattern: "ads.github.com", Action: conf.ActionDeny, Reason: "block telemetry"},
		},
		Actor: actor,
	}); err != nil {
		t.Fatal(err)
	}

	rules, err := st.Rules("web")
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 {
		t.Fatalf("got %d rules, want 2: %+v", len(rules), rules)
	}
	if rules[0].Pattern != "*.github.com" || rules[0].Action != conf.ActionAllow || rules[0].Reason != "initial setup" {
		t.Errorf("rule[0] = %+v", rules[0])
	}
	if rules[1].Pattern != "ads.github.com" || rules[1].Action != conf.ActionDeny || rules[1].Reason != "block telemetry" {
		t.Errorf("rule[1] = %+v", rules[1])
	}

	// Clear one rule and check immutable audit trail.
	if err := st.Decide(core.PortalDecision{
		Portal:  "web",
		Changes: []core.PortalRuleChange{{Pattern: "ads.github.com", Action: conf.ActionClear}},
		Actor:   core.AuditActor{Actor: "host", Source: "cli", Reason: "no longer needed"},
	}); err != nil {
		t.Fatal(err)
	}

	rules, _ = st.Rules("web")
	if len(rules) != 1 || rules[0].Pattern != "*.github.com" {
		t.Fatalf("after clear: %+v", rules)
	}

	audit, err := st.AuditLog("web", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 3 {
		t.Fatalf("got %d audit entries, want 3: %+v", len(audit), audit)
	}
	if audit[0].EventType != "rule_cleared" || audit[0].OldValue != conf.ActionDeny || audit[0].NewValue != "" {
		t.Errorf("latest audit = %+v", audit[0])
	}
}

func TestStoreObserveAllowObservedAndDNSCache(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().UTC().Unix()

	if err := st.Ingest(portal.DrainBatch{
		Observed: []portal.ObservedDelta{
			{Portal: "web", Client: "box:a", Kind: "domain", Target: "api.github.com", FirstSeen: now - 60, LastSeen: now - 10, AuditedCount: 3, LastVerdict: conf.VerdictAudited, LastIPs: []string{"140.82.121.4"}},
			{Portal: "web", Client: "box:b", Kind: "domain", Target: "api.github.com", FirstSeen: now - 30, LastSeen: now, AuditedCount: 2, LastVerdict: conf.VerdictAudited, LastIPs: []string{"140.82.121.4"}},
			{Portal: "web", Client: "box:a", Kind: "domain", Target: "bad.example.com", FirstSeen: now - 20, LastSeen: now - 5, AuditedCount: 1, LastVerdict: conf.VerdictAudited, LastIPs: []string{"198.51.100.2"}},
			{Portal: "web", Client: "box:a", Kind: "ip", Target: "203.0.113.7", Proto: "tcp", Port: 443, FirstSeen: now - 15, LastSeen: now - 2, AuditedCount: 4, LastVerdict: conf.VerdictAudited},
		},
		DNSCache: []portal.DNSCacheDelta{
			{Portal: "web", ClientIP: "10.44.0.3", Domain: "api.github.com", IP: "140.82.121.4", ExpiresAt: now + 3600},
			{Portal: "web", ClientIP: "10.44.0.3", Domain: "bad.example.com", IP: "198.51.100.2", ExpiresAt: now + 3600},
			{Portal: "web", ClientIP: "10.44.0.3", Domain: "expired.test", IP: "203.0.113.9", ExpiresAt: now - 10},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Explicitly deny bad.example.com before bulk allow.
	if err := st.Decide(core.PortalDecision{
		Portal:  "web",
		Changes: []core.PortalRuleChange{{Pattern: "bad.example.com", Action: conf.ActionDeny}},
		Actor:   core.AuditActor{Actor: "alice", Source: "panel"},
	}); err != nil {
		t.Fatal(err)
	}

	page, err := st.Observe(core.PortalQuery{Portal: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Undecided != 1 || page.Denied != 1 || page.DirectIPs != 1 || page.Total != 3 {
		t.Fatalf("page counts = %+v", page)
	}

	// AllowObserved must promote only api.github.com, leaving bad.example.com denied.
	allowed, err := st.AllowObserved(core.AllowObservedRequest{
		Portal: "web",
		Actor:  core.AuditActor{Actor: "alice", Source: "panel:bulk-allow", Reason: "baseline"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(allowed, []string{"api.github.com"}) {
		t.Fatalf("allowed = %v, want [api.github.com]", allowed)
	}

	// ActiveAllowedIPs must return only api.github.com's unexpired IP.
	pairs, err := st.ActiveAllowedIPs("web", portal.DefaultNode)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 || pairs[0].ClientIP.String() != "10.44.0.3" || pairs[0].DestIP.String() != "140.82.121.4" {
		t.Fatalf("ActiveAllowedIPs = %+v", pairs)
	}

	// Revoking api.github.com immediately drops it from ActiveAllowedIPs.
	if err := st.Decide(core.PortalDecision{
		Portal:  "web",
		Changes: []core.PortalRuleChange{{Pattern: "api.github.com", Action: conf.ActionDeny}},
		Actor:   core.AuditActor{Actor: "alice", Source: "panel"},
	}); err != nil {
		t.Fatal(err)
	}
	pairs, _ = st.ActiveAllowedIPs("web", portal.DefaultNode)
	if len(pairs) != 0 {
		t.Fatalf("after revoke ActiveAllowedIPs = %+v, want empty", pairs)
	}

	// DeletePortal removes rules/observed/dns_cache but preserves audit_log.
	if err := st.DeletePortal("web", core.AuditActor{Actor: "host", Source: "core"}); err != nil {
		t.Fatal(err)
	}
	rules, _ := st.Rules("web")
	audit, _ := st.AuditLog("web", 20, 0)
	if len(rules) != 0 {
		t.Errorf("rules after delete = %+v", rules)
	}
	if len(audit) == 0 || audit[0].EventType != "portal_removed" {
		t.Errorf("audit after delete = %+v", audit)
	}
}

// A box chooses the names it looks up, so they must not become rules for more
// than themselves.
func TestAllowObservedNames(t *testing.T) {
	observe := func(t *testing.T) *portal.Store {
		st := openTestStore(t)
		now := time.Now().Unix()
		var batch portal.DrainBatch
		for _, name := range []string{"*.github.io", "localhost", "a.example.com", "b.example.com"} {
			batch.Observed = append(batch.Observed, portal.ObservedDelta{
				Portal: "web", Client: "box:a", Kind: "domain", Target: name,
				FirstSeen: now, LastSeen: now, AuditedCount: 1, LastVerdict: conf.VerdictAudited,
			})
		}
		if err := st.Ingest(batch); err != nil {
			t.Fatal(err)
		}
		return st
	}
	for _, tc := range []struct {
		name    string
		domains []string
		want    []string
		fails   bool
	}{
		{name: "all", want: []string{"a.example.com", "b.example.com"}},
		{name: "some", domains: []string{"A.example.com."}, want: []string{"a.example.com"}},
		{name: "not observed", domains: []string{"c.example.com"}},
		{name: "invalid", domains: []string{"localhost"}, fails: true},
		{name: "wildcard", domains: []string{"a.example.com", "*.github.io"}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := observe(t)
			if _, err := st.AllowObserved(core.AllowObservedRequest{Portal: "web", Domains: tc.domains}); (err != nil) != tc.fails {
				t.Errorf("error %v", err)
			}
			rules, err := st.Rules("web")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range rules {
				got = append(got, r.Pattern)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rules for %v, want %v", got, tc.want)
			}
			page, err := st.Observe(core.PortalQuery{Portal: "web"})
			if err != nil || page.Total != 2 {
				t.Errorf("shows %+v, %v", page.Items, err)
			}
		})
	}
}
