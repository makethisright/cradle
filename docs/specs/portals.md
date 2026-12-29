# Portals

Status: **draft**. Supersedes [Egress Audit](egress-audit.md).

A **portal** is a first-class graph object that sits inline between clients (`network` or `service`) and an exit (`service:direct`, WireGuard, etc.) to log, review, and enforce domain-level egress policy.

Previously, `Egress=audit|enforce` lived on `network`, where it did nothing useful on networks without a `default` route, required restarting boxes to toggle, and dumped flat `.jsonl` files that the panel could not query or act on. Moving egress policy into its own `portal` object fixes that mismatch: anything routed around a portal neither logs nor enforces, while anything routed through a portal gets live audit-to-enforce workflows, wildcard and explicit-deny rules, and a full decision audit trail.

## Goals

- Remove `Egress=` from `network` and egress nftables sets from box bridge ports.
- Make `portal` its own graph node (`network`/`service` → `portal` → exit `service`). Traffic that bypasses a portal is neither logged nor enforced.
- Support a simple workflow: run a workload in `audit` mode for days, inspect observed domains in the admin panel, allow all existing traffic (or selectively allow/reject), and flip to `enforce` mode with **zero box restarts** and no disruption to open connections or cached DNS.
- Evaluate domain rules by **most-specific match** (exact domain → longest `*.wildcard` → mode fallback), with explicit `deny` blocking even in `audit` mode.
- Record **who** made every rule or mode decision, **via what** (panel, CLI, future decision model, future MCP), and **why**, in both current rule context and an append-only audit log.
- Expose one clean Decision & Observation API so a human in the panel, the CLI, a future decision model, and later MCP all inspect the exact same traffic and make the exact same judgement calls.

Not in v1: MCP retargeting onto portals (kept API-ready; separate follow-up), automated decision model implementation (kept API-ready; sits directly on the Decision API), HTTPS/SNI interception, IP/CIDR allow rules (direct-IP attempts are observed and shown; IP rules can be added to `portal.rules` later without schema changes), chaining portal-to-portal, or IPv6.

## Graph model

```mermaid
flowchart LR
  web[box web] --- dev{{network dev}}
  dev -- "nanogpt.cyac.internal" --> nano[service nanogpt<br/>inject]
  dev -- "default" --> eg["portal web-egress<br/>mode: audit | enforce"]
  eg -- "default" --> direct[service direct<br/>internet]
  nano -- "default" --> direct
```

- **Bypass is explicit and visual**:
  - `web` → `dev` → `nanogpt.cyac.internal` → `service:nanogpt` bypasses `portal:web-egress`: neither logged nor enforced.
  - `network:dev` → `default` → `service:direct` (no portal) bypasses portals completely: neither logged nor enforced.
  - A sealed network (no routes) has no portal and no egress mode.
  - A `service` (e.g., `service:nanogpt`) can also route `default` through a portal (`service:nanogpt` → `portal:nano-egress` → `service:direct`) using the exact same mechanism.
  - Multiple networks or services may route through the same portal (sharing one policy and traffic log, with each entry attributed to its source box or service), or each may have its own portal.

## Configuration

`portal` is a new object kind (`conf.KindPortal = "portal"`), scoped to a tenant like `network`, `service`, and `box`.

```ini
# portal web-egress
[Portal]
Mode=audit
Route=default service:direct

# network dev
[Network]
Route=nanogpt.cyac.internal service:nanogpt
Route=default portal:web-egress
```

| Kind | Key | Meaning |
| :--- | :--- | :--- |
| `portal` | `Mode=audit\|enforce` | Default `audit`. `audit` permits and logs unmatched domains and unresolved IPs. `enforce` rejects unmatched domains (`REFUSED`) and drops unresolved IP packets. |
| `portal` | `Route=default service:<exit>` | Optional at creation (so a portal can be created before wiring its exit in the panel). Must target an exit service in the same tenant. Until set, the portal fails closed and shows a missing-exit warning in CLI and panel. |
| `network`, `service` | `Route=default portal:<name>` | Sends unmatched traffic through `<name>` in the same tenant. |

`cradle` must reject:
- `Egress=` on `network` (removed);
- `Mode=` on `portal` other than `audit` or `enforce`;
- a named (non-`default`) route targeting a `portal`;
- a `portal` route with a name other than `default`, or targeting a non-exit service or another portal;
- a route targeting a `portal` that does not exist in the same tenant;
- removing a `portal` while a `network` or `service` still routes to it.

Domain allow/deny rules are **not** stored as `settings` key-value lines on the `portal` object: they have per-rule audit context (`reason`, `decided_by`, `decided_via`, `meta`) and may number in the hundreds, so they live in `portal.rules` in PostgreSQL alongside `portal.audit_log`. Removing a portal deletes its `portal.rules` (while preserving or optionally pruning `portal.audit_log`—see [Database schema](#database-schema-portal-schema)).

### Leases

Each usable portal gets a sticky numeric `Index` from a new `portal` lease pool in `internal/lease`, just like networks (`n<Index>`) and services (`s<Index>`). Router chains and nftables sets use this index (`portal-<idx>`, `p<idx>_allowed`, `p<idx>_audited`, `p<idx>_unresolved`) so object names never appear in nftables identifiers.

## Rule evaluation

A portal holds at most one rule per `(portal, pattern)`. Each rule has `action` (`allow` or `deny`).

### Pattern syntax

- **Exact DNS name**: lowercase, no trailing dot, valid FQDN (`api.github.com`).
- **Wildcard subdomain**: `*.` followed by a valid FQDN with at least two labels (`*.github.com`, `*.s3.amazonaws.com`).
  - Matches any subdomain at any depth (`api.github.com`, `a.b.github.com`).
  - Does **not** match the apex (`github.com`); allowing both apex and subdomains uses two rules (`github.com` and `*.github.com`), which the panel can offer as a single toggle.
  - Bare `*` and single-label wildcards (`*.com`) are rejected.

### Precedence (most specific wins)

When a DNS query for `qname` (normalized lowercase, no trailing dot) hits a portal:

1. **Exact match**: look up `qname` in the portal's rules.
2. **Longest matching wildcard**: strip one leading label at a time and check `*.<rest>` until fewer than two labels remain. The first (longest) match wins.
   - Example: for `ads.cdn.example.com`, check `ads.cdn.example.com` → `*.cdn.example.com` → `*.example.com`.
   - `deny ads.cdn.example.com` overrides `allow *.cdn.example.com`, which overrides `deny *.example.com`.
3. **Mode fallback** (no rule matched):
   - `Mode=audit`: verdict is `audited` (permitted and logged).
   - `Mode=enforce`: verdict is `denied` (`REFUSED` and logged).

Explicit `deny` rules block in **both** `audit` and `enforce` modes. During an audit window, an operator can reject noisy/unwanted domains right away and know that **"Allow all observed"** will never allow them.

## Runtime: DNS, router, and nftables

Portals require **no extra network namespace** and **no rules on box bridge ports**. `table bridge cradle-box-<box>` returns to pure source IP/MAC pinning (so boxes never restart when portal rules or modes change).

### 1. Resolver (`cradle-dns@<tenant>`)

`/run/cradle-dns/<tenant>.json` gains a `portals` map:

```json
{
  "clients": [
    {
      "from": "10.44.0.0/24",
      "names": { "web.cyac.internal.": "10.44.0.3", "nanogpt.cyac.internal.": "198.18.0.1" },
      "mapped": {},
      "portal": "web-egress",
      "identities": { "10.44.0.3": "box:web" }
    }
  ],
  "portals": {
    "web-egress": {
      "index": 0,
      "mode": "audit",
      "exit": "direct",
      "allow": ["api.github.com", "*.githubusercontent.com"],
      "deny": ["telemetry.example.com"]
    }
  },
  "exits": {
    "direct": { "upstreams": ["1.1.1.1", "1.0.0.1"], "source": "10.44.254.1" }
  }
}
```

(When a client routes `default` straight to an exit service instead of a portal, `default` is set and `portal` is empty, bypassing portal logic entirely.)

When a query arrives from a client whose fallback is `portal`:
1. Explicit `names` (boxes on the network, non-exit services), `mapped` (named routes to exits), and `*.cyac.internal` are handled first as today—completely bypassing the portal.
2. `use-application-dns.net` (Firefox DoH canary) returns `NXDOMAIN` (not logged as portal traffic), ensuring Firefox uses cradle's resolver.
3. Evaluate `qname` against the portal's rules:
   - **No exit configured on portal**: return `REFUSED`, report event (`verdict = 'denied'`).
   - **Verdict `denied`**: return `REFUSED` for all query types, report event (`verdict = 'denied'`) to `cradle-egress` asynchronously (no nftables write needed).
   - **Verdict `allowed` or `audited`**:
     - Forward query through the portal's exit (using the exit's cache as today).
     - Lower any TTL > **12 hours** to 12 hours.
     - Extract all public IPv4 addresses from `A` records and `HTTPS`/`SVCB` `ipv4hint` parameters (including across CNAME chains; max **64** addresses, matching previous limits).
     - Synchronously call `cradle-egress` over the `OpenFile=` socket with `{portal, from_ip, domain, qtype, verdict, addresses}`.
     - `cradle-egress` adds `(from_ip, addr)` to `@p<idx>_allowed` (if `verdict == "allowed"`) or `@p<idx>_audited` (if `verdict == "audited"`) via netlink (~50 µs), and queues the telemetry + `dns_cache` upsert for async PostgreSQL flush.
     - If the netlink write fails (or >64 addresses) and `mode == "enforce"`, return `SERVFAIL`; in `audit` mode, log and return the answer.

### 2. Router (`cradle-router@<tenant>`)

In `table inet router`, each portal with a configured exit (mark `M`) gets a chain `portal-<idx>` and sets:

| Set | Key type | Timeout | Max size | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| `p<idx>_allowed` | `ipv4_addr . ipv4_addr` (`saddr . daddr`) | 24h | 65,536 | IPs resolved from `allow` rules |
| `p<idx>_audited` | `ipv4_addr . ipv4_addr` (`saddr . daddr`) | 24h | 65,536 | IPs resolved via `audit` fallback (present only in `audit` mode) |
| `p<idx>_unresolved` | `ipv4_addr . ipv4_addr . inet_proto . inet_service` | 1h | 1,024 | Direct-to-IP attempts bypassing DNS |

Because conntrack runs before `chain classify` (prerouting, priority `mangle`), IPv4 fragments are already reassembled and existing connections pass via `ct state != new meta mark set ct mark accept`.

A client (`from-n<n>` or `from-s<s>`) whose `default` route targets portal `<idx>` ends with `goto portal-<idx>` (after explicit VIP routes, private/VIP drops, and `otherDNS` port 53/853 rejections for boxes):

```nft
# Mode=audit (exit mark M)
chain portal-0 {
	ip saddr . ip daddr @p0_allowed update @p0_allowed { ip saddr . ip daddr } ct mark set M meta mark set M accept
	ip saddr . ip daddr @p0_audited update @p0_audited { ip saddr . ip daddr } ct mark set M meta mark set M accept
	meta l4proto { tcp, udp } add @p0_unresolved { ip saddr . ip daddr . meta l4proto . th dport }
	meta l4proto != { tcp, udp } add @p0_unresolved { ip saddr . ip daddr . meta l4proto . 0 }
	ct mark set M meta mark set M accept
}

# Mode=enforce (exit mark M)
chain portal-0 {
	ip saddr . ip daddr @p0_allowed update @p0_allowed { ip saddr . ip daddr } ct mark set M meta mark set M accept
	meta l4proto { tcp, udp } add @p0_unresolved { ip saddr . ip daddr . meta l4proto . th dport }
	meta l4proto != { tcp, udp } add @p0_unresolved { ip saddr . ip daddr . meta l4proto . 0 }
	drop
}
```

If the portal has no exit configured yet, `chain portal-<idx>` records unresolved attempts and drops.

### 3. Live transitions, reloads, and revocations

- **Router reloads preserve sets and open connections**: `ReloadRouter` replaces rules by flushing chains (and creating/deleting sets only for added/removed portals) in one atomic `nft -f -` transaction instead of `flush table inet router`.
- **Seamless `audit` → `enforce`**:
  - When rules or `Mode=` change, the daemon commits to PostgreSQL, writes `/run/cradle-dns/<tenant>.json`, reloads the router if `Mode=` or exit changed, and sends a `sync` command on `/run/cradle-egress/<tenant>/sock`.
  - `cradle-egress` computes the exact set of active `(client_ip, ip)` pairs from `portal.dns_cache` (plus its unflushed in-memory cache) whose `domain` matches an `allow` rule under the portal's new ruleset, and reconciles `@p<idx>_allowed` atomically:
    - Newly allowed domains from the audit window are **immediately seeded** into `@p<idx>_allowed`—running workloads with cached DNS keep working without waiting for TTL expiry.
    - Non-allowed domains from the audit window were only in `@p<idx>_audited`, which is gone in `enforce` mode—new connections to them are **immediately blocked**.
    - Revoked domains (moved from `allow` to `deny` or cleared) have their IPs **immediately removed** from `@p<idx>_allowed` (unless another still-allowed domain currently maps to the same IP).
- **Router restart**: on startup, `cradle-egress@<tenant>` loads unexpired rows from `portal.dns_cache` for its `(tenant, node)` and hydrates `@p<idx>_allowed` for every portal in the tenant.
- **Process confinement**: `cradle-egress@<tenant>` moves from the host network namespace into `cradle-rt-<tenant>` (same as `cradle-map@<tenant>`), running as static unprivileged user `cradle-egress` with `CAP_NET_ADMIN` scoped strictly to the tenant's router netns.

## Database schema (`portal` schema)

See [PostgreSQL Storage](postgres.md) for connection, roles, and migrations.

```sql
-- Current effective rules per portal, with latest decision context.
CREATE TABLE portal.rules (
	portal      TEXT NOT NULL,  -- full portal name (<name> or <name>.<tenant>)
	pattern     TEXT NOT NULL,  -- exact domain or '*.example.com'
	action      TEXT NOT NULL CHECK (action IN ('allow', 'deny')),
	reason      TEXT NOT NULL DEFAULT '',
	decided_by  TEXT NOT NULL,  -- e.g. 'oidc:alice@example.com', 'token:3', 'host', 'model:...'
	decided_via TEXT NOT NULL,  -- e.g. 'panel', 'panel:bulk-allow', 'cli', 'model', 'mcp'
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	meta        JSONB NOT NULL DEFAULT '{}'::jsonb,
	PRIMARY KEY (portal, pattern)
);

-- Immutable append-only audit trail of every rule decision and mode change.
CREATE TABLE portal.audit_log (
	id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	portal      TEXT NOT NULL,
	event_type  TEXT NOT NULL CHECK (event_type IN ('rule_set', 'rule_cleared', 'bulk_allow', 'mode_changed', 'portal_removed')),
	pattern     TEXT,           -- NULL for mode_changed or bulk_allow summary
	old_value   TEXT,           -- previous action or mode; NULL if undecided
	new_value   TEXT,           -- new action or mode; NULL if cleared
	actor       TEXT NOT NULL,
	source      TEXT NOT NULL,
	reason      TEXT NOT NULL DEFAULT '',
	meta        JSONB NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX audit_log_portal_time_idx ON portal.audit_log (portal, occurred_at DESC);

-- Unified traffic rollups powering the panel (both resolved domains and direct-IP bypasses).
CREATE TABLE portal.observed (
	portal        TEXT NOT NULL,
	node          TEXT NOT NULL DEFAULT 'local',
	client        TEXT NOT NULL,  -- 'box:<name>' or 'service:<name>' (full name)
	kind          TEXT NOT NULL CHECK (kind IN ('domain', 'ip')),
	target        TEXT NOT NULL,  -- domain name (kind='domain') or IP string (kind='ip')
	proto         TEXT NOT NULL DEFAULT '', -- '' for domain; 'tcp'/'udp'/'icmp'/... for ip
	port          INT NOT NULL DEFAULT 0,   -- 0 for domain or protocols without ports
	first_seen    TIMESTAMPTZ NOT NULL,
	last_seen     TIMESTAMPTZ NOT NULL,
	allowed_count BIGINT NOT NULL DEFAULT 0,
	audited_count BIGINT NOT NULL DEFAULT 0,
	denied_count  BIGINT NOT NULL DEFAULT 0,
	last_verdict  TEXT NOT NULL CHECK (last_verdict IN ('allowed', 'audited', 'denied')),
	last_ips      INET[] NOT NULL DEFAULT '{}',
	PRIMARY KEY (portal, node, client, kind, target, proto, port)
);
CREATE INDEX observed_portal_last_seen_idx ON portal.observed (portal, last_seen DESC);
CREATE INDEX observed_portal_target_idx ON portal.observed (portal, kind, target);

-- Ephemeral 24h router-state cache for syncing @p<idx>_allowed across reloads,
-- audit->enforce flips, domain revocations, and router restarts.
CREATE TABLE portal.dns_cache (
	portal     TEXT NOT NULL,
	node       TEXT NOT NULL DEFAULT 'local',
	client_ip  INET NOT NULL,
	domain     TEXT NOT NULL,
	ip         INET NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (portal, node, client_ip, domain, ip)
);
CREATE INDEX dns_cache_portal_node_exp_idx ON portal.dns_cache (portal, node, expires_at);
```

### Cardinality limits and retention

A compromised box must not be able to fill disk or make the panel unusable by querying millions of random subdomains:

- **Per-client cardinality cap in `cradle-egress`**: each box/service is capped at **4,096** new distinct observed domains per hour (token bucket + bounded in-memory rollup buffer). Overflow is dropped from `portal.observed` and counted in `cradle_portal_cardinality_dropped_total` without blocking other boxes or slowing DNS.
- **Retention**: a periodic cleanup job in `cradle daemon` deletes expired rows from `portal.dns_cache` (`expires_at < now()`) and keeps `portal.observed` rollups bounded (configurable; default **30 days** since `last_seen` for undecided entries, never auto-pruning entries backed by an active rule).
- **Portal removal**: `portal.rules`, `portal.observed`, and `portal.dns_cache` rows for a removed portal are deleted; `portal.audit_log` rows are retained for compliance/forensics (with a `portal_removed` audit entry, or pruned explicitly).

## Observability: metrics and event logs

PostgreSQL holds only compact OLTP state and deduplicated rollups (`portal.rules`, `portal.audit_log`, `portal.observed`, `portal.dns_cache`). High-volume time-series and raw per-lookup forensic logs use standard observability pipelines instead:

### Prometheus `/metrics` (VictoriaMetrics / Prometheus compatible)

`cradle daemon` exposes a Prometheus text-format `/metrics` endpoint on an optional listen address (`--metrics-addr`, e.g. `127.0.0.1:9100`, configurable via `services.cradle.metrics.listenAddress` in `nix/module.nix`; disabled if unset, zero mandatory TSDB dependency).

Labels stay **strictly low-cardinality** (`tenant`, `portal`, `node`, `box`, `verdict`, `action`)—never unbounded `domain` or `ip` values:

| Metric | Type | Labels | Meaning |
| :--- | :--- | :--- | :--- |
| `cradle_portal_lookups_total` | Counter | `tenant`, `portal`, `node`, `verdict` (`allowed`\|`audited`\|`denied`) | DNS queries evaluated by a portal |
| `cradle_portal_unresolved_packets_total` | Counter | `tenant`, `portal`, `node`, `action` (`audited`\|`dropped`) | Direct-to-IP packets bypassing DNS |
| `cradle_portal_dns_duration_seconds` | Histogram | `tenant`, `portal`, `node` | End-to-end portal DNS lookup latency |
| `cradle_portal_rules` | Gauge | `tenant`, `portal`, `action` (`allow`\|`deny`) | Active explicit rule count |
| `cradle_portal_cardinality_dropped_total` | Counter | `tenant`, `portal`, `node` | Lookups dropped by per-client cardinality caps (flood signal) |
| `cradle_box_up` | Gauge | `tenant`, `box`, `node` | `1` when box is running and its agent responded recently |
| `cradle_box_cpu_seconds_total` | Counter | `tenant`, `box`, `node` | Cumulative guest CPU time |
| `cradle_box_memory_used_bytes` | Gauge | `tenant`, `box`, `node` | Guest memory in use |
| `cradle_box_memory_balloon_bytes` | Gauge | `tenant`, `box`, `node` | Current VM memory balloon size |
| `cradle_box_disk_used_bytes` | Gauge | `tenant`, `box`, `node` | Box disk usage |

`cradle-egress@<tenant>` maintains its per-tenant portal counters/histograms in memory and serves them to `cradle daemon` over its existing Unix socket (`/run/cradle-egress/<tenant>/sock`) when scraped, so operators only configure a single scrape target per host.

### Structured event logs (VictoriaLogs / Vector / journald / SIEM)

For full raw per-lookup and per-unresolved-attempt forensics (where unbounded `domain`, `dest_ip`, and `client` fields belong), `cradle-egress@<tenant>` emits structured JSON lines to stdout/journald:

```json
{"time":"2026-12-28T14:00:00Z","event":"portal_dns","node":"local","tenant":"default","portal":"web-egress","client":"box:web","domain":"api.github.com","qtype":"A","ips":["140.82.121.4"],"verdict":"audited","rule":""}
{"time":"2026-12-28T14:00:07Z","event":"portal_ip","node":"local","tenant":"default","portal":"web-egress","client":"box:web","dest_ip":"203.0.113.7","proto":"tcp","port":443,"verdict":"denied"}
```

This integrates directly with VictoriaLogs, Vector, Fluent Bit, Loki, or any journald shipper without adding write amplification or autovacuum pressure to PostgreSQL.

## Core API (Panel, CLI, Decision Model, and future MCP)

A single `core.Portals` interface (implemented by `internal/portal` and wired via `fx`) handles every policy read and mutation so human admins, the CLI, a decision model, and later MCP share the exact same contract:

```go
package core

type Portals interface {
	// Observe returns aggregated traffic for portal, joined with effective rule
	// status (allowed / denied / undecided) and supporting filter, search, sort
	// (including last_seen DESC for live activity), and pagination. This is the
	// exact view both the panel and a decision model see.
	Observe(ctx context.Context, q PortalQuery) (PortalObservationPage, error)

	// Rules lists all explicit allow/deny rules on portal with their decision context.
	Rules(ctx context.Context, portal string) ([]PortalRule, error)

	// AuditLog lists the immutable decision history of portal, newest first.
	AuditLog(ctx context.Context, portal string, limit int, beforeID int64) ([]PortalAuditEntry, error)

	// Decide atomically applies one or more rule changes (allow / deny / clear),
	// writes portal.audit_log entries, updates DNS zones, and syncs router sets.
	Decide(ctx context.Context, req PortalDecision) error

	// AllowObserved promotes every currently undecided observed domain (optionally
	// restricted to a time window or subset) to allow in one transaction, leaving
	// explicit deny rules untouched, and optionally switches the portal to enforce.
	AllowObserved(ctx context.Context, req AllowObservedRequest) (AllowObservedResult, error)

	// SetMode switches portal between audit and enforce, recording the change in
	// portal.audit_log, reloading the router live, and syncing sets.
	SetMode(ctx context.Context, portal, mode string, actor AuditActor) error

	// ClearObserved resets observed traffic counters/history for portal (without
	// touching rules or audit_log).
	ClearObserved(ctx context.Context, portal string, actor AuditActor) error
}

type AuditActor struct {
	Actor  string         // e.g. "oidc:alice@example.com", "host", "model:claude", "mcp:42"
	Source string         // "panel", "panel:bulk-allow", "cli", "model", "mcp"
	Reason string         // human/model/agent explanation
	Meta   map[string]any // optional structured JSONB context
}
```

### How a decision model (and later MCP) plugs in

- **Decision model**: subscribes to `LISTEN portal_observed` (emitted on batches containing newly seen or denied domains) or queries `Portals.Observe` for `status = undecided` / recent `denied` entries to get the exact same context a human sees in the panel (domain, boxes, hit counts, first/last seen, existing rules + their `reason`s, audit history), and calls `Portals.Decide` with `Actor: "model:<id>"`, `Source: "model"`, `Reason: "<rationale>"`, and `Meta: {"confidence": ...}`.
- **MCP (future)**: when a box on a network routed through a portal calls `request_access(names, reason)`, the request targets that portal instead of mutating network routes; approving calls `Portals.Decide` with `Source: "mcp"` and `Meta: {"request_id": id, "box": box}`.

## Admin panel UX

### Graph

- `portal` renders as a distinct node type between networks/services and exits, showing its name, mode badge (`audit` or `enforce`), rule counts (`N allowed · M denied`), and an indicator when undecided or blocked traffic has been observed.
- Admins can **create**, **edit**, and **remove** portals directly in the panel, and drag `default` edges `network/service → portal` and `portal → exit` using the existing route interaction (confirming `default` route replacement as today).
- A portal with no outgoing exit displays a problem badge (`No exit route.`).

### Portal detail view (side panel / drawer)

Selecting a portal opens its policy & traffic workspace:

1. **Header & mode switch**:
   - Live **Audit (permissive)** ↔ **Enforce (default-deny)** toggle with optional reason input; applies immediately with no box restarts.
   - Primary workflow banner when in `audit` mode with undecided domains: **"Allow all N observed domains"** + **"Allow all & switch to Enforce"** (opens confirmation previewing the exact domains to be allowed and noting any explicitly rejected domains that will stay blocked).
2. **Traffic & Rules tabs**:
   - **Undecided** (domains seen in `audit` mode with no rule yet, or blocked in `enforce` mode)
   - **Allowed** (all explicit `allow` rules, with hit counts, last seen, and decision reason/actor)
   - **Rejected** (all explicit `deny` rules, with reason/actor)
   - **Direct IPs** (`kind = 'ip'` unresolved attempts: `dest_ip:port/proto`, box, hits, last seen — warning the operator before flipping to `enforce` if a workload uses hardcoded IPs or DoH)
   - **Audit Log** (immutable history of every allow/deny/bulk-allow/mode change with actor, source, reason, timestamp)
3. **Per-row actions**:
   - Search box + box/service filter + sort by `Last seen` / `Hits` / `Domain`.
   - One-click **Allow**, **Reject**, **Allow `*.<parent>`** (wildcard suggestion when multiple subdomains share a parent), or **Clear rule**, with an optional inline reason field.

### Panel HTTP endpoints (under `/__cradle/panel`, requires `admin` grant)

| Path | Does |
| :--- | :--- |
| `POST /portals`, `POST /portals/{name}/remove` | Create or remove a portal. |
| `POST /portals/{name}/mode` | Switch `audit` ↔ `enforce` (`Portals.SetMode`). |
| `GET /portals/{name}/observed` | Paginated/filtered `Portals.Observe`. |
| `GET /portals/{name}/rules` | `Portals.Rules`. |
| `GET /portals/{name}/audit` | `Portals.AuditLog`. |
| `POST /portals/{name}/decide` | Batch allow/deny/clear (`Portals.Decide`). |
| `POST /portals/{name}/allow-observed` | Bulk-allow undecided observed domains (`Portals.AllowObserved`). |

## CLI

```sh
cradle portal new web-egress [--mode audit|enforce]
cradle portal ls
cradle portal show web-egress
cradle portal set web-egress --mode enforce [--reason "locked down after 3d audit"]
cradle portal rm web-egress

cradle attach dev portal:web-egress                  # Route=default portal:web-egress
cradle attach portal:web-egress direct               # Route=default service:direct
cradle attach service:nanogpt portal:web-egress      # services can use portals too

cradle portal observed web-egress [--undecided | --denied | --ips]
cradle portal allow web-egress api.github.com '*.githubusercontent.com' [--reason "..."]
cradle portal deny web-egress telemetry.example.com [--reason "..."]
cradle portal clear web-egress telemetry.example.com
cradle portal allow-observed web-egress [--enforce] [--reason "initial 3d baseline"]
cradle portal audit web-egress [--limit 50]
```

## Security and known limits

- **Domain fronting / shared CDN IPs**: Allowing one domain on a shared CDN IP allows connections to that IP for 24h (same DNS-level boundary as before; only L7 TLS interception can separate names sharing one IP).
- **DNS tunneling / attacker-controlled DNS**: A box can still encode data in DNS query labels to a domain it is allowed to resolve, or point an allowed domain at any public IP. Private IPs remain blocked both in `cradle-egress` (`render.Public`) and in the router's `forward` chain.
- **Direct-IP bypasses in `audit` mode**: Recorded in `portal.observed` (`kind='ip'`), counted in `cradle_portal_unresolved_packets_total`, and logged as structured `portal_ip` events so operators see hardcoded IPs and DoH clients before switching to `enforce`.
- **Untrusted boxes vs. telemetry DB**: Per-client cardinality caps in `cradle-egress` prevent random-subdomain floods from exhausting PostgreSQL disk or memory, and `cradle_egress` has no PostgreSQL permission to read or mutate rules, audit logs, objects, or credentials.

## Order

Builds directly on [PostgreSQL Storage](postgres.md). Each step is one PR and works on its own:

1. `conf`, `lease`, `core`, `state`, `units`, and CLI: add `KindPortal`, remove `Network.Egress`, support `Route=default portal:<name>` and `portal → exit` routes, remove bridge-port egress rules from `render.Box`.
2. `portal` PostgreSQL schema (`rules`, `audit_log`, `observed`, `dns_cache`) + `internal/portal` package implementing `core.Portals` + `cradle portal` rule/observed/audit CLI commands.
3. Router & DNS runtime: `portal-<idx>` chains and sets in `render.Router`/`ReloadRouter`, wildcard/exact rule evaluation in `cradle-dns`, router-netns `cradle-egress` writing batched rollups to PostgreSQL, emitting structured JSON event logs, syncing `@p<idx>_allowed`, and exposing Prometheus `/metrics` (portal + box metrics) via `cradle daemon`.
4. Admin panel backend + React UI: `portal` graph node, edge wiring, mode toggle, observed/rules/direct-IP/audit views, wildcard helper, and one-click "Allow all observed & Enforce".

## Acceptance tests

1. **Bypass**: A network routing `default` directly to `service:direct` (or only to internal services, or sealed) produces zero `portal.observed` rows, zero structured portal event logs, and enforces no domain rules. A named route (`nanogpt.cyac.internal` → `service:nanogpt`) on a network that also uses a portal bypasses the portal completely.
2. **Audit mode**: Unmatched domains resolve and connect normally, are recorded in `portal.observed` (`audited_count`), emit a `portal_dns` structured JSON log (`verdict="audited"`), increment `cradle_portal_lookups_total{verdict="audited"}`, and their resolved IPs land in `portal.dns_cache` and `@p<idx>_audited` (not `@p<idx>_allowed`).
3. **Explicit deny in audit mode**: Marking `bad.example.com` as `deny` while the portal is in `audit` mode immediately causes DNS lookups for `bad.example.com` to return `REFUSED`, logs `verdict='denied'`, and excludes `bad.example.com` from `AllowObserved`.
4. **Rule precedence**: With `allow *.example.com`, `deny ads.example.com`, and `allow ok.ads.example.com`, lookups resolve `api.example.com` (allow), refuse `ads.example.com` (deny), refuse `x.ads.example.com` (if `deny *.ads.example.com`), and resolve `ok.ads.example.com` (exact overrides wildcard). `*.example.com` does not match apex `example.com`.
5. **Seamless `audit` → `enforce` without box restart**: Run a box in `audit` mode, resolve `allowed.test` and `blocked.test`, call `AllowObserved` for `allowed.test` (or exclude `blocked.test`), and switch to `enforce` without restarting the box:
   - Open connections remain open.
   - New connections to `allowed.test`'s already-cached IP succeed immediately (seeded from `portal.dns_cache`).
   - New connections to `blocked.test`'s previously-resolved IP are dropped immediately, and new lookups for `blocked.test` return `REFUSED` and appear in `portal.observed` (`denied_count`).
6. **Immediate revocation**: Removing an `allow` rule (or changing it to `deny`) immediately removes its non-shared IPs from `@p<idx>_allowed` so new connections to cached IPs fail without waiting for the 24h timeout.
7. **Direct-to-IP attempts**: Connecting to an IP not looked up through DNS (TCP, UDP, and ICMP) succeeds and is recorded in `portal.observed` (`kind='ip'`) in `audit` mode, and is dropped and recorded in `enforce` mode.
8. **Service through a portal**: A `service` routing `default` through a portal is audited and enforced identically to a `network`, with `client='service:<name>'`.
9. **Router restart resilience**: Restarting `cradle-router@<tenant>` re-hydrates `@p<idx>_allowed` from `portal.dns_cache` so boxes with cached DNS for allowed domains keep connecting.
10. **PostgreSQL resilience**: Stopping PostgreSQL does not interrupt DNS resolution or nftables enforcement for running boxes; telemetry resumes flushing once PostgreSQL returns.
11. **Audit trail**: Every `Decide`, `AllowObserved`, and `SetMode` action atomically updates `portal.rules` / `Mode` and appends an immutable `portal.audit_log` entry recording `actor`, `source`, `reason`, `old_value`, `new_value`, and `meta`.
12. **Flood isolation**: One box querying random subdomains as fast as possible stays within cardinality limits, does not raise another box's p99 DNS latency by more than 20 ms, and does not evict existing rules or unresolved-IP records.
13. **Panel workflow**: In the admin panel, an admin can create a portal, connect `network → portal → direct`, inspect observed domains, reject one, click "Allow all observed & switch to Enforce", and verify both the updated rules and the audit log.
14. **Prometheus `/metrics`**: Scraping `/metrics` on `cradle daemon` returns valid Prometheus/OpenMetrics output with box resource metrics and low-cardinality portal counters/histograms, and contains no `domain` or `ip` labels.
