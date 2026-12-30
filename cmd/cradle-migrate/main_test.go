package main

import (
	"database/sql"
	"encoding/json"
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

func TestBailsWhenNothingNeeded(t *testing.T) {
	dir := t.TempDir()
	e := &env{
		stateDir: filepath.Join(dir, "state"),
		dataset:  "tank/boxes",
		unitsDir: filepath.Join(dir, "units"),
		runDir:   filepath.Join(dir, "run"),
		systemctl: func(...string) error {
			t.Fatal("systemctl should not be called when no migration is needed")
			return nil
		},
		listDatasets: func(string) ([]string, error) {
			t.Fatal("listDatasets should not be called when no migration is needed")
			return nil, nil
		},
		renameDataset: func(string, string) error {
			t.Fatal("renameDataset should not be called when no migration is needed")
			return nil
		},
	}
	// Fresh install: no state dir at all.
	if err := runMigrations(e, migrations); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stateDir was created on no-op: %v", err)
	}

	// Already at current schema versions: still a no-op.
	if err := os.MkdirAll(e.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := state.Open(filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	g, err := grants.Open(filepath.Join(e.stateDir, "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	r, err := mcp.OpenStore(filepath.Join(e.stateDir, "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := runMigrations(e, migrations); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateDefaultTenant(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	unitsDir := filepath.Join(dir, "units")
	runDir := filepath.Join(dir, "run")

	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Seed pre-migration databases: state.db v3, tokens.db v2, requests.db v1.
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

	// Seed legacy host state.
	for _, u := range []string{"cradle-box@web.service", "cradle-network@dev.service", "cradle-box@web.acme.service", "cradle-router@default.service"} {
		write(filepath.Join(unitsDir, u), "")
	}
	write(filepath.Join(runDir, "target-started"), "")
	write(filepath.Join(stateDir, "credentials", "default", "box", "web", "ssh"), "secret")
	write(filepath.Join(stateDir, "credentials", "acme", "box", "web.acme", "ssh"), "acme-secret")
	write(filepath.Join(stateDir, "disks", "web", "image.json"), `{"name":"web","image":"i"}`)
	write(filepath.Join(stateDir, "disks", "web", "prev.json"), `{"name":"web","image":"old"}`)
	write(filepath.Join(stateDir, "logs", "web.console.log"), "boot\n")

	var stopped, renamed []string
	e := &env{
		stateDir: stateDir,
		dataset:  "tank/boxes",
		unitsDir: unitsDir,
		runDir:   runDir,
		systemctl: func(args ...string) error {
			stopped = append(stopped, strings.Join(args, " "))
			return nil
		},
		listDatasets: func(string) ([]string, error) { return []string{"web", "web.acme"}, nil },
		renameDataset: func(from, to string) error {
			renamed = append(renamed, from+"->"+to)
			return os.Rename(filepath.Join(stateDir, "disks", from), filepath.Join(stateDir, "disks", to))
		},
	}

	if err := runMigrations(e, migrations); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stopped, []string{"stop cradle-box@web.service cradle-network@dev.service"}) {
		t.Errorf("stopped = %q", stopped)
	}
	if !slices.Equal(renamed, []string{"web->web.default"}) {
		t.Errorf("renamed = %q", renamed)
	}
	if _, err := os.Stat(filepath.Join(runDir, "target-started")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("target-started should be cleared after stopping legacy units: %v", err)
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

	// Verify host files.
	if b, err := os.ReadFile(filepath.Join(stateDir, "credentials", "default", "box", "web.default", "ssh")); err != nil || string(b) != "secret" {
		t.Errorf("cred: %q, %v", b, err)
	}
	for _, f := range []string{"image.json", "prev.json"} {
		data, err := os.ReadFile(filepath.Join(stateDir, "disks", "web.default", f))
		if err != nil {
			t.Fatal(err)
		}
		var rec box.Record
		if err := json.Unmarshal(data, &rec); err != nil || rec.Name != "web.default" {
			t.Errorf("%s: %+v, %v", f, rec, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(stateDir, "logs", "web.default.console.log")); err != nil || string(b) != "boot\n" {
		t.Errorf("log: %q, %v", b, err)
	}

	// Second run after legacy units are removed bails immediately.
	os.Remove(filepath.Join(unitsDir, "cradle-box@web.service"))
	os.Remove(filepath.Join(unitsDir, "cradle-network@dev.service"))
	e.systemctl = func(...string) error { t.Fatal("should bail"); return nil }
	e.listDatasets = func(string) ([]string, error) { t.Fatal("should bail"); return nil, nil }
	e.renameDataset = func(string, string) error { t.Fatal("should bail"); return nil }
	if err := runMigrations(e, migrations); err != nil {
		t.Fatal(err)
	}
}
