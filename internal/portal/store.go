// Package portal implements domain-level egress policy, traffic observation
// rollups, and decision audit trails for portal graph objects (see
// docs/specs/portals.md).
package portal

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/sqlite"
)

const schemaVersion = 2

const schema = `
CREATE TABLE rules (
	portal      TEXT NOT NULL,
	pattern     TEXT NOT NULL,
	action      TEXT NOT NULL CHECK (action IN ('allow', 'deny')),
	reason      TEXT NOT NULL DEFAULT '',
	decided_by  TEXT NOT NULL,
	decided_via TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL,
	meta        TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY (portal, pattern)
) STRICT;

CREATE TABLE audit_log (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	occurred_at INTEGER NOT NULL,
	portal      TEXT NOT NULL,
	event_type  TEXT NOT NULL CHECK (event_type IN ('rule_set', 'rule_cleared', 'bulk_allow', 'mode_changed', 'portal_removed')),
	pattern     TEXT,
	old_value   TEXT,
	new_value   TEXT,
	actor       TEXT NOT NULL,
	source      TEXT NOT NULL,
	reason      TEXT NOT NULL DEFAULT '',
	meta        TEXT NOT NULL DEFAULT '{}'
) STRICT;
CREATE INDEX audit_log_portal_time_idx ON audit_log (portal, occurred_at DESC, id DESC);

CREATE TABLE observed (
	portal        TEXT NOT NULL,
	node          TEXT NOT NULL DEFAULT 'local',
	client        TEXT NOT NULL,
	kind          TEXT NOT NULL CHECK (kind IN ('domain', 'ip')),
	target        TEXT NOT NULL,
	proto         TEXT NOT NULL DEFAULT '',
	port          INTEGER NOT NULL DEFAULT 0,
	first_seen    INTEGER NOT NULL,
	last_seen     INTEGER NOT NULL,
	allowed_count INTEGER NOT NULL DEFAULT 0,
	audited_count INTEGER NOT NULL DEFAULT 0,
	denied_count  INTEGER NOT NULL DEFAULT 0,
	last_verdict  TEXT NOT NULL CHECK (last_verdict IN ('allowed', 'audited', 'denied')),
	last_ips      TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (portal, node, client, kind, target, proto, port)
) STRICT;
CREATE INDEX observed_portal_last_seen_idx ON observed (portal, last_seen DESC);
CREATE INDEX observed_portal_target_idx ON observed (portal, kind, target);

CREATE TABLE dns_cache (
	portal     TEXT NOT NULL,
	node       TEXT NOT NULL DEFAULT 'local',
	client_ip  TEXT NOT NULL,
	domain     TEXT NOT NULL,
	ip         TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (portal, node, client_ip, domain, ip)
) STRICT;
CREATE INDEX dns_cache_portal_node_exp_idx ON dns_cache (portal, node, expires_at);
`

// DefaultNode is stamped onto telemetry rows on a single-host daemon.
const DefaultNode = "local"

// ObservedDelta is one aggregated traffic observation drained from cradle-egress.
type ObservedDelta struct {
	Portal       string   `json:"portal"`
	Node         string   `json:"node,omitempty"`
	Client       string   `json:"client"`
	Kind         string   `json:"kind"` // "domain" or "ip"
	Target       string   `json:"target"`
	Proto        string   `json:"proto,omitempty"`
	Port         int      `json:"port,omitempty"`
	FirstSeen    int64    `json:"firstSeen"`
	LastSeen     int64    `json:"lastSeen"`
	AllowedCount int64    `json:"allowedCount,omitempty"`
	AuditedCount int64    `json:"auditedCount,omitempty"`
	DeniedCount  int64    `json:"deniedCount,omitempty"`
	LastVerdict  string   `json:"lastVerdict"`
	LastIPs      []string `json:"lastIPs,omitempty"`
}

// DNSCacheDelta is one (client_ip, domain) -> ip resolution drained from cradle-egress.
type DNSCacheDelta struct {
	Portal    string `json:"portal"`
	Node      string `json:"node,omitempty"`
	ClientIP  string `json:"clientIP"`
	Domain    string `json:"domain"`
	IP        string `json:"ip"`
	ExpiresAt int64  `json:"expiresAt"`
}

// DrainBatch is a batch of observations and DNS resolutions drained from
// cradle-egress@<tenant>.
type DrainBatch struct {
	ID       string          `json:"id,omitempty"` // to acknowledge the batch with; empty if it has nothing
	Instance string          `json:"instance"`     // of the helper; another one after a restart
	Observed []ObservedDelta `json:"observed,omitempty"`
	DNSCache []DNSCacheDelta `json:"dnsCache,omitempty"`
}

// Store persists portal rules, audit logs, observations, and DNS cache in SQLite.
type Store struct {
	*sqlite.DB
	now func() time.Time
}

// OpenStore opens or creates the portals database at path.
func OpenStore(path string) (*Store, error) {
	db, err := sqlite.Open(path, schemaVersion, schema)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db, now: time.Now}, nil
}

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// Rules returns all explicit allow/deny rules for portal, sorted by pattern.
func (s *Store) Rules(portal string) ([]core.PortalRule, error) {
	var out []core.PortalRule
	err := s.Tx(func(tx *sql.Tx) error {
		var err error
		out, err = readRules(tx, portal)
		return err
	})
	return out, err
}

// RulesByPortal returns allow and deny pattern slices for every portal in tenant.
func (s *Store) RulesByPortal(tenant string) (map[string]struct{ Allow, Deny []string }, error) {
	out := map[string]struct{ Allow, Deny []string }{}
	err := s.Tx(func(tx *sql.Tx) error {
		return sqlite.Each(tx, `SELECT portal, pattern, action FROM rules ORDER BY portal, pattern`, func(r *sql.Rows) error {
			var p, pat, act string
			if err := r.Scan(&p, &pat, &act); err != nil {
				return err
			}
			if tenant != "" && conf.TenantOf(p) != tenant {
				return nil
			}
			v := out[p]
			if act == conf.ActionAllow {
				v.Allow = append(v.Allow, pat)
			} else {
				v.Deny = append(v.Deny, pat)
			}
			out[p] = v
			return nil
		})
	})
	return out, err
}

func readRules(tx *sql.Tx, portal string) ([]core.PortalRule, error) {
	out := []core.PortalRule{}
	err := sqlite.Each(tx, `SELECT portal, pattern, action, reason, decided_by, decided_via, created_at, updated_at, meta
		FROM rules WHERE portal = ? ORDER BY pattern`, func(r *sql.Rows) error {
		var v core.PortalRule
		var created, updated int64
		var meta string
		if err := r.Scan(&v.Portal, &v.Pattern, &v.Action, &v.Reason, &v.DecidedBy, &v.DecidedVia, &created, &updated, &meta); err != nil {
			return err
		}
		v.CreatedAt, v.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		v.Meta = unmarshalMeta(meta)
		out = append(out, v)
		return nil
	}, portal)
	return out, err
}

// AuditLog returns immutable decision history for portal, newest first.
func (s *Store) AuditLog(portal string, limit int, beforeID int64) ([]core.PortalAuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out := []core.PortalAuditEntry{}
	err := s.Tx(func(tx *sql.Tx) error {
		query := `SELECT id, occurred_at, portal, event_type, pattern, old_value, new_value, actor, source, reason, meta
			FROM audit_log WHERE portal = ?`
		args := []any{portal}
		if beforeID > 0 {
			query += ` AND id < ?`
			args = append(args, beforeID)
		}
		query += ` ORDER BY id DESC LIMIT ?`
		args = append(args, limit)
		return sqlite.Each(tx, query, func(r *sql.Rows) error {
			var e core.PortalAuditEntry
			var at int64
			var pat, oldV, newV sql.NullString
			var meta string
			if err := r.Scan(&e.ID, &at, &e.Portal, &e.EventType, &pat, &oldV, &newV, &e.Actor, &e.Source, &e.Reason, &meta); err != nil {
				return err
			}
			e.OccurredAt = time.Unix(at, 0).UTC()
			e.Pattern, e.OldValue, e.NewValue = pat.String, oldV.String, newV.String
			e.Meta = unmarshalMeta(meta)
			out = append(out, e)
			return nil
		}, args...)
	})
	return out, err
}

// Decide atomically applies rule changes and appends audit_log entries.
func (s *Store) Decide(req core.PortalDecision) error {
	if len(req.Changes) == 0 {
		return errors.New("at least one rule change is required")
	}
	actor := normalizeActor(req.Actor)
	now := s.clock().Unix()
	metaJSON := marshalMeta(actor.Meta)

	return s.Tx(func(tx *sql.Tx) error {
		for _, ch := range req.Changes {
			pat, ok := conf.PortalPattern(ch.Pattern)
			if !ok {
				return fmt.Errorf("invalid domain pattern %q", ch.Pattern)
			}
			if ch.Action != conf.ActionAllow && ch.Action != conf.ActionDeny && ch.Action != conf.ActionClear {
				return fmt.Errorf("invalid action %q: want allow, deny or clear", ch.Action)
			}
			var oldAction sql.NullString
			err := tx.QueryRow(`SELECT action FROM rules WHERE portal = ? AND pattern = ?`, req.Portal, pat).Scan(&oldAction)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			reason := strings.TrimSpace(cmp.Or(ch.Reason, actor.Reason))
			if ch.Action == conf.ActionClear {
				if !oldAction.Valid {
					continue
				}
				if _, err := tx.Exec(`DELETE FROM rules WHERE portal = ? AND pattern = ?`, req.Portal, pat); err != nil {
					return err
				}
				if err := insertAudit(tx, now, req.Portal, "rule_cleared", pat, oldAction.String, "", actor.Actor, actor.Source, reason, metaJSON); err != nil {
					return err
				}
				continue
			}
			if oldAction.Valid && oldAction.String == ch.Action && reason == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO rules (portal, pattern, action, reason, decided_by, decided_via, created_at, updated_at, meta)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (portal, pattern) DO UPDATE SET
					action = excluded.action,
					reason = excluded.reason,
					decided_by = excluded.decided_by,
					decided_via = excluded.decided_via,
					updated_at = excluded.updated_at,
					meta = excluded.meta`,
				req.Portal, pat, ch.Action, reason, actor.Actor, actor.Source, now, now, metaJSON); err != nil {
				return err
			}
			if err := insertAudit(tx, now, req.Portal, "rule_set", pat, oldAction.String, ch.Action, actor.Actor, actor.Source, reason, metaJSON); err != nil {
				return err
			}
		}
		return nil
	})
}

// AllowObserved promotes undecided observed domains on req.Portal to allow,
// leaving explicit deny rules untouched.
func (s *Store) AllowObserved(req core.AllowObservedRequest) ([]string, error) {
	actor := normalizeActor(req.Actor)
	if actor.Source == "" {
		actor.Source = "panel:bulk-allow"
	}
	now := s.clock().Unix()
	metaJSON := marshalMeta(actor.Meta)

	wanted := map[string]bool{}
	for _, d := range req.Domains {
		norm, ok := conf.DNSName(d)
		if !ok {
			return nil, fmt.Errorf("invalid domain %q", d)
		}
		wanted[norm] = true
	}

	var allowed []string
	err := s.Tx(func(tx *sql.Tx) error {
		rules, err := readRules(tx, req.Portal)
		if err != nil {
			return err
		}
		ruleMap := map[string]string{}
		for _, r := range rules {
			ruleMap[r.Pattern] = r.Action
		}
		domains := map[string]bool{}
		if err := sqlite.Each(tx, `SELECT DISTINCT target FROM observed WHERE portal = ? AND kind = 'domain'`, func(r *sql.Rows) error {
			var d string
			if err := r.Scan(&d); err != nil {
				return err
			}
			// A box chooses the names it looks up, and "*.example.com" would
			// become a wildcard rule.
			if _, ok := conf.DNSName(d); !ok || len(wanted) > 0 && !wanted[d] {
				return nil
			}
			// Only promote domains that are currently undecided (no matching rule).
			if _, matched := conf.MatchPortal(d, ruleMap, conf.Audit); matched == "" {
				domains[d] = true
			}
			return nil
		}, req.Portal); err != nil {
			return err
		}
		for d := range domains {
			allowed = append(allowed, d)
		}
		slices.Sort(allowed)
		for _, d := range allowed {
			if _, err := tx.Exec(`INSERT INTO rules (portal, pattern, action, reason, decided_by, decided_via, created_at, updated_at, meta)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (portal, pattern) DO NOTHING`,
				req.Portal, d, conf.ActionAllow, actor.Reason, actor.Actor, actor.Source, now, now, metaJSON); err != nil {
				return err
			}
		}
		if len(allowed) > 0 {
			summaryMeta := map[string]any{"count": len(allowed), "domains": allowed}
			for k, v := range actor.Meta {
				summaryMeta[k] = v
			}
			if err := insertAudit(tx, now, req.Portal, "bulk_allow", "", "", conf.ActionAllow, actor.Actor, actor.Source, actor.Reason, marshalMeta(summaryMeta)); err != nil {
				return err
			}
		}
		return nil
	})
	return allowed, err
}

// RecordModeChange appends a mode_changed entry to audit_log.
func (s *Store) RecordModeChange(portal, oldMode, newMode string, actor core.AuditActor) error {
	actor = normalizeActor(actor)
	return s.Tx(func(tx *sql.Tx) error {
		return insertAudit(tx, s.clock().Unix(), portal, "mode_changed", "", oldMode, newMode, actor.Actor, actor.Source, actor.Reason, marshalMeta(actor.Meta))
	})
}

// ClearObserved deletes observed rows for portal without touching rules or audit_log.
func (s *Store) ClearObserved(portal string) error {
	return s.Tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM observed WHERE portal = ?`, portal)
		return err
	})
}

// DeletePortal removes rules, observed traffic, and dns_cache for portal,
// retaining audit_log with a portal_removed entry.
func (s *Store) DeletePortal(portal string, actor core.AuditActor) error {
	actor = normalizeActor(actor)
	now := s.clock().Unix()
	return s.Tx(func(tx *sql.Tx) error {
		for _, tbl := range []string{"rules", "observed", "dns_cache"} {
			if _, err := tx.Exec(`DELETE FROM `+tbl+` WHERE portal = ?`, portal); err != nil {
				return err
			}
		}
		return insertAudit(tx, now, portal, "portal_removed", "", "", "", actor.Actor, actor.Source, actor.Reason, marshalMeta(actor.Meta))
	})
}

// Ingest upserts a drained batch of observations and DNS resolutions. It leaves
// out observed names that can't have a rule, such as "localhost" or
// "*.example.com".
func (s *Store) Ingest(batch DrainBatch) error {
	if len(batch.Observed) == 0 && len(batch.DNSCache) == 0 {
		return nil
	}
	return s.Tx(func(tx *sql.Tx) error {
		for _, o := range batch.Observed {
			if _, ok := conf.DNSName(o.Target); o.Kind == "domain" && !ok {
				continue
			}
			node := cmp.Or(o.Node, DefaultNode)
			ipsJSON, _ := json.Marshal(o.LastIPs)
			if len(o.LastIPs) == 0 {
				ipsJSON = []byte("[]")
			}
			if _, err := tx.Exec(`INSERT INTO observed
				(portal, node, client, kind, target, proto, port, first_seen, last_seen, allowed_count, audited_count, denied_count, last_verdict, last_ips)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (portal, node, client, kind, target, proto, port) DO UPDATE SET
					first_seen = MIN(observed.first_seen, excluded.first_seen),
					last_seen = MAX(observed.last_seen, excluded.last_seen),
					allowed_count = observed.allowed_count + excluded.allowed_count,
					audited_count = observed.audited_count + excluded.audited_count,
					denied_count = observed.denied_count + excluded.denied_count,
					last_verdict = CASE WHEN excluded.last_seen >= observed.last_seen THEN excluded.last_verdict ELSE observed.last_verdict END,
					last_ips = CASE WHEN excluded.last_seen >= observed.last_seen AND excluded.last_ips != '[]' THEN excluded.last_ips ELSE observed.last_ips END`,
				o.Portal, node, o.Client, o.Kind, o.Target, o.Proto, o.Port,
				o.FirstSeen, o.LastSeen, o.AllowedCount, o.AuditedCount, o.DeniedCount, o.LastVerdict, string(ipsJSON)); err != nil {
				return err
			}
		}
		for _, c := range batch.DNSCache {
			node := cmp.Or(c.Node, DefaultNode)
			if _, err := tx.Exec(`INSERT INTO dns_cache (portal, node, client_ip, domain, ip, expires_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (portal, node, client_ip, domain, ip) DO UPDATE SET
					expires_at = MAX(dns_cache.expires_at, excluded.expires_at)`,
				c.Portal, node, c.ClientIP, c.Domain, c.IP, c.ExpiresAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// ActiveAllowedIPs returns every unexpired (client_ip, dest_ip) pair in dns_cache
// for (portal, node) whose domain currently evaluates to allowed under rules,
// the latest first.
func (s *Store) ActiveAllowedIPs(portal, node string) ([]core.PortalAllowedPair, error) {
	node = cmp.Or(node, DefaultNode)
	now := s.clock().Unix()
	var out []core.PortalAllowedPair
	err := s.Tx(func(tx *sql.Tx) error {
		rules, err := readRules(tx, portal)
		if err != nil {
			return err
		}
		ruleMap := map[string]string{}
		for _, r := range rules {
			ruleMap[r.Pattern] = r.Action
		}
		seen := map[core.PortalAllowedPair]bool{}
		return sqlite.Each(tx, `SELECT client_ip, domain, ip FROM dns_cache WHERE portal = ? AND node = ? AND expires_at > ? ORDER BY expires_at DESC`, func(r *sql.Rows) error {
			var cip, dom, dip string
			if err := r.Scan(&cip, &dom, &dip); err != nil {
				return err
			}
			verdict, _ := conf.MatchPortal(dom, ruleMap, conf.Enforce)
			if verdict != conf.VerdictAllowed {
				return nil
			}
			caddr, err1 := netip.ParseAddr(cip)
			daddr, err2 := netip.ParseAddr(dip)
			if err1 != nil || err2 != nil {
				return nil
			}
			pair := core.PortalAllowedPair{ClientIP: caddr, DestIP: daddr}
			if !seen[pair] {
				seen[pair] = true
				out = append(out, pair)
			}
			return nil
		}, portal, node, now)
	})
	return out, err
}

// Prune deletes expired dns_cache entries and undecided observed rows older
// than maxAge.
func (s *Store) Prune(maxAge time.Duration) error {
	now := s.clock()
	cutoff := now.Add(-maxAge).Unix()
	return s.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM dns_cache WHERE expires_at <= ?`, now.Unix()); err != nil {
			return err
		}
		// Never auto-prune observed domains backed by an explicit rule.
		_, err := tx.Exec(`DELETE FROM observed WHERE last_seen < ? AND NOT EXISTS (
			SELECT 1 FROM rules WHERE rules.portal = observed.portal AND rules.pattern = observed.target
		)`, cutoff)
		return err
	})
}

// Observe returns aggregated observations for q.Portal joined with current rule
// status. Rows across multiple clients for the same (kind, target, proto, port)
// are merged unless q.Client filters to one client.
func (s *Store) Observe(q core.PortalQuery) (core.PortalObservationPage, error) {
	var page core.PortalObservationPage
	page.Items = []core.PortalObservation{}
	err := s.Tx(func(tx *sql.Tx) error {
		rules, err := readRules(tx, q.Portal)
		if err != nil {
			return err
		}
		ruleMap := map[string]string{}
		for _, r := range rules {
			ruleMap[r.Pattern] = r.Action
		}
		type obsKey struct {
			kind, target, proto string
			port                int
		}
		merged := map[obsKey]*core.PortalObservation{}
		if err := sqlite.Each(tx, `SELECT node, client, kind, target, proto, port, first_seen, last_seen,
			allowed_count, audited_count, denied_count, last_verdict, last_ips
			FROM observed WHERE portal = ?`, func(r *sql.Rows) error {
			var node, client, kind, target, proto, lastVerdict, lastIPsJSON string
			var port int
			var firstSeen, lastSeen, allowed, audited, denied int64
			if err := r.Scan(&node, &client, &kind, &target, &proto, &port, &firstSeen, &lastSeen,
				&allowed, &audited, &denied, &lastVerdict, &lastIPsJSON); err != nil {
				return err
			}
			if q.Client != "" && client != q.Client {
				return nil
			}
			var ips []string
			_ = json.Unmarshal([]byte(lastIPsJSON), &ips)
			k := obsKey{kind, target, proto, port}
			obs := merged[k]
			if obs == nil {
				obs = &core.PortalObservation{
					Portal:      q.Portal,
					Node:        node,
					Kind:        kind,
					Target:      target,
					Proto:       proto,
					Port:        port,
					FirstSeen:   time.Unix(firstSeen, 0).UTC(),
					LastSeen:    time.Unix(lastSeen, 0).UTC(),
					LastVerdict: lastVerdict,
					LastIPs:     ips,
				}
				merged[k] = obs
			} else {
				if fs := time.Unix(firstSeen, 0).UTC(); fs.Before(obs.FirstSeen) {
					obs.FirstSeen = fs
				}
				if ls := time.Unix(lastSeen, 0).UTC(); ls.After(obs.LastSeen) {
					obs.LastSeen = ls
					obs.LastVerdict = lastVerdict
					if len(ips) > 0 {
						obs.LastIPs = ips
					}
				}
			}
			if !slices.Contains(obs.Clients, client) {
				obs.Clients = append(obs.Clients, client)
			}
			obs.AllowedCount += allowed
			obs.AuditedCount += audited
			obs.DeniedCount += denied
			return nil
		}, q.Portal); err != nil {
			return err
		}

		search := strings.ToLower(strings.TrimSpace(q.Search))
		var filtered []core.PortalObservation
		for _, obs := range merged {
			slices.Sort(obs.Clients)
			if obs.Kind == "domain" {
				verdict, matched := conf.MatchPortal(obs.Target, ruleMap, conf.Audit)
				obs.MatchedRule = matched
				switch {
				case matched == "":
					obs.Status = "undecided"
					page.Undecided++
				case verdict == conf.VerdictAllowed:
					obs.Status = "allowed"
					page.Allowed++
				default:
					obs.Status = "denied"
					page.Denied++
				}
			} else {
				obs.Status = "undecided"
				page.DirectIPs++
			}
			if q.Kind != "" && obs.Kind != q.Kind {
				continue
			}
			if q.Status != "" && obs.Status != q.Status {
				continue
			}
			if search != "" && !strings.Contains(strings.ToLower(obs.Target), search) {
				continue
			}
			filtered = append(filtered, *obs)
		}

		slices.SortFunc(filtered, func(a, b core.PortalObservation) int {
			switch q.Sort {
			case "hits":
				ha := a.AllowedCount + a.AuditedCount + a.DeniedCount
				hb := b.AllowedCount + b.AuditedCount + b.DeniedCount
				return cmp.Or(cmp.Compare(hb, ha), b.LastSeen.Compare(a.LastSeen), cmp.Compare(a.Target, b.Target))
			case "target":
				return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Port, b.Port))
			default: // last_seen
				return cmp.Or(b.LastSeen.Compare(a.LastSeen), cmp.Compare(a.Target, b.Target))
			}
		})

		page.Total = len(filtered)
		offset := max(q.Offset, 0)
		if offset >= len(filtered) {
			return nil
		}
		limit := q.Limit
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		end := min(offset+limit, len(filtered))
		page.Items = filtered[offset:end]
		return nil
	})
	return page, err
}

// Summary returns rule and undecided observation counts for portal.
func (s *Store) Summary(portal string) (core.PortalSummary, error) {
	var sum core.PortalSummary
	rules, err := s.Rules(portal)
	if err != nil {
		return sum, err
	}
	for _, r := range rules {
		if r.Action == conf.ActionAllow {
			sum.Allowed++
		} else {
			sum.Denied++
		}
	}
	page, err := s.Observe(core.PortalQuery{Portal: portal, Limit: 1})
	if err != nil {
		return sum, err
	}
	sum.Undecided = page.Undecided
	sum.DirectIPs = page.DirectIPs
	return sum, nil
}

func insertAudit(tx *sql.Tx, at int64, portal, eventType, pattern, oldVal, newVal, actor, source, reason, meta string) error {
	var pat, oldV, newV any
	if pattern != "" {
		pat = pattern
	}
	if oldVal != "" {
		oldV = oldVal
	}
	if newVal != "" {
		newV = newVal
	}
	_, err := tx.Exec(`INSERT INTO audit_log (occurred_at, portal, event_type, pattern, old_value, new_value, actor, source, reason, meta)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		at, portal, eventType, pat, oldV, newV, actor, source, reason, meta)
	return err
}

func normalizeActor(a core.AuditActor) core.AuditActor {
	a.Actor = cmp.Or(strings.TrimSpace(a.Actor), "host")
	a.Source = cmp.Or(strings.TrimSpace(a.Source), "cli")
	a.Reason = strings.TrimSpace(a.Reason)
	return a
}

func marshalMeta(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func unmarshalMeta(s string) map[string]any {
	if s == "" || s == "{}" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil || len(m) == 0 {
		return nil
	}
	return m
}
