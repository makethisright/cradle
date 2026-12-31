package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/metrics"
)

type fakePortalMetrics struct {
	snaps []metrics.PortalPromMetrics
}

func (f fakePortalMetrics) ScrapePortals(context.Context) ([]metrics.PortalPromMetrics, error) {
	return f.snaps, nil
}

func TestPrometheusHandler(t *testing.T) {
	src := fakePortalMetrics{snaps: []metrics.PortalPromMetrics{{
		Tenant:             "default",
		Portal:             "web-egress",
		Node:               "local",
		AllowRules:         3,
		DenyRules:          1,
		Lookups:            map[string]uint64{conf.VerdictAllowed: 10, conf.VerdictAudited: 5, conf.VerdictDenied: 2},
		UnresolvedPackets:  map[string]uint64{"audited": 1, "dropped": 4},
		CardinalityDropped: 0,
		DNSDurationBuckets: []float64{0.01, 0.1},
		DNSDurationCounts:  []uint64{12, 17},
		DNSDurationSum:     0.42,
		DNSDurationTotal:   17,
	}}}
	h := metrics.PrometheusHandler(nil, src, "local")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`cradle_portal_rules{tenant="default",portal="web-egress",action="allow"} 3`,
		`cradle_portal_lookups_total{tenant="default",portal="web-egress",node="local",verdict="denied"} 2`,
		`cradle_portal_unresolved_packets_total{tenant="default",portal="web-egress",node="local",action="dropped"} 4`,
		`cradle_portal_dns_duration_seconds_count{tenant="default",portal="web-egress",node="local"} 17`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "domain=") || strings.Contains(body, "dest_ip=") {
		t.Errorf("metrics output contains high-cardinality labels:\n%s", body)
	}
}
