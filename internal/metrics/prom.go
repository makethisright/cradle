package metrics

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

// PortalMetricSource provides low-cardinality portal metrics scraped from
// tenant egress helpers and rule counts from the portal store.
type PortalMetricSource interface {
	ScrapePortals(ctx context.Context) ([]PortalPromMetrics, error)
}

// PortalPromMetrics is the low-cardinality metric snapshot for one portal.
type PortalPromMetrics struct {
	Tenant             string
	Portal             string
	Node               string
	AllowRules         int
	DenyRules          int
	Lookups            map[string]uint64 // verdict -> count
	UnresolvedPackets  map[string]uint64 // action -> count
	CardinalityDropped uint64
	DNSDurationBuckets []float64
	DNSDurationCounts  []uint64
	DNSDurationSum     float64
	DNSDurationTotal   uint64
}

// PrometheusHandler returns an http.Handler serving Prometheus / VictoriaMetrics
// text-format metrics for boxes and portals (strictly low-cardinality labels).
func PrometheusHandler(boxes core.Boxes, portals PortalMetricSource, node string) http.Handler {
	node = cmp.Or(node, "local")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder

		if boxes != nil {
			if list, err := boxes.List(""); err == nil {
				writeBoxMetrics(&b, list, node)
			}
		}
		if portals != nil {
			if snaps, err := portals.ScrapePortals(r.Context()); err == nil {
				writePortalMetrics(&b, snaps)
			}
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
	})
}

func writeBoxMetrics(b *strings.Builder, list []api.Box, node string) {
	if len(list) == 0 {
		return
	}
	b.WriteString("# HELP cradle_box_up 1 when the box is running and responsive.\n# TYPE cradle_box_up gauge\n")
	for _, bx := range list {
		up := 0
		if bx.State.Phase == api.Running && !bx.Unresponsive {
			up = 1
		}
		fmt.Fprintf(b, "cradle_box_up{tenant=%q,box=%q,node=%q} %d\n",
			conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, up)
	}

	b.WriteString("# HELP cradle_box_load1 1-minute guest load average.\n# TYPE cradle_box_load1 gauge\n")
	for _, bx := range list {
		if bx.Metrics == nil {
			continue
		}
		fmt.Fprintf(b, "cradle_box_load1{tenant=%q,box=%q,node=%q} %g\n",
			conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, bx.Metrics.Load[0])
	}

	b.WriteString("# HELP cradle_box_memory_used_bytes Guest memory in use in bytes, excluding ballooned memory.\n# TYPE cradle_box_memory_used_bytes gauge\n")
	for _, bx := range list {
		if bx.Metrics == nil || bx.Metrics.MemTotal == 0 {
			continue
		}
		used := uint64(0)
		if bx.Metrics.MemTotal > bx.Metrics.MemAvailable {
			used = bx.Metrics.MemTotal - bx.Metrics.MemAvailable
		}
		if used > bx.Metrics.MemBalloon {
			used -= bx.Metrics.MemBalloon
		} else {
			used = 0
		}
		fmt.Fprintf(b, "cradle_box_memory_used_bytes{tenant=%q,box=%q,node=%q} %d\n",
			conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, used)
	}

	b.WriteString("# HELP cradle_box_memory_balloon_bytes Guest memory reclaimed by the virtio balloon in bytes.\n# TYPE cradle_box_memory_balloon_bytes gauge\n")
	for _, bx := range list {
		if bx.Metrics == nil || bx.Metrics.MemTotal == 0 {
			continue
		}
		fmt.Fprintf(b, "cradle_box_memory_balloon_bytes{tenant=%q,box=%q,node=%q} %d\n",
			conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, bx.Metrics.MemBalloon)
	}

	b.WriteString("# HELP cradle_box_memory_total_bytes Total guest memory in bytes.\n# TYPE cradle_box_memory_total_bytes gauge\n")
	for _, bx := range list {
		if bx.Metrics == nil || bx.Metrics.MemTotal == 0 {
			continue
		}
		fmt.Fprintf(b, "cradle_box_memory_total_bytes{tenant=%q,box=%q,node=%q} %d\n",
			conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, bx.Metrics.MemTotal)
	}

	b.WriteString("# HELP cradle_box_disk_used_bytes Box disk space used in bytes.\n# TYPE cradle_box_disk_used_bytes gauge\n")
	for _, bx := range list {
		if bx.Metrics == nil {
			continue
		}
		for _, disk := range slices.Sorted(maps.Keys(bx.Metrics.Disks)) {
			d := bx.Metrics.Disks[disk]
			used := uint64(0)
			if d.Size >= d.Free {
				used = d.Size - d.Free
			}
			fmt.Fprintf(b, "cradle_box_disk_used_bytes{tenant=%q,box=%q,node=%q,disk=%q} %d\n",
				conf.TenantOf(bx.Name), conf.NameOf(bx.Name), node, disk, used)
		}
	}
}

func writePortalMetrics(b *strings.Builder, snaps []PortalPromMetrics) {
	if len(snaps) == 0 {
		return
	}
	b.WriteString("# HELP cradle_portal_rules Active explicit allow/deny rules on a portal.\n# TYPE cradle_portal_rules gauge\n")
	for _, s := range snaps {
		fmt.Fprintf(b, "cradle_portal_rules{tenant=%q,portal=%q,action=\"allow\"} %d\n", s.Tenant, s.Portal, s.AllowRules)
		fmt.Fprintf(b, "cradle_portal_rules{tenant=%q,portal=%q,action=\"deny\"} %d\n", s.Tenant, s.Portal, s.DenyRules)
	}

	b.WriteString("# HELP cradle_portal_lookups_total DNS queries evaluated by a portal.\n# TYPE cradle_portal_lookups_total counter\n")
	for _, s := range snaps {
		for _, v := range []string{conf.VerdictAllowed, conf.VerdictAudited, conf.VerdictDenied} {
			fmt.Fprintf(b, "cradle_portal_lookups_total{tenant=%q,portal=%q,node=%q,verdict=%q} %d\n",
				s.Tenant, s.Portal, s.Node, v, s.Lookups[v])
		}
	}

	b.WriteString("# HELP cradle_portal_unresolved_packets_total Direct-to-IP packets bypassing DNS.\n# TYPE cradle_portal_unresolved_packets_total counter\n")
	for _, s := range snaps {
		for _, a := range []string{"audited", "dropped"} {
			fmt.Fprintf(b, "cradle_portal_unresolved_packets_total{tenant=%q,portal=%q,node=%q,action=%q} %d\n",
				s.Tenant, s.Portal, s.Node, a, s.UnresolvedPackets[a])
		}
	}

	b.WriteString("# HELP cradle_portal_cardinality_dropped_total Lookups dropped from observed rollups by per-client cardinality caps.\n# TYPE cradle_portal_cardinality_dropped_total counter\n")
	for _, s := range snaps {
		fmt.Fprintf(b, "cradle_portal_cardinality_dropped_total{tenant=%q,portal=%q,node=%q} %d\n",
			s.Tenant, s.Portal, s.Node, s.CardinalityDropped)
	}

	b.WriteString("# HELP cradle_portal_dns_duration_seconds End-to-end portal DNS lookup latency in seconds.\n# TYPE cradle_portal_dns_duration_seconds histogram\n")
	for _, s := range snaps {
		for i, bound := range s.DNSDurationBuckets {
			var count uint64
			if i < len(s.DNSDurationCounts) {
				count = s.DNSDurationCounts[i]
			}
			fmt.Fprintf(b, "cradle_portal_dns_duration_seconds_bucket{tenant=%q,portal=%q,node=%q,le=%q} %d\n",
				s.Tenant, s.Portal, s.Node, strconv.FormatFloat(bound, 'f', -1, 64), count)
		}
		fmt.Fprintf(b, "cradle_portal_dns_duration_seconds_bucket{tenant=%q,portal=%q,node=%q,le=\"+Inf\"} %d\n",
			s.Tenant, s.Portal, s.Node, s.DNSDurationTotal)
		fmt.Fprintf(b, "cradle_portal_dns_duration_seconds_sum{tenant=%q,portal=%q,node=%q} %g\n",
			s.Tenant, s.Portal, s.Node, s.DNSDurationSum)
		fmt.Fprintf(b, "cradle_portal_dns_duration_seconds_count{tenant=%q,portal=%q,node=%q} %d\n",
			s.Tenant, s.Portal, s.Node, s.DNSDurationTotal)
	}
}
