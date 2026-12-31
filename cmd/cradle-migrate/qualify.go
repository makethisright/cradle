package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/lease"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/sqlite"
	"github.com/makethisright/cradle/internal/units"
)

// The migration qualify-default-tenant renames the default tenant's objects
// from <name> to <name>.default. state.db is migrated last, so its version
// says whether the rest is done.

const stateBefore = 3 // the version of state.db

func restartPath(e *env) string { return filepath.Join(e.runDir, "migrate-restart.json") }

func qualifyNeeded(e *env) (bool, error) {
	if ok, err := hasVersion(filepath.Join(e.stateDir, "state.db"), stateBefore); ok || err != nil {
		return ok, err
	}
	_, err := os.Stat(restartPath(e))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func qualify(e *env) error {
	restart := restartPath(e)
	dbPending, err := hasVersion(filepath.Join(e.stateDir, "state.db"), stateBefore)
	if err != nil {
		return err
	}
	if !dbPending {
		return startAgain(e, restart)
	}
	if e.dataset == "" {
		return errors.New("CRADLE_ZFS must name the ZFS dataset for disks")
	}
	if err := stopBare(e, restart); err != nil {
		return err
	}
	if err := renameBoxes(e); err != nil {
		return err
	}
	if err := renameBare(filepath.Join(e.stateDir, "credentials", conf.DefaultTenant, "box"), ""); err != nil {
		return err
	}
	if err := renameBare(filepath.Join(e.stateDir, "logs"), ".console.log"); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "tokens.db"), 2, qualifyGrants); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "requests.db"), 1, qualifyRequests); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "portals.db"), 1, qualifyPortals); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "state.db"), stateBefore, qualifyState); err != nil {
		return err
	}
	return startAgain(e, restart)
}

func qualified(name string) string { return conf.FullName(name, conf.DefaultTenant) }

// bareUnit returns the kind and name of the object that unit is for, if its
// name has no tenant.
func bareUnit(unit string) (kind, name string, ok bool) {
	kind, name, ok = strings.Cut(strings.TrimSuffix(strings.TrimPrefix(unit, "cradle-"), ".service"), "@")
	if !ok || !conf.ValidName(name) || unit != units.Name(kind, name) {
		return "", "", false
	}
	switch kind {
	case conf.KindBox, conf.KindNetwork, conf.KindService, conf.KindNetns, conf.KindAttach:
		return kind, name, true
	}
	return "", "", false // the others are named for a tenant
}

// routerUnit reports whether unit is a tenant's router unit.
func routerUnit(unit string) bool {
	tenant, ok := strings.CutPrefix(unit, "cradle-"+conf.KindRouter+"@")
	tenant, ok2 := strings.CutSuffix(tenant, ".service")
	return ok && ok2 && conf.ValidName(tenant) && unit == units.Name(conf.KindRouter, tenant)
}

// stopBare stops the units with bare names, plus every tenant's router (so
// its PartOf= helpers — cradle-egress@, cradle-dns@, and cradle-map@ — restart
// on the new binary). It first saves the names that those that run will have
// in the file restart, unless an earlier try did.
func stopBare(e *env, restart string) error {
	entries, err := os.ReadDir(e.unitsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var bare, renamed []string
	for _, entry := range entries {
		switch kind, name, ok := bareUnit(entry.Name()); {
		case ok:
			bare = append(bare, entry.Name())
			renamed = append(renamed, units.Name(kind, qualified(name)))
		case routerUnit(entry.Name()):
			bare = append(bare, entry.Name())
			renamed = append(renamed, entry.Name())
		}
	}
	states, err := e.states(bare...)
	if err != nil {
		return err
	}
	var running, again []string
	for i, state := range states {
		if state != "inactive" && state != "failed" {
			running, again = append(running, bare[i]), append(again, renamed[i])
		}
	}
	if len(running) == 0 {
		return nil
	}
	if _, err := os.Stat(restart); errors.Is(err, fs.ErrNotExist) {
		data, err := json.Marshal(again)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(restart), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(restart, data, 0o600); err != nil {
			return err
		}
	}
	slog.Info("stopping units to rename them", "units", running)
	return e.systemctl(append([]string{"stop"}, running...)...)
}

// startAgain starts the units in the file restart once the daemon wrote them.
func startAgain(e *env, restart string) error {
	data, err := os.ReadFile(restart)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var again []string
	if err := json.Unmarshal(data, &again); err != nil {
		return fmt.Errorf("%s: %w", restart, err)
	}
	if err := e.startLater(again...); err != nil {
		// The state is migrated, so failing would only keep the daemon down.
		slog.Error("start these units by hand", "units", again, "error", err)
		return nil
	}
	return os.Remove(restart)
}

// zfs is what renaming the boxes' datasets needs of ZFS.
type zfs interface {
	// children lists the names of the datasets in parent, which may be missing.
	children(parent string) ([]string, error)
	rename(st box.Store, from, to string) error
}

type hostZFS struct{}

func (hostZFS) children(parent string) ([]string, error) {
	if ok, err := (box.Store{Dataset: path.Dir(parent)}).HasDataset(path.Base(parent)); !ok || err != nil {
		return nil, err
	}
	out, err := sh.Output("zfs", "list", "-H", "-d", "1", "-t", "filesystem", "-o", "name", parent)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ds := range strings.Fields(out) {
		if name, ok := strings.CutPrefix(ds, parent+"/"); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

func (hostZFS) rename(st box.Store, from, to string) error {
	if err := st.Mount(from); err != nil { // RenameDataset unmounts it
		return err
	}
	return st.RenameDataset(from, to)
}

func renameBoxes(e *env) error {
	st := box.Store{Dir: e.stateDir, Dataset: e.dataset + "/boxes"}
	names, err := e.zfs.children(st.Dataset)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !conf.ValidName(name) {
			continue
		}
		if err := e.zfs.rename(st, name, qualified(name)); err != nil {
			return err
		}
	}
	return nil
}

// renameBare renames the entries <name><suffix> of dir.
func renameBare(dir, suffix string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), suffix)
		if !ok || !conf.ValidName(name) {
			continue
		}
		if err := os.Rename(filepath.Join(dir, entry.Name()), filepath.Join(dir, qualified(name)+suffix)); err != nil {
			return err
		}
	}
	return nil
}

func qualifyState(tx *sql.Tx) error {
	if err := execAll(tx,
		// settings refer to the objects.
		`INSERT INTO objects (kind, name, tenant)
			SELECT kind, name || '.default', tenant FROM objects WHERE name NOT LIKE '%.%'`,
		`UPDATE settings SET name = name || '.default' WHERE name NOT LIKE '%.%'`,
		`DELETE FROM objects WHERE name NOT LIKE '%.%'`,
		`UPDATE exposed_ports SET box = box || '.default' WHERE box NOT LIKE '%.%'`,
		`UPDATE leases SET pool = pool || '.default' WHERE pool LIKE 'on-%' AND pool NOT LIKE '%.%'`,
	); err != nil {
		return err
	}
	var owners []string
	if err := sqlite.Each(tx, `SELECT DISTINCT owner FROM leases WHERE owner IS NOT NULL`, func(r *sql.Rows) error {
		var owner string
		err := r.Scan(&owner)
		owners = append(owners, owner)
		return err
	}); err != nil {
		return err
	}
	for _, owner := range owners {
		if _, err := tx.Exec(`UPDATE leases SET owner = ? WHERE owner = ?`, qualifyOwner(owner), owner); err != nil {
			return err
		}
	}
	return nil
}

// qualifyOwner qualifies <kind>/<name>, or vip/<service>/<routed name>.
func qualifyOwner(owner string) string {
	kind, name, _ := strings.Cut(owner, "/")
	routed := ""
	if kind == lease.VIP {
		name, routed, _ = strings.Cut(name, "/")
		routed = "/" + routed
	}
	if !conf.ValidName(name) {
		return owner
	}
	return kind + "/" + qualified(name) + routed
}

func qualifyGrants(tx *sql.Tx) error {
	return execAll(tx, `UPDATE grants SET box = box || '.default' WHERE box != '' AND box NOT LIKE '%.%'`)
}

func qualifyPortals(tx *sql.Tx) error {
	return execAll(tx,
		`UPDATE rules SET portal = portal || '.default' WHERE portal NOT LIKE '%.%'`,
		`UPDATE audit_log SET portal = portal || '.default' WHERE portal NOT LIKE '%.%'`,
		`UPDATE dns_cache SET portal = portal || '.default' WHERE portal NOT LIKE '%.%'`,
		`UPDATE observed SET portal = portal || '.default' WHERE portal NOT LIKE '%.%'`,
		`UPDATE observed SET client = client || '.default' WHERE (client LIKE 'box:%' OR client LIKE 'service:%') AND client NOT LIKE '%.%'`,
	)
}

func qualifyRequests(tx *sql.Tx) error {
	for table, columns := range map[string][]string{
		"requests":  {"box", "network", "service"},
		"approvals": {"box", "network", "service"},
	} {
		for _, c := range columns {
			if err := execAll(tx, fmt.Sprintf(`UPDATE %s SET %s = %[2]s || '.default' WHERE %[2]s NOT LIKE '%%.%%'`, table, c)); err != nil {
				return err
			}
		}
	}
	return nil
}
