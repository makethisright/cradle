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
	"github.com/makethisright/cradle/internal/mcp"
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
		running: []string{"cradle-box@web.service", "cradle-network@dev.service", "cradle-box@web.acme.service", "cradle-router@default.service"},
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
		"stop cradle-box@web.service cradle-network@dev.service cradle-router@default.service",
		"rename tank/cradle/boxes/db tank/cradle/boxes/db.default",
		"rename tank/cradle/boxes/web tank/cradle/boxes/web.default",
		"rename tank/cradle/boxes/web tank/cradle/boxes/web.default",
		"later cradle-box@web.default.service cradle-network@dev.default.service cradle-router@default.service",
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
	if vip := st.Config.VIPs[conf.Route{Name: "api.cyac.internal", Service: "api.default"}]; vip != conf.VIPAddr(1) {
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
