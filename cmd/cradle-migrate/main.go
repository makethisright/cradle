// Command cradle-migrate upgrades persisted cradle state before cradle daemon
// starts. It checks whether any migration is needed and exits immediately when
// none applies. Each migration is self-contained so old versions can be deleted
// cleanly once no longer supported.
package main

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/lease"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sqlite"
	"github.com/makethisright/cradle/internal/units"
)

type migration struct {
	name   string
	needed func(*env) (bool, error)
	run    func(*env) error
}

// migrations lists supported state migrations in order. Drop an entry and its
// functions when retiring support for that upgrade path.
var migrations = []migration{
	{
		name:   "qualify-default-tenant",
		needed: defaultTenantNeeded,
		run:    migrateDefaultTenant,
	},
}

type env struct {
	stateDir      string
	dataset       string
	unitsDir      string
	runDir        string
	systemctl     units.Systemctl
	listDatasets  func(dataset string) ([]string, error)
	renameDataset func(from, to string) error
}

func main() {
	applog.Setup()
	stateDir := flag.String("state", cmp.Or(os.Getenv("CRADLE_STATE"), "/var/lib/cradle"), "daemon state directory")
	dataset := flag.String("dataset", os.Getenv("CRADLE_ZFS"), "ZFS dataset for box disks")
	unitsDir := flag.String("units", units.Dir, "systemd runtime unit directory")
	runDir := flag.String("run", run.Dir, "cradle runtime directory")
	flag.Parse()

	st := box.Store{Dir: *stateDir, Dataset: *dataset}
	e := &env{
		stateDir:      *stateDir,
		dataset:       *dataset,
		unitsDir:      *unitsDir,
		runDir:        *runDir,
		systemctl:     units.Real,
		listDatasets:  listChildDatasets,
		renameDataset: st.RenameDataset,
	}
	if err := runMigrations(e, migrations); err != nil {
		slog.Error("migration failed", "error", err)
		os.Exit(1)
	}
}

func runMigrations(e *env, ms []migration) error {
	var pending []migration
	for _, m := range ms {
		ok, err := m.needed(e)
		if err != nil {
			return fmt.Errorf("checking %s: %w", m.name, err)
		}
		if ok {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	lockFile, err := lockState(e.stateDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	for _, m := range pending {
		slog.Info("running state migration", "migration", m.name)
		if err := m.run(e); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		slog.Info("completed state migration", "migration", m.name)
	}
	return nil
}

func lockState(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}
	return f, nil
}

// --- qualify-default-tenant: state.db v3->v4, tokens.db v2->v3, requests.db v1->v2 ---

func defaultTenantNeeded(e *env) (bool, error) {
	for _, db := range []struct {
		file string
		from int
	}{
		{"state.db", 3},
		{"tokens.db", 2},
		{"requests.db", 1},
	} {
		v, exists, err := dbVersion(filepath.Join(e.stateDir, db.file))
		if err != nil {
			return false, err
		}
		if exists && v == db.from {
			return true, nil
		}
	}
	if hasBareEntries(filepath.Join(e.stateDir, "credentials", conf.DefaultTenant, "box"), true) {
		return true, nil
	}
	if hasBareEntries(filepath.Join(e.stateDir, "disks"), true) {
		return true, nil
	}
	if hasBareLogs(filepath.Join(e.stateDir, "logs")) {
		return true, nil
	}
	if legacy, err := findLegacyUnits(e.unitsDir); err != nil {
		return false, err
	} else if len(legacy) > 0 {
		return true, nil
	}
	return false, nil
}

func migrateDefaultTenant(e *env) error {
	stopped, err := stopLegacyUnits(e)
	if err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "state.db"), 3, 4, migrateStateV3ToV4); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "tokens.db"), 2, 3, migrateGrantsV2ToV3); err != nil {
		return err
	}
	if err := migrateDB(filepath.Join(e.stateDir, "requests.db"), 1, 2, migrateRequestsV1ToV2); err != nil {
		return err
	}
	if err := migrateCredentials(e.stateDir); err != nil {
		return err
	}
	if err := migrateBoxes(e); err != nil {
		return err
	}
	if stopped {
		// Let cradle daemon's Sync() start cradle.target with the new units.
		_ = os.Remove(filepath.Join(e.runDir, "target-started"))
	}
	return nil
}

func dbVersion(path string) (version int, exists bool, err error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, true, err
	}
	defer db.Close()
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, true, err
	}
	return version, true, nil
}

func migrateDB(path string, from, to int, fn func(*sql.Tx) error) error {
	v, exists, err := dbVersion(path)
	if err != nil || !exists || v != from {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, to)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return tx.Commit()
}

func migrateStateV3ToV4(tx *sql.Tx) error {
	for _, q := range []string{
		`INSERT INTO objects (kind, name, tenant)
			SELECT kind, name || '.default', tenant FROM objects
			WHERE tenant = 'default' AND name NOT LIKE '%.%'`,
		`UPDATE settings SET name = name || '.default'
			WHERE name NOT LIKE '%.%'`,
		`DELETE FROM objects
			WHERE tenant = 'default' AND name NOT LIKE '%.%'`,
		`UPDATE exposed_ports SET box = box || '.default'
			WHERE box NOT LIKE '%.%'`,
		`UPDATE leases SET pool = pool || '.default'
			WHERE pool LIKE 'on-%' AND substr(pool, 4) NOT LIKE '%.%'`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	type leaseRow struct {
		pool   string
		number int
		owner  string
	}
	var updates []leaseRow
	if err := sqlite.Each(tx, `SELECT pool, number, owner FROM leases WHERE owner IS NOT NULL`, func(r *sql.Rows) error {
		var row leaseRow
		if err := r.Scan(&row.pool, &row.number, &row.owner); err != nil {
			return err
		}
		if next := qualifyLeaseOwner(row.owner); next != row.owner {
			row.owner = next
			updates = append(updates, row)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := tx.Exec(`UPDATE leases SET owner = ? WHERE pool = ? AND number = ?`, u.owner, u.pool, u.number); err != nil {
			return err
		}
	}
	return nil
}

func qualifyLeaseOwner(owner string) string {
	kind, rest, ok := strings.Cut(owner, "/")
	if !ok {
		return owner
	}
	if kind == lease.VIP {
		svc, name, ok := strings.Cut(rest, "/")
		if !ok || strings.Contains(svc, ".") {
			return owner
		}
		return kind + "/" + conf.FullName(svc, conf.DefaultTenant) + "/" + name
	}
	if strings.Contains(rest, ".") {
		return owner
	}
	return kind + "/" + conf.FullName(rest, conf.DefaultTenant)
}

func migrateGrantsV2ToV3(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE grants SET box = box || '.default'
		WHERE tenant = 'default' AND box != '' AND box NOT LIKE '%.%'`)
	return err
}

func migrateRequestsV1ToV2(tx *sql.Tx) error {
	for _, q := range []string{
		`UPDATE requests SET box = box || '.default' WHERE box NOT LIKE '%.%'`,
		`UPDATE requests SET network = network || '.default' WHERE network NOT LIKE '%.%'`,
		`UPDATE requests SET service = service || '.default' WHERE service NOT LIKE '%.%'`,
		`UPDATE approvals SET network = network || '.default' WHERE network NOT LIKE '%.%'`,
		`UPDATE approvals SET service = service || '.default' WHERE service NOT LIKE '%.%'`,
		`UPDATE approvals SET box = box || '.default' WHERE box NOT LIKE '%.%'`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func findLegacyUnits(unitsDir string) ([]string, error) {
	entries, err := os.ReadDir(unitsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if isLegacyUnit(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func isLegacyUnit(unitName string) bool {
	rest, ok := strings.CutPrefix(unitName, "cradle-")
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, ".service")
	if !ok {
		return false
	}
	kind, bare, ok := strings.Cut(rest, "@")
	if !ok || !conf.ValidName(bare) {
		return false
	}
	switch kind {
	case conf.KindBox, conf.KindNetwork, conf.KindService, conf.KindNetns, conf.KindAttach:
		return true
	}
	return false
}

func stopLegacyUnits(e *env) (bool, error) {
	legacy, err := findLegacyUnits(e.unitsDir)
	if err != nil || len(legacy) == 0 {
		return false, err
	}
	slog.Info("stopping legacy default-tenant units before migration", "units", legacy)
	if err := e.systemctl(append([]string{"stop"}, legacy...)...); err != nil &&
		e.systemctl(append([]string{"is-active", "--quiet"}, legacy...)...) == nil {
		return false, fmt.Errorf("stopping legacy units: %w", err)
	}
	return true, nil
}

func hasBareEntries(dir string, dirsOnly bool) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if (!dirsOnly || e.IsDir()) && conf.ValidName(e.Name()) {
			return true
		}
	}
	return false
}

func hasBareLogs(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".console.log"); ok && conf.ValidName(name) {
			return true
		}
	}
	return false
}

func migrateCredentials(stateDir string) error {
	dir := filepath.Join(stateDir, "credentials", conf.DefaultTenant, "box")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !conf.ValidName(e.Name()) {
			continue
		}
		to := filepath.Join(dir, conf.FullName(e.Name(), conf.DefaultTenant))
		if _, err := os.Stat(to); err == nil {
			continue
		}
		if err := os.Rename(filepath.Join(dir, e.Name()), to); err != nil {
			return err
		}
	}
	return nil
}

func migrateBoxes(e *env) error {
	datasets := map[string]bool{}
	if e.dataset != "" && e.listDatasets != nil {
		children, err := e.listDatasets(e.dataset)
		if err != nil {
			return err
		}
		for _, c := range children {
			datasets[c] = true
		}
	}
	seen := map[string]bool{}
	for name := range datasets {
		if conf.ValidName(name) {
			seen[name] = true
		}
	}
	disksDir := filepath.Join(e.stateDir, "disks")
	if entries, err := os.ReadDir(disksDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && conf.ValidName(entry.Name()) {
				seen[entry.Name()] = true
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		to := conf.FullName(name, conf.DefaultTenant)
		switch {
		case datasets[name] && !datasets[to]:
			if err := e.renameDataset(name, to); err != nil {
				return fmt.Errorf("migrating dataset %s to %s: %w", name, to, err)
			}
		case !datasets[name]:
			fromDir, toDir := filepath.Join(disksDir, name), filepath.Join(disksDir, to)
			if _, err := os.Stat(toDir); errors.Is(err, fs.ErrNotExist) {
				if _, err := os.Stat(fromDir); err == nil {
					if err := os.Rename(fromDir, toDir); err != nil {
						return err
					}
				}
			}
		}
		for _, rec := range []string{"image.json", "prev.json", "next.json"} {
			if err := updateBoxRecord(filepath.Join(disksDir, to, rec), name, to); err != nil {
				return err
			}
		}
	}
	return migrateLogs(e.stateDir)
}

func migrateLogs(stateDir string) error {
	logsDir := filepath.Join(stateDir, "logs")
	entries, err := os.ReadDir(logsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".console.log")
		if !ok || !conf.ValidName(name) {
			continue
		}
		to := filepath.Join(logsDir, conf.FullName(name, conf.DefaultTenant)+".console.log")
		if _, err := os.Stat(to); err == nil {
			continue
		}
		if err := os.Rename(filepath.Join(logsDir, e.Name()), to); err != nil {
			return err
		}
	}
	return nil
}

func updateBoxRecord(path, from, to string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var rec box.Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if rec.Name != from {
		return nil
	}
	rec.Name = to
	out, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func listChildDatasets(dataset string) ([]string, error) {
	out, err := exec.Command("zfs", "list", "-H", "-d", "1", "-o", "name", dataset).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "dataset does not exist") {
			return nil, nil
		}
		return nil, fmt.Errorf("zfs list %s: %w: %s", dataset, err, strings.TrimSpace(string(out)))
	}
	prefix := dataset + "/"
	var children []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if child, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok && child != "" {
			children = append(children, child)
		}
	}
	return children, nil
}
