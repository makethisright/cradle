// Command cradle-migrate upgrades the state of an older cradle. It runs before
// each start of the daemon, and does nothing if no migration is needed.
package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/units"
)

type migration struct {
	name   string
	needed func(*env) (bool, error)
	// run can be repeated after it failed or was killed, until needed says no.
	run func(*env) error
}

// migrations run in order. Each one has a file of its own.
var migrations = []migration{
	{"qualify-default-tenant", qualifyNeeded, qualify},
}

// env is the host that is migrated.
type env struct {
	stateDir string
	dataset  string // $CRADLE_ZFS
	unitsDir string
	runDir   string

	systemctl units.Systemctl
	states    func(units ...string) ([]string, error)
	// startLater starts units once cradle.service is up.
	startLater func(units ...string) error
	zfs        zfs
}

func main() {
	applog.Setup()
	e := &env{
		stateDir: "/var/lib/cradle", dataset: os.Getenv("CRADLE_ZFS"), unitsDir: units.Dir, runDir: run.Dir,
		systemctl: units.Real, states: units.States, startLater: startLater, zfs: hostZFS{},
	}
	if err := migrate(e, migrations); err != nil {
		slog.Error("migration failed", "error", err)
		os.Exit(1)
	}
}

func migrate(e *env, ms []migration) error {
	var lockFile *os.File
	for _, m := range ms {
		needed, err := m.needed(e)
		if err != nil {
			return fmt.Errorf("%s: %w", m.name, err)
		}
		if !needed {
			continue
		}
		if lockFile == nil {
			if lockFile, err = lock(e.stateDir); err != nil {
				return err
			}
			defer lockFile.Close()
		}
		slog.Info("migrating", "migration", m.name)
		if err := m.run(e); err != nil {
			return fmt.Errorf("%s: %w", m.name, err)
		}
		slog.Info("migrated", "migration", m.name)
	}
	return nil
}

// lock takes the daemon's lock.
func lock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is in use by a cradle daemon", dir)
	}
	return f, nil
}

func startLater(units ...string) error {
	return sh.Run("systemd-run", append([]string{"--no-block", "--collect", "--property=After=cradle.service", "systemctl", "start"}, units...)...)
}

// openDB opens the database at path. It is nil if there is none.
func openDB(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	// Not read-only, which fails if a transaction was cut off by a crash.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// hasVersion reports whether there is a database at path with that version.
func hasVersion(path string, version int) (bool, error) {
	db, err := openDB(path)
	if db == nil || err != nil {
		return false, err
	}
	defer db.Close()
	var have int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&have); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return have == version, nil
}

// migrateDB runs fn on the database at path if it has version from, and makes
// that from+1.
func migrateDB(path string, from int, fn func(*sql.Tx) error) error {
	if ok, err := hasVersion(path, from); !ok || err != nil {
		return err
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, from+1)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return tx.Commit()
}

func execAll(tx *sql.Tx, queries ...string) error {
	for _, q := range queries {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
