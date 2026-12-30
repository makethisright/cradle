package core

import (
	"context"
	"net/netip"
	"time"
)

// AuditActor identifies who made a portal decision, through which surface, and
// why.
type AuditActor struct {
	Actor  string         `json:"actor"`            // e.g. "oidc:alice@example.com", "host", "model:..."
	Source string         `json:"source"`           // "panel", "panel:bulk-allow", "cli", "model", "mcp"
	Reason string         `json:"reason,omitempty"` // human/model/agent explanation
	Meta   map[string]any `json:"meta,omitempty"`   // optional structured context
}

// PortalRule is an explicit allow or deny rule on a portal, with its latest
// decision context.
type PortalRule struct {
	Portal     string         `json:"portal"`
	Pattern    string         `json:"pattern"`
	Action     string         `json:"action"` // conf.ActionAllow or conf.ActionDeny
	Reason     string         `json:"reason,omitempty"`
	DecidedBy  string         `json:"decidedBy"`
	DecidedVia string         `json:"decidedVia"`
	CreatedAt  time.Time      `json:"createdAt"`
	UpdatedAt  time.Time      `json:"updatedAt"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// PortalAuditEntry is one immutable record in a portal's audit log.
type PortalAuditEntry struct {
	ID         int64          `json:"id"`
	OccurredAt time.Time      `json:"occurredAt"`
	Portal     string         `json:"portal"`
	EventType  string         `json:"eventType"` // rule_set, rule_cleared, bulk_allow, mode_changed, portal_removed
	Pattern    string         `json:"pattern,omitempty"`
	OldValue   string         `json:"oldValue,omitempty"`
	NewValue   string         `json:"newValue,omitempty"`
	Actor      string         `json:"actor"`
	Source     string         `json:"source"`
	Reason     string         `json:"reason,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// PortalObservation is an aggregated domain or direct-IP observation for a
// portal, joined with its current effective rule status.
type PortalObservation struct {
	Portal       string    `json:"portal"`
	Node         string    `json:"node"`
	Clients      []string  `json:"clients"` // boxes or services that sent this traffic
	Kind         string    `json:"kind"`    // "domain" or "ip"
	Target       string    `json:"target"`  // domain name or IPv4 string
	Proto        string    `json:"proto,omitempty"`
	Port         int       `json:"port,omitempty"`
	FirstSeen    time.Time `json:"firstSeen"`
	LastSeen     time.Time `json:"lastSeen"`
	AllowedCount int64     `json:"allowedCount"`
	AuditedCount int64     `json:"auditedCount"`
	DeniedCount  int64     `json:"deniedCount"`
	LastVerdict  string    `json:"lastVerdict"`
	LastIPs      []string  `json:"lastIPs,omitempty"`
	// Status is the current effective policy for Target: "allowed", "denied", or "undecided".
	Status      string `json:"status"`
	MatchedRule string `json:"matchedRule,omitempty"`
}

// PortalQuery filters and paginates PortalObservation results.
type PortalQuery struct {
	Portal string
	Kind   string // "", "domain", or "ip"
	Status string // "", "undecided", "allowed", "denied"
	Search string
	Client string
	Sort   string // "last_seen" (default), "hits", "target"
	Limit  int
	Offset int
}

// PortalObservationPage is a paginated response from Portals.Observe.
type PortalObservationPage struct {
	Items     []PortalObservation `json:"items"`
	Total     int                 `json:"total"`
	Undecided int                 `json:"undecided"`
	Allowed   int                 `json:"allowed"`
	Denied    int                 `json:"denied"`
	DirectIPs int                 `json:"directIPs"`
}

// PortalRuleChange is one pattern mutation inside a PortalDecision.
type PortalRuleChange struct {
	Pattern string `json:"pattern"`
	Action  string `json:"action"` // conf.ActionAllow, conf.ActionDeny, or conf.ActionClear
	Reason  string `json:"reason,omitempty"`
}

// PortalDecision applies one or more rule changes to a portal atomically.
type PortalDecision struct {
	Portal  string             `json:"portal"`
	Changes []PortalRuleChange `json:"changes"`
	Actor   AuditActor         `json:"actor"`
}

// AllowObservedRequest promotes undecided observed domains on Portal to allow.
type AllowObservedRequest struct {
	Portal  string     `json:"portal"`
	Domains []string   `json:"domains,omitempty"` // empty: all currently undecided observed domains
	Enforce bool       `json:"enforce,omitempty"` // also switch Mode=enforce
	Actor   AuditActor `json:"actor"`
}

// AllowObservedResult reports what AllowObserved changed.
type AllowObservedResult struct {
	Allowed []string `json:"allowed"`
	Mode    string   `json:"mode"`
}

// PortalSummary holds rule and undecided observation counts for a portal node
// in the admin panel graph.
type PortalSummary struct {
	Allowed   int `json:"allowed"`
	Denied    int `json:"denied"`
	Undecided int `json:"undecided"`
	DirectIPs int `json:"directIPs"`
}

// PortalAllowedPair is one (client_ip, dest_ip) pair allowed on a portal.
type PortalAllowedPair struct {
	ClientIP netip.Addr `json:"clientIP"`
	DestIP   netip.Addr `json:"destIP"`
}

// Portals is the storage-agnostic policy and telemetry API for portals, shared
// by the admin panel, CLI, future decision models, and future MCP requests.
type Portals interface {
	Observe(ctx context.Context, q PortalQuery) (PortalObservationPage, error)
	Rules(ctx context.Context, portal string) ([]PortalRule, error)
	AuditLog(ctx context.Context, portal string, limit int, beforeID int64) ([]PortalAuditEntry, error)
	Decide(ctx context.Context, req PortalDecision) error
	AllowObserved(ctx context.Context, req AllowObservedRequest) (AllowObservedResult, error)
	SetMode(ctx context.Context, portal, mode string, actor AuditActor) error
	ClearObserved(ctx context.Context, portal string, actor AuditActor) error
	Summary(ctx context.Context, portal string) (PortalSummary, error)
}
