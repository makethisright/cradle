package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/metrics"
)

type fakeBoxes struct {
	core.Boxes
	list []api.Box
}

func (f fakeBoxes) List(string) ([]api.Box, error) { return f.list, nil }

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

func TestPrometheusBoxMemoryMetrics(t *testing.T) {
	tests := []struct {
		name        string
		metrics     api.Metrics
		wantUsed    string
		wantBalloon string
		wantTotal   string
	}{
		{
			name:        "without balloon",
			metrics:     api.Metrics{MemTotal: 4000, MemAvailable: 1000},
			wantUsed:    `cradle_box_memory_used_bytes{tenant="default",box="web",node="local"} 3000`,
			wantBalloon: `cradle_box_memory_balloon_bytes{tenant="default",box="web",node="local"} 0`,
			wantTotal:   `cradle_box_memory_total_bytes{tenant="default",box="web",node="local"} 4000`,
		},
		{
			name:        "excludes balloon from used",
			metrics:     api.Metrics{MemTotal: 16000, MemAvailable: 2000, MemBalloon: 12000},
			wantUsed:    `cradle_box_memory_used_bytes{tenant="default",box="web",node="local"} 2000`,
			wantBalloon: `cradle_box_memory_balloon_bytes{tenant="default",box="web",node="local"} 12000`,
			wantTotal:   `cradle_box_memory_total_bytes{tenant="default",box="web",node="local"} 16000`,
		},
		{
			name:        "clamps used at zero when available plus balloon exceeds total",
			metrics:     api.Metrics{MemTotal: 4000, MemAvailable: 2500, MemBalloon: 2000},
			wantUsed:    `cradle_box_memory_used_bytes{tenant="default",box="web",node="local"} 0`,
			wantBalloon: `cradle_box_memory_balloon_bytes{tenant="default",box="web",node="local"} 2000`,
			wantTotal:   `cradle_box_memory_total_bytes{tenant="default",box="web",node="local"} 4000`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.metrics
			boxes := fakeBoxes{list: []api.Box{{
				Name:    "web.default",
				State:   api.State{Phase: api.Running},
				Metrics: &m,
			}}}
			h := metrics.PrometheusHandler(boxes, nil, "local")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := rec.Body.String()
			for _, want := range []string{tt.wantUsed, tt.wantBalloon, tt.wantTotal} {
				if !strings.Contains(body, want) {
					t.Errorf("metrics output missing %q:\n%s", want, body)
				}
			}
		})
	}
}
