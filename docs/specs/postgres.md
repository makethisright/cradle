# PostgreSQL Storage

Status: **deferred** (future milestone; `cradle` stays on SQLite for now, with [Portals](portals.md) keeping the schema, `node` column, and storage interfaces PostgreSQL-ready).

`cradle` replaces its three local SQLite files (`state.db`, `tokens.db`, `requests.db`) and flat JSONL egress logs (`/var/log/cradle-egress/...`) with a single PostgreSQL database.

This lays the storage foundation for [Portals](portals.md) (queryable traffic rollups, policy rules, and immutable audit trails) and for a future multi-node bare-metal fleet without distributed consensus (no etcd, Raft, or Kubernetes).

## Goals

- One PostgreSQL database holds all persistent state: core objects and leases, portal policies and telemetry, proxy tokens and grants, and MCP access requests.
- Keep [plugin boundaries](separable-features.md) intact: each core module and plugin owns its own PostgreSQL schema and numbered SQL migrations.
- Keep the data plane autonomous: running boxes, `cradle-dns`, and router nftables never wait on PostgreSQL on the hot path and survive a database restart.
- Zero-config local setup on NixOS via Unix-socket peer auth, with an explicit DSN option for an external or HA PostgreSQL cluster.
- Real schema migrations (`schema_migrations`) instead of rejecting older databases.
- Fast `go test ./...` against real PostgreSQL using an ephemeral local `postgres` instance.

Not in v1: the Control Plane / Node Agent split, box scheduling across nodes, cross-node overlay networking, or migrating existing SQLite files automatically (fresh database cutover; an offline import helper can be added if needed).

## Architecture

### One database, separate schemas

The dependency rules of [Core and Plugins](separable-features.md) still hold: the core never reads a plugin's tables, and plugins never read each other's tables. Instead of separate SQLite files, each subsystem owns a PostgreSQL schema inside the same database:

| Schema | Owner | Replaces | Tables |
| :--- | :--- | :--- | :--- |
| `core` | `internal/state` | `/var/lib/cradle/state.db` | `meta`, `tenants`, `objects`, `settings`, `leases`, `exposed_ports` |
| `portal` | `internal/portal` + `internal/egress` | `/var/log/cradle-egress/*/*.jsonl` | `rules`, `audit_log`, `observed`, `dns_cache` |
| `auth` | `internal/proxy/grants` | `/var/lib/cradle/tokens.db` | `tokens`, `grants` |
| `mcp` | `internal/mcp` | `/var/lib/cradle/requests.db` | `requests`, `approvals` |

Each schema manages its own migration ledger (`<schema>.schema_migrations`) via a shared `internal/pg` helper. Deleting a plugin removes its schema code cleanly without touching `core`.

### Roles and least privilege

PostgreSQL enforces table-level isolation between the daemon and per-tenant egress helpers:

| Role | Used by | Privileges |
| :--- | :--- | :--- |
| `cradle` | `cradle daemon` | Owner of the database and all schemas (`core`, `portal`, `auth`, `mcp`). Runs migrations. |
| `cradle_egress` | `cradle-egress@<tenant>` | `USAGE` on schema `portal`; `SELECT, INSERT, UPDATE, DELETE` **only** on `portal.observed` and `portal.dns_cache`. No access to `core`, `auth`, `mcp`, `portal.rules`, or `portal.audit_log`. |

On a single host, both roles authenticate over `/run/postgresql` via Unix-socket peer auth (`root` → `cradle` via `pg_ident` map or dedicated daemon user; system user `cradle-egress` → `cradle_egress`). For a remote PostgreSQL server, both accept a DSN with TLS and credentials passed via systemd `LoadCredential=`.

### Data-plane autonomy

Boxes, networks, routers, and portals keep running while PostgreSQL or `cradle daemon` restarts:

- `cradle-dns@<tenant>` never connects to PostgreSQL. It reads `/run/cradle-dns/<tenant>.json`, which the daemon writes after every state or portal-policy change.
- `cradle-egress@<tenant>` updates router nftables sets synchronously over netlink (~50 µs) and **never blocks a DNS lookup on PostgreSQL**. Rollup writes (`portal.observed`, `portal.dns_cache`) are aggregated in memory (bounded rollup map) and flushed asynchronously in batches (~1 s). Raw per-lookup event streams and time-series metrics stay out of PostgreSQL (see [Observability](portals.md#observability-metrics-and-event-logs)). If PostgreSQL is momentarily unreachable, DNS keeps answering, nftables keeps enforcing, and buffered rollups flush once the connection recovers.
- `cradle run stop` still works without the daemon or PostgreSQL, using `/run/cradle-run`.

## Package `internal/pg`

Replaces `internal/sqlite` (`modernc.org/sqlite` is removed from `go.mod` once all stores migrate). Uses `github.com/jackc/pgx/v5` and `pgxpool` (pure Go, no CGO, native `INET`, `JSONB`, `TIMESTAMPTZ`, `COPY`, and `LISTEN/NOTIFY`).

```go
package pg

type DB struct {
	Pool *pgxpool.Pool
}

// Open connects to dsn and verifies connectivity.
func Open(ctx context.Context, dsn string) (*DB, error)

// Migrate creates schema if needed and applies any unapplied migrations in
// order, inside a transaction guarded by a schema-scoped advisory lock.
func (d *DB) Migrate(ctx context.Context, schema string, migrations []Migration) error

// Tx runs fn inside a transaction, rolling back on error.
func (d *DB) Tx(ctx context.Context, fn func(pgx.Tx) error) error

// SerialTx runs fn in a SERIALIZABLE transaction, retrying serialization
// failures (SQLSTATE 40001). Used for versioned state mutations.
func (d *DB) SerialTx(ctx context.Context, fn func(pgx.Tx) error) error
```

### Migrations

- Each module embeds its ordered SQL migrations (`embed.FS` or slice of `Migration{Version int, SQL string}`).
- `Migrate` takes `pg_advisory_xact_lock(hashtext('cradle_migrate:' || schema))`, creates `CREATE SCHEMA IF NOT EXISTS <schema>` and `<schema>.schema_migrations (version INT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`, and runs each missing version in ascending order.
- A database whose highest applied version in a schema exceeds what the binary knows refuses to start with a clear error (protecting against accidental downgrades).

## Schemas

### `core` (replaces `state.db`)

```sql
CREATE TABLE core.meta (
	id            BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
	state_version BIGINT NOT NULL DEFAULT 1
);
INSERT INTO core.meta (id, state_version) VALUES (TRUE, 1);

CREATE TABLE core.tenants (
	name TEXT PRIMARY KEY
);
INSERT INTO core.tenants (name) VALUES ('default');

CREATE TABLE core.objects (
	kind   TEXT NOT NULL,
	name   TEXT NOT NULL,  -- full name (<name> or <name>.<tenant>)
	tenant TEXT NOT NULL REFERENCES core.tenants (name),
	PRIMARY KEY (kind, name)
);
CREATE INDEX objects_tenant_idx ON core.objects (tenant);

CREATE TABLE core.settings (
	kind     TEXT NOT NULL,
	name     TEXT NOT NULL,
	position INT NOT NULL,
	key      TEXT NOT NULL,
	value    TEXT NOT NULL,
	PRIMARY KEY (kind, name, position),
	FOREIGN KEY (kind, name) REFERENCES core.objects (kind, name) ON DELETE CASCADE
);

CREATE TABLE core.leases (
	pool   TEXT NOT NULL,
	number INT NOT NULL,
	owner  TEXT,           -- <kind>/<full name>; NULL when free
	freed  TIMESTAMPTZ,
	PRIMARY KEY (pool, number),
	UNIQUE (pool, owner)
);

CREATE TABLE core.exposed_ports (
	endpoint TEXT NOT NULL,
	box      TEXT NOT NULL,
	name     TEXT NOT NULL,
	port     INT NOT NULL CHECK (port BETWEEN 1 AND 65535),
	public   BOOLEAN NOT NULL DEFAULT FALSE,
	PRIMARY KEY (endpoint, box, name)
);
```

Key change from SQLite: **`core.meta.state_version`** replaces `state.Store.version` in memory. Every committed `Change` increments `core.meta.state_version` inside the same transaction (`UPDATE core.meta SET state_version = state_version + 1 RETURNING state_version`). Optimistic concurrency (`Change.Version` / `core.ErrChanged`) now survives daemon restarts and works across multiple control-plane processes.

### `auth` (replaces `tokens.db`)

```sql
CREATE TABLE auth.tokens (
	id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	identity TEXT NOT NULL UNIQUE,
	secret   TEXT NOT NULL,
	note     TEXT NOT NULL,
	created  TIMESTAMPTZ NOT NULL,
	expires  TIMESTAMPTZ
);

CREATE TABLE auth.grants (
	id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	identity TEXT NOT NULL,  -- token identity, user identity, or group
	action   TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	tenant   TEXT NOT NULL,
	box      TEXT NOT NULL,  -- '': all of the tenant's
	port     TEXT NOT NULL,  -- '': all of the box's
	created  TIMESTAMPTZ NOT NULL,
	expires  TIMESTAMPTZ,
	UNIQUE (identity, action, endpoint, tenant, box, port)
);
CREATE INDEX grants_identity_idx ON auth.grants (identity);
CREATE INDEX grants_tenant_idx ON auth.grants (tenant);
```

### `mcp` (replaces `requests.db`)

```sql
CREATE TABLE mcp.requests (
	id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	box        TEXT NOT NULL,
	network    TEXT NOT NULL,
	service    TEXT NOT NULL,
	names      TEXT[] NOT NULL,
	reason     TEXT NOT NULL,
	created    TIMESTAMPTZ NOT NULL,
	status     TEXT NOT NULL,
	decided_by TEXT NOT NULL DEFAULT '',
	note       TEXT NOT NULL DEFAULT '',
	decided    TIMESTAMPTZ
);
CREATE INDEX requests_box_created_idx ON mcp.requests (box, created DESC);

CREATE TABLE mcp.approvals (
	network     TEXT NOT NULL,
	name        TEXT NOT NULL,
	service     TEXT NOT NULL,
	request_id  BIGINT NOT NULL REFERENCES mcp.requests (id) ON DELETE CASCADE,
	box         TEXT NOT NULL,
	approved_by TEXT NOT NULL,
	approved    TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (network, name)
);
```

Because `mcp` and `core` now live in the same database, the existing `approving` two-phase crash-recovery state machine can be simplified once MCP is retargeted onto portals.

### `portal`

Defined in full in [Portals](portals.md#database-schema-varlibcradleportalsdb): `portal.rules`, `portal.audit_log`, `portal.observed`, and `portal.dns_cache`. Raw per-lookup logs go to structured stdout/journald (for VictoriaLogs / Vector / SIEM), and time-series rates go to Prometheus `/metrics` (for VictoriaMetrics / Prometheus), keeping PostgreSQL purely OLTP and compact inventory.

## Configuration and NixOS

### Daemon flags and environment

| Flag / Env | Default | Meaning |
| :--- | :--- | :--- |
| `--db` / `CRADLE_DB` | `postgres:///cradle?host=/run/postgresql` | PostgreSQL DSN for `cradle daemon`. |
| `CRADLE_EGRESS_DB` | `postgres://cradle_egress@/cradle?host=/run/postgresql` | PostgreSQL DSN for `cradle-egress@<tenant>` (set in generated unit, or overridden via credential for remote PG). |
| `--node` / `CRADLE_NODE` | `local` | Node name stamped onto telemetry rows (`node` column). |

`cradle daemon` keeps its single-instance host lock (`/var/lib/cradle/lock`) in single-node mode.

### NixOS module (`nix/module.nix`)

```nix
services.cradle.database = {
  createLocally = lib.mkOption {
    type = lib.types.bool;
    default = true;
    description = "Configure a local PostgreSQL server for cradle over /run/postgresql.";
  };
  dsn = lib.mkOption {
    type = lib.types.nullOr lib.types.str;
    default = null;
    description = "External PostgreSQL DSN (when createLocally = false). Pass secrets via dsnFile instead of putting passwords in the nix store.";
  };
  dsnFile = lib.mkOption {
    type = lib.types.nullOr lib.types.str;
    default = null;
    description = "Path to a file containing the PostgreSQL DSN, loaded via systemd LoadCredential=.";
  };
};
```

When `createLocally = true`:
- Enables `services.postgresql` with database `cradle`, roles `cradle` and `cradle_egress`, and an ident map mapping host `root` to `cradle` and system user `cradle-egress` to `cradle_egress` over `local` peer auth.
- Orders `cradle.service` `After=postgresql.service` and `Wants=postgresql.service`.
- Creates system user `cradle-egress` (used by `cradle-egress@<tenant>.service`).

## Clustering readiness

Nothing in v1 starts a cluster, but three choices baked in now remove the hardest blockers for a future bare-metal multi-node split (stateless control plane + `cradle-node` agents, zero distributed consensus):

1. **Persistent `core.meta.state_version`** and transactional `pg_advisory_lock` replace the in-memory `Objects.mu` + `version` assumptions.
2. **Every telemetry and cache table includes `node TEXT NOT NULL DEFAULT 'local'`**, so multiple bare-metal nodes stream into one `portal` view and maintain independent per-node `dns_cache` hydration sets without schema changes.
3. **PostgreSQL primitives ready for later control-plane services**:
   - `SELECT ... FOR UPDATE SKIP LOCKED` for box scheduling and decision-model work queues.
   - `pg_advisory_lock` for HA control-plane singleton loops (scheduler, lease GC, retention pruning).
   - `LISTEN/NOTIFY` for immediate push wakeups from control-plane writes to node reconcilers, decision models, and panel streams.

## Testing (`internal/pg/pgtest`)

- `flake.nix` adds `pkgs.postgresql` to `apps.test` and `devShells.default`.
- `internal/pg/pgtest` provides a shared per-package ephemeral `postgres` process initialized once in `t.TempDir()` (`initdb --auth=trust`, `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`, listening only on a Unix socket in the temp dir).
- Startup is ~200 ms once per package; each test gets an isolated database (`CREATE DATABASE test_<n>`) or schema in a few milliseconds, exercising real PostgreSQL SQL, constraints, `INET`/`JSONB`, migrations, and role permissions.

## Security

- Passwords or remote DSNs are never written to `/run/systemd/system` unit files or CLI arguments; they come from `LoadCredential=` (`%d/db-dsn`).
- `cradle_egress` is restricted by PostgreSQL `GRANT`s to the two telemetry/cache tables (`portal.observed`, `portal.dns_cache`); a compromised egress helper cannot read `auth.tokens`, modify `core.objects`, or alter `portal.rules` or `portal.audit_log`.
- `cradle-dns` has no database credentials or socket access at all.

## Order

Each step is one PR and leaves tests green:

1. `internal/pg` + `internal/pg/pgtest` + `pkgs.postgresql` in `flake.nix` and local PG wiring in `nix/module.nix`.
2. Migrate `internal/state` (`core.*` schema, persistent `state_version`).
3. Migrate `internal/proxy/grants` (`auth.*` schema) and `internal/mcp` (`mcp.*` schema); remove `internal/sqlite` and `modernc.org/sqlite` from `go.mod`.
4. Add `portal.*` schema and `cradle_egress` role grants (covered in [Portals](portals.md)).

## Acceptance tests

1. `cradle daemon` starts cleanly against an empty PostgreSQL database, creates all schemas, and restarts idempotently without re-running migrations.
2. A binary older than the database's highest `schema_migrations.version` refuses to start with a clear error.
3. `core.meta.state_version` increments monotonically across daemon restarts, and a stale `Change.Version` returns `core.ErrChanged`.
4. `cradle_egress` can insert/update `portal.observed` and `portal.dns_cache`, and receives `permission denied` for `SELECT`/`INSERT`/`UPDATE`/`DELETE` on `core.*`, `auth.*`, `mcp.*`, `portal.rules`, and `portal.audit_log`.
5. Stopping PostgreSQL while boxes are running does not disrupt active connections, DNS resolution for already-configured routes/portals, or `cradle run stop`; restarting PostgreSQL resumes telemetry flushing and API mutations cleanly.
6. `nix run .#test` passes without any pre-installed host PostgreSQL service.
