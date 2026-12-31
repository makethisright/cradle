package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/mcp"
	"github.com/makethisright/cradle/internal/portal"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/state"
)

func execSQL(t *testing.T, path, stmt string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeHost has datasets and units, and records what is done to them.
type fakeHost struct {
	datasets []string
	running  []string
	did      []string
	fail     string // what fails, once
}

func (h *fakeHost) do(what string) error {
	h.did = append(h.did, what)
	if what == h.fail {
		h.fail = ""
		return errors.New("failed")
	}
	return nil
}

func (h *fakeHost) children(parent string) (out []string, err error) {
	for _, ds := range h.datasets {
		if name, ok := strings.CutPrefix(ds, parent+"/"); ok && !strings.Contains(name, "/") {
			out = append(out, name)
		}
	}
	return out, nil
}

func (h *fakeHost) rename(st box.Store, from, to string) error {
	from, to = st.Dataset+"/"+from, st.Dataset+"/"+to
	if err := h.do("rename " + from + " " + to); err != nil {
		return err
	}
	for i, ds := range h.datasets {
		if ds == from || strings.HasPrefix(ds, from+"/") {
			h.datasets[i] = to + strings.TrimPrefix(ds, from)
		}
	}
	return nil
}

func (h *fakeHost) env(dir string) *env {
	return &env{
		stateDir: filepath.Join(dir, "state"), dataset: "tank/cradle",
		unitsDir: filepath.Join(dir, "units"), runDir: filepath.Join(dir, "run"),
		systemctl: func(args ...string) error {
			if err := h.do(strings.Join(args, " ")); err != nil {
				return err
			}
			h.running = slices.DeleteFunc(h.running, func(u string) bool { return slices.Contains(args, u) })
			return nil
		},
		states: func(units ...string) ([]string, error) {
			out := make([]string, len(units))
			for i, u := range units {
				out[i] = "inactive"
				if slices.Contains(h.running, u) {
					out[i] = "active"
				}
			}
			return out, nil
		},
		startLater: func(units ...string) error { return h.do("later " + strings.Join(units, " ")) },
		zfs:        h,
	}
}

func TestNothingToMigrate(t *testing.T) {
	h := &fakeHost{datasets: []string{"tank/cradle/boxes/web"}}
	e := h.env(t.TempDir())
	if err := migrate(e, migrations); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("made the state directory: %v", err)
	}

	if err := os.MkdirAll(e.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := state.Open(filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	p, err := portal.OpenStore(filepath.Join(e.stateDir, "portals.db"))
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	if err := migrate(e, migrations); err != nil || len(h.did) > 0 {
		t.Errorf("%v, did %q", err, h.did)
	}
}

func TestQualify(t *testing.T) {
	h := &fakeHost{
		datasets: []string{
			"tank/cradle/boxes", "tank/cradle/images", "tank/cradle/images/abc",
			"tank/cradle/boxes/db", "tank/cradle/boxes/web", "tank/cradle/boxes/web/root", "tank/cradle/boxes/web.acme",
		},
		running: []string{"cradle-box@web.service", "cradle-network@dev.service", "cradle-box@web.acme.service", "cradle-router@acme.service", "cradle-router@default.service"},
		fail:    "rename tank/cradle/boxes/web tank/cradle/boxes/web.default",
	}
	e := h.env(t.TempDir())
	stateDir := e.stateDir
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	execSQL(t, filepath.Join(stateDir, "state.db"), `
		CREATE TABLE tenants (name TEXT PRIMARY KEY) STRICT;
		CREATE TABLE objects (kind TEXT NOT NULL, name TEXT NOT NULL, tenant TEXT NOT NULL REFERENCES tenants (name), PRIMARY KEY (kind, name)) STRICT;
		CREATE TABLE settings (kind TEXT NOT NULL, name TEXT NOT NULL, position INTEGER NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY (kind, name, position), FOREIGN KEY (kind, name) REFERENCES objects (kind, name) ON DELETE CASCADE) STRICT;
		CREATE TABLE leases (pool TEXT NOT NULL, number INTEGER NOT NULL, owner TEXT, freed INTEGER, PRIMARY KEY (pool, number), UNIQUE (pool, owner)) STRICT;
		CREATE TABLE exposed_ports (endpoint TEXT NOT NULL, box TEXT NOT NULL, name TEXT NOT NULL, port INTEGER NOT NULL, public INTEGER NOT NULL, PRIMARY KEY (endpoint, box, name)) STRICT;
		PRAGMA user_version = 3;
		INSERT INTO tenants VALUES ('default'), ('acme');
		INSERT INTO objects (kind, name, tenant) VALUES
			('network', 'dev', 'default'),
			('service', 'api', 'default'),
			('box', 'web', 'default'),
			('network', 'dev.acme', 'acme'),
			('box', 'web.acme', 'acme');
		INSERT INTO settings (kind, name, position, key, value) VALUES
			('network', 'dev', 0, 'Route', 'api.cyac.internal service:api'),
			('network', 'dev', 1, 'Route', 'default service:direct'),
			('service', 'api', 0, 'Unit', 'api.service'),
			('box', 'web', 0, 'Image', 'i'),
			('box', 'web', 1, 'Network', 'dev'),
			('box', 'web.acme', 0, 'Image', 'i'),
			('box', 'web.acme', 1, 'Network', 'dev');
		INSERT INTO exposed_ports (endpoint, box, name, port, public) VALUES
			('local', 'web', 'http', 80, 0),
			('local', 'web.acme', 'http', 80, 0);
		INSERT INTO leases (pool, number, owner, freed) VALUES
			('network', 0, 'network/dev', NULL),
			('network', 1, 'network/dev.acme', NULL),
			('direct', 0, 'service/direct', NULL),
			('service', 0, 'service/api', NULL),
			('on-dev', 3, 'box/web', NULL),
			('on-dev.acme', 3, 'box/web.acme', NULL),
			('vip', 1, 'vip/api/api.cyac.internal', NULL);
	`)
	execSQL(t, filepath.Join(stateDir, "tokens.db"), `
		CREATE TABLE tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, identity TEXT NOT NULL UNIQUE, secret TEXT NOT NULL, note TEXT NOT NULL, created INTEGER NOT NULL, expires INTEGER);
		CREATE TABLE grants (id INTEGER PRIMARY KEY AUTOINCREMENT, identity TEXT NOT NULL, action TEXT NOT NULL, endpoint TEXT NOT NULL, tenant TEXT NOT NULL, box TEXT NOT NULL, port TEXT NOT NULL, created INTEGER NOT NULL, expires INTEGER, UNIQUE (identity, action, endpoint, tenant, box, port));
		PRAGMA user_version = 2;
		INSERT INTO grants (identity, action, endpoint, tenant, box, port, created) VALUES
			('oidc:alice', 'open', 'local', 'default', 'web', 'http', 1),
			('oidc:bob', 'open', 'local', 'default', '', '', 1),
			('oidc:carol', 'open', 'local', 'acme', 'web.acme', '', 1);
	`)
	execSQL(t, filepath.Join(stateDir, "requests.db"), `
		CREATE TABLE requests (id INTEGER PRIMARY KEY AUTOINCREMENT, box TEXT NOT NULL, network TEXT NOT NULL, service TEXT NOT NULL, names TEXT NOT NULL, reason TEXT NOT NULL, created INTEGER NOT NULL, status TEXT NOT NULL, decided_by TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '', decided INTEGER) STRICT;
		CREATE TABLE approvals (network TEXT NOT NULL, name TEXT NOT NULL, service TEXT NOT NULL, request INTEGER NOT NULL, box TEXT NOT NULL, approved_by TEXT NOT NULL, approved INTEGER NOT NULL, PRIMARY KEY (network, name)) STRICT;
		PRAGMA user_version = 1;
		INSERT INTO requests (box, network, service, names, reason, created, status) VALUES
			('web', 'dev', 'direct', 'a.com', 'why', 1, 'pending'),
			('web.acme', 'dev.acme', 'direct.acme', 'b.com', 'why', 1, 'pending');
		INSERT INTO approvals (network, name, service, request, box, approved_by, approved) VALUES
			('dev', 'a.com', 'direct', 1, 'web', 'me', 1),
			('dev.acme', 'b.com', 'direct.acme', 2, 'web.acme', 'me', 1);
	`)
	execSQL(t, filepath.Join(stateDir, "portals.db"), `
		CREATE TABLE rules (portal TEXT NOT NULL, pattern TEXT NOT NULL, action TEXT NOT NULL CHECK (action IN ('allow', 'deny')), reason TEXT NOT NULL DEFAULT '', decided_by TEXT NOT NULL, decided_via TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, meta TEXT NOT NULL DEFAULT '{}', PRIMARY KEY (portal, pattern)) STRICT;
		CREATE TABLE audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, occurred_at INTEGER NOT NULL, portal TEXT NOT NULL, event_type TEXT NOT NULL CHECK (event_type IN ('rule_set', 'rule_cleared', 'bulk_allow', 'mode_changed', 'portal_removed')), pattern TEXT, old_value TEXT, new_value TEXT, actor TEXT NOT NULL, source TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', meta TEXT NOT NULL DEFAULT '{}') STRICT;
		CREATE TABLE observed (portal TEXT NOT NULL, node TEXT NOT NULL DEFAULT 'local', client TEXT NOT NULL, kind TEXT NOT NULL CHECK (kind IN ('domain', 'ip')), target TEXT NOT NULL, proto TEXT NOT NULL DEFAULT '', port INTEGER NOT NULL DEFAULT 0, first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL, allowed_count INTEGER NOT NULL DEFAULT 0, audited_count INTEGER NOT NULL DEFAULT 0, denied_count INTEGER NOT NULL DEFAULT 0, last_verdict TEXT NOT NULL CHECK (last_verdict IN ('allowed', 'audited', 'denied')), last_ips TEXT NOT NULL DEFAULT '[]', PRIMARY KEY (portal, node, client, kind, target, proto, port)) STRICT;
		CREATE TABLE dns_cache (portal TEXT NOT NULL, node TEXT NOT NULL DEFAULT 'local', client_ip TEXT NOT NULL, domain TEXT NOT NULL, ip TEXT NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY (portal, node, client_ip, domain, ip)) STRICT;
		PRAGMA user_version = 1;
		INSERT INTO rules (portal, pattern, action, decided_by, decided_via, created_at, updated_at) VALUES
			('out', 'api.github.com', 'allow', 'host', 'cli', 1, 1),
			('out.acme', 'example.com', 'allow', 'host', 'cli', 1, 1);
		INSERT INTO audit_log (occurred_at, portal, event_type, pattern, new_value, actor, source) VALUES
			(1, 'out', 'rule_set', 'api.github.com', 'allow', 'host', 'cli'),
			(1, 'out.acme', 'rule_set', 'example.com', 'allow', 'host', 'cli');
		INSERT INTO observed (portal, client, kind, target, first_seen, last_seen, last_verdict) VALUES
			('out', 'box:web', 'domain', 'api.github.com', 1, 2, 'allowed'),
			('out', 'service:api', 'domain', 'example.org', 1, 2, 'audited'),
			('out', '10.44.0.9', 'ip', '1.2.3.4', 1, 2, 'audited'),
			('out.acme', 'box:web.acme', 'domain', 'example.com', 1, 2, 'allowed');
		INSERT INTO dns_cache (portal, client_ip, domain, ip, expires_at) VALUES
			('out', '10.44.0.3', 'api.github.com', '140.82.121.4', 9999999999),
			('out.acme', '10.44.1.3', 'example.com', '93.184.216.34', 9999999999);
	`)

	for _, u := range append([]string{"cradle-box@db.service"}, h.running...) {
		write(t, filepath.Join(e.unitsDir, u), "")
	}
	write(t, filepath.Join(stateDir, "credentials/default/box/web/ssh"), "secret")
	write(t, filepath.Join(stateDir, "credentials/acme/box/web.acme/ssh"), "acme")
	write(t, filepath.Join(stateDir, "logs/web.console.log"), "boot")
	write(t, filepath.Join(stateDir, "logs/web.acme.console.log"), "acme boot")

	if err := migrate(e, migrations); err == nil {
		t.Fatal("a failed rename was ignored")
	}
	if err := migrate(e, migrations); err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"stop cradle-box@web.service cradle-network@dev.service cradle-router@acme.service cradle-router@default.service",
		"rename tank/cradle/boxes/db tank/cradle/boxes/db.default",
		"rename tank/cradle/boxes/web tank/cradle/boxes/web.default",
		"rename tank/cradle/boxes/web tank/cradle/boxes/web.default",
		"later cradle-box@web.default.service cradle-network@dev.default.service cradle-router@acme.service cradle-router@default.service",
	}; !slices.Equal(h.did, want) {
		t.Errorf("did %q, want %q", h.did, want)
	}

	// Verify state.db opens cleanly at v4 with all leases and exposed ports intact.
	stStore, err := state.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stStore.Close()
	st, err := stStore.Load()
	if err != nil || len(st.Problems) > 0 {
		t.Fatalf("Load: %v, problems: %v", err, st.Problems)
	}
	if b := st.Config.Boxes["web.default"]; b == nil || b.Network != "dev.default" || b.Address.String() != "10.44.0.3" {
		t.Errorf("web.default = %+v", b)
	}
	if vip := st.Config.VIPs[conf.Route{Name: "api.cyac.internal", Kind: conf.KindService, Target: "api.default"}]; vip != conf.VIPAddr(1) {
		t.Errorf("vip = %v", vip)
	}
	if got := st.Exposed("web.default"); len(got) != 1 || got[0].Name != "http" {
		t.Errorf("exposed = %+v", got)
	}

	// Verify tokens.db opens cleanly at v3.
	gStore, err := grants.Open(filepath.Join(stateDir, "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer gStore.Close()
	_, gs, err := gStore.List()
	if err != nil {
		t.Fatal(err)
	}
	gotBoxes := map[string]string{}
	for _, g := range gs {
		gotBoxes[g.To] = g.Box
	}
	if gotBoxes["oidc:alice"] != "web.default" || gotBoxes["oidc:bob"] != "" || gotBoxes["oidc:carol"] != "web.acme" {
		t.Errorf("grants boxes = %v", gotBoxes)
	}

	// Verify portals.db opens cleanly at v2 with default rows qualified and acme/IP rows untouched.
	pStore, err := portal.OpenStore(filepath.Join(stateDir, "portals.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer pStore.Close()
	if rules, err := pStore.Rules("out.default"); err != nil || len(rules) != 1 || rules[0].Pattern != "api.github.com" {
		t.Errorf("out.default rules: %+v, %v", rules, err)
	}
	if rules, err := pStore.Rules("out.acme"); err != nil || len(rules) != 1 || rules[0].Pattern != "example.com" {
		t.Errorf("out.acme rules: %+v, %v", rules, err)
	}
	if audit, err := pStore.AuditLog("out.default", 10, 0); err != nil || len(audit) != 1 || audit[0].Portal != "out.default" {
		t.Errorf("out.default audit: %+v, %v", audit, err)
	}
	if obs, err := pStore.Observe(core.PortalQuery{Portal: "out.default"}); err != nil || len(obs.Items) != 3 {
		t.Errorf("out.default observed: %+v, %v", obs, err)
	} else {
		var clients []string
		for _, item := range obs.Items {
			clients = append(clients, item.Clients...)
		}
		slices.Sort(clients)
		if want := []string{"10.44.0.9", "box:web.default", "service:api.default"}; !slices.Equal(clients, want) {
			t.Errorf("out.default clients = %v, want %v", clients, want)
		}
	}
	if obs, err := pStore.Observe(core.PortalQuery{Portal: "out.acme"}); err != nil || len(obs.Items) != 1 || !slices.Equal(obs.Items[0].Clients, []string{"box:web.acme"}) {
		t.Errorf("out.acme observed: %+v, %v", obs, err)
	}
	if pairs, err := pStore.ActiveAllowedIPs("out.default", portal.DefaultNode); err != nil || len(pairs) != 1 || pairs[0].DestIP.String() != "140.82.121.4" {
		t.Errorf("out.default dns_cache: %+v, %v", pairs, err)
	}
	if pairs, err := pStore.ActiveAllowedIPs("out.acme", portal.DefaultNode); err != nil || len(pairs) != 1 || pairs[0].DestIP.String() != "93.184.216.34" {
		t.Errorf("out.acme dns_cache: %+v, %v", pairs, err)
	}

	// Verify requests.db opens cleanly at v2.
	rStore, err := mcp.OpenStore(filepath.Join(stateDir, "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer rStore.Close()

	var network, service, approved string
	if err := rStore.Tx(func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT r.network, r.service, a.box FROM requests r JOIN approvals a ON a.request = r.id WHERE r.box = 'web.default'`).Scan(&network, &service, &approved)
	}); err != nil || network != "dev.default" || service != "direct.default" || approved != "web.default" {
		t.Errorf("request: %q, %q, %q, %v", network, service, approved, err)
	}

	for file, want := range map[string]string{
		"credentials/default/box/web.default/ssh": "secret",
		"credentials/acme/box/web.acme/ssh":       "acme",
		"logs/web.default.console.log":            "boot",
		"logs/web.acme.console.log":               "acme boot",
	} {
		if b, err := os.ReadFile(filepath.Join(stateDir, file)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", file, b, err)
		}
	}

	h.did = nil
	if err := migrate(e, migrations); err != nil || len(h.did) > 0 {
		t.Errorf("again: %v, did %q", err, h.did)
	}
}

func TestQualifyRestartResume(t *testing.T) {
	h := &fakeHost{fail: "later cradle-box@web.default.service"}
	e := h.env(t.TempDir())
	e.dataset = "" // already past v3; should not require CRADLE_ZFS
	if err := os.MkdirAll(e.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := state.Open(filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	restart := restartPath(e)
	write(t, restart, `["cradle-box@web.default.service"]`)

	// First run: startLater fails, migrate returns nil and preserves restart file.
	if err := migrate(e, migrations); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if _, err := os.Stat(restart); err != nil {
		t.Fatalf("restart file removed on startLater failure: %v", err)
	}
	if want := []string{"later cradle-box@web.default.service"}; !slices.Equal(h.did, want) {
		t.Errorf("first run did %q, want %q", h.did, want)
	}

	// Second run: retries startLater and removes restart file on success.
	h.did = nil
	if err := migrate(e, migrations); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if _, err := os.Stat(restart); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restart file left after retry: %v", err)
	}
	if want := []string{"later cradle-box@web.default.service"}; !slices.Equal(h.did, want) {
		t.Errorf("second run did %q, want %q", h.did, want)
	}

	// Third run: nothing left to do.
	h.did = nil
	if err := migrate(e, migrations); err != nil || len(h.did) > 0 {
		t.Errorf("third run: %v, did %q", err, h.did)
	}
}
