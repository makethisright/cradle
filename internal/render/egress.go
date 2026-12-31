package render

import (
	"fmt"
	"time"

	"github.com/makethisright/cradle/internal/conf"
)

// The sets in a router's table for a portal (see docs/specs/portals.md), and
// how long their entries last. The resolver's helper adds to the allowed and
// audited sets and reads the unresolved set.
const (
	Resolved      = "resolved"
	ResolvedFor   = 24 * time.Hour // since the last lookup or packet
	Unresolved    = "unresolved"
	UnresolvedFor = time.Hour // since the first packet

	// PortalSetSize is how many pairs a portal's allowed or audited set can have.
	PortalSetSize = 65536
)

// PortalChain is the nftables chain name for portal index idx in table inet router.
func PortalChain(idx int) string { return fmt.Sprintf("portal-%d", idx) }

// PortalAllowedSet is the nftables set of (saddr . daddr) pairs resolved from
// allow rules on portal index idx.
func PortalAllowedSet(idx int) string { return fmt.Sprintf("p%d_allowed", idx) }

// PortalAuditedSet is the nftables set of (saddr . daddr) pairs resolved via
// audit fallback on portal index idx.
func PortalAuditedSet(idx int) string { return fmt.Sprintf("p%d_audited", idx) }

// PortalUnresolvedSet is the nftables set of (saddr . daddr . proto . dport)
// direct-to-IP attempts on portal index idx.
func PortalUnresolvedSet(idx int) string { return fmt.Sprintf("p%d_unresolved", idx) }

// portalSets returns the nftables set definitions for portal p.
func portalSets(p *conf.Portal) string {
	allowed := PortalAllowedSet(p.Index)
	unresolved := PortalUnresolvedSet(p.Index)
	var audited string
	if p.Mode == conf.Audit {
		audited = fmt.Sprintf(`	set %[1]s {
		type ipv4_addr . ipv4_addr
		flags dynamic,timeout
		timeout %[2]ds
		size %[3]d
	}
`, PortalAuditedSet(p.Index), int(ResolvedFor.Seconds()), PortalSetSize)
	}
	return fmt.Sprintf(`	set %[1]s {
		type ipv4_addr . ipv4_addr
		flags dynamic,timeout
		timeout %[2]ds
		size %[6]d
	}
%[3]s	set %[4]s {
		type ipv4_addr . ipv4_addr . inet_proto . inet_service
		flags dynamic,timeout
		timeout %[5]ds
		size 1024
	}
`, allowed, int(ResolvedFor.Seconds()), audited, unresolved, int(UnresolvedFor.Seconds()), PortalSetSize)
}

// portalChain returns the nftables chain for portal p. exitTable is the routing
// table/mark of p's exit service, or "" if p has no exit configured yet.
func portalChain(p *conf.Portal, exitTable string) string {
	chain := PortalChain(p.Index)
	allowed := PortalAllowedSet(p.Index)
	unresolved := PortalUnresolvedSet(p.Index)
	if exitTable == "" {
		return fmt.Sprintf(`	chain %[1]s {
		meta l4proto { tcp, udp } add @%[2]s { ip saddr . ip daddr . meta l4proto . th dport }
		meta l4proto != { tcp, udp } add @%[2]s { ip saddr . ip daddr . meta l4proto . 0 }
		drop
	}
`, chain, unresolved)
	}
	mark := fmt.Sprintf("ct mark set %[1]s meta mark set %[1]s accept", exitTable)
	if p.Mode == conf.Audit {
		audited := PortalAuditedSet(p.Index)
		return fmt.Sprintf(`	chain %[1]s {
		ip saddr . ip daddr @%[2]s update @%[2]s { ip saddr . ip daddr } %[5]s
		ip saddr . ip daddr @%[3]s update @%[3]s { ip saddr . ip daddr } %[5]s
		meta l4proto { tcp, udp } add @%[4]s { ip saddr . ip daddr . meta l4proto . th dport }
		meta l4proto != { tcp, udp } add @%[4]s { ip saddr . ip daddr . meta l4proto . 0 }
		%[5]s
	}
`, chain, allowed, audited, unresolved, mark)
	}
	return fmt.Sprintf(`	chain %[1]s {
		ip saddr . ip daddr @%[2]s update @%[2]s { ip saddr . ip daddr } %[4]s
		meta l4proto { tcp, udp } add @%[3]s { ip saddr . ip daddr . meta l4proto . th dport }
		meta l4proto != { tcp, udp } add @%[3]s { ip saddr . ip daddr . meta l4proto . 0 }
		drop
	}
`, chain, allowed, unresolved, mark)
}
