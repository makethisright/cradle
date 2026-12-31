package portal_test

import (
	"context"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/portal"
)

type stubObjects struct {
	core.Objects
	state *core.State
}

func (s *stubObjects) Load() (*core.State, error) { return s.state, nil }
func (s *stubObjects) Observe(core.Observer)      {}

func TestPluginDrainStampsNode(t *testing.T) {
	st := openTestStore(t)
	portalName := conf.FullName("web", conf.DefaultTenant)
	now := time.Now().UTC().Unix()

	objs := &stubObjects{
		state: &core.State{
			Config: &conf.Config{
				Portals: map[string]*conf.Portal{
					portalName: {Name: portalName, Mode: conf.Audit},
				},
			},
		},
	}

	p := portal.New(portal.Options{
		Store:   st,
		Objects: objs,
		Node:    "node-a",
		Drain: func(context.Context, string, string) (portal.DrainBatch, error) {
			return portal.DrainBatch{
				ID:       "1",
				Instance: "inst-1",
				Observed: []portal.ObservedDelta{{
					Portal:       portalName,
					Client:       "box:" + conf.FullName("app", conf.DefaultTenant),
					Kind:         "domain",
					Target:       "api.github.com",
					FirstSeen:    now,
					LastSeen:     now,
					AuditedCount: 1,
					LastVerdict:  conf.VerdictAudited,
					LastIPs:      []string{"140.82.121.4"},
				}},
				DNSCache: []portal.DNSCacheDelta{{
					Portal:    portalName,
					ClientIP:  "10.44.0.3",
					Domain:    "api.github.com",
					IP:        "140.82.121.4",
					ExpiresAt: now + 3600,
				}},
			}, nil
		},
	})

	if err := st.Decide(core.PortalDecision{
		Portal:  portalName,
		Changes: []core.PortalRuleChange{{Pattern: "api.github.com", Action: conf.ActionAllow}},
		Actor:   core.AuditActor{Actor: "host", Source: "cli"},
	}); err != nil {
		t.Fatal(err)
	}

	page, err := p.Observe(context.Background(), core.PortalQuery{Portal: portalName})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Node != "node-a" {
		t.Fatalf("Observe items = %+v, want 1 item with Node=node-a", page.Items)
	}

	pairs, err := st.ActiveAllowedIPs(portalName, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 || pairs[0].ClientIP.String() != "10.44.0.3" || pairs[0].DestIP.String() != "140.82.121.4" {
		t.Fatalf("ActiveAllowedIPs(node-a) = %+v", pairs)
	}
	if localPairs, err := st.ActiveAllowedIPs(portalName, portal.DefaultNode); err != nil || len(localPairs) != 0 {
		t.Fatalf("ActiveAllowedIPs(local) = %+v, %v, want empty", localPairs, err)
	}
}
