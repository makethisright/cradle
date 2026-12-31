package objects

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

func testObjects(t *testing.T) *Objects {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Objects{
		State: st, Run: &run.Runner{State: dir, Dir: filepath.Join(dir, "run")},
		Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
}

func lab(st *core.State) bool { return slices.Contains(st.Tenants, "lab") }

// Every Check runs before any Remove, and both before the change is saved. If
// one fails, nothing is saved.
func TestObservers(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		fail  string
		saved bool
		want  []string
	}{
		{"nothing", true, []string{"check 1", "check 2", "remove 1", "remove 2", "changed 1", "changed 2"}},
		{"check 2", false, []string{"check 1", "check 2"}},
		{"remove 1", false, []string{"check 1", "check 2", "remove 1"}},
		{"changed 1", true, []string{"check 1", "check 2", "remove 1", "remove 2", "changed 1", "changed 2"}},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			o := testObjects(t)
			var calls []string
			step := func(name string, saved bool) func(*core.Event) error {
				return func(e *core.Event) error {
					calls = append(calls, name)
					if st, err := o.Load(); err != nil || lab(st) != saved || lab(e.Before) || !lab(e.After) {
						t.Errorf("%s: %+v, %v, event %+v", name, st, err, e)
					}
					if name == tc.fail {
						return boom
					}
					return nil
				}
			}
			for _, n := range []string{" 1", " 2"} {
				o.Observe(core.Observer{Check: step("check"+n, false), Remove: step("remove"+n, false), Changed: step("changed"+n, true)})
			}
			st, err := o.Apply(core.Change{AddTenants: []string{"lab"}})
			fails := tc.fail != "nothing"
			if errors.Is(err, boom) != fails || (st != nil) != tc.saved || errors.Is(err, core.ErrNotApplied) != (fails && tc.saved) {
				t.Errorf("%+v, %v", st, err)
			}
			if st, err := o.Load(); err != nil || lab(st) != tc.saved {
				t.Errorf("saved %+v, %v", st, err)
			}
			if !slices.Equal(calls, tc.want) {
				t.Errorf("calls %q, want %q", calls, tc.want)
			}
		})
	}
}

// Update asks again for its change if another one comes between.
func TestUpdate(t *testing.T) {
	o := testObjects(t)
	tries := 0
	before, after, err := core.Update(o, func(st *core.State) (core.Change, error) {
		if tries++; tries == 1 {
			if _, err := o.Apply(core.Change{AddTenants: []string{"lab"}}); err != nil {
				t.Fatal(err)
			}
		}
		return core.Change{Put: []conf.Object{{Kind: conf.KindNetwork, Name: "dev.default"}}}, nil
	})
	if err != nil || tries != 2 || !lab(before) || after.Config.Networks["dev.default"] == nil {
		t.Errorf("%d tries, %+v, %+v, %v", tries, before, after, err)
	}
}

func TestSyncRestartsPrePortalEgress(t *testing.T) {
	o := testObjects(t)
	var calls []string
	o.Systemctl = func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}
	if _, err := o.Apply(core.Change{
		AddTenants: []string{"acme"},
		Put: []conf.Object{{
			Kind:     conf.KindNetwork,
			Name:     "dev.acme",
			Settings: []conf.Setting{{Key: "Route", Value: "default service:direct"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-portal cradle-egress@acme.service lacking NetworkNamespacePath=.
	if err := os.WriteFile(filepath.Join(o.Units, units.Name("egress", "acme")), []byte("[Service]\nExecStart=/bin/cradle egress acme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(o.Run.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"acme.router.json", "target-started"} {
		if err := os.WriteFile(filepath.Join(o.Run.Dir, f), []byte("[]"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	calls = nil
	if err := o.Sync(); err != nil {
		t.Fatal(err)
	}
	if want := "restart --no-block cradle-router@acme.service"; !slices.Contains(calls, want) {
		t.Errorf("first Sync calls = %q, want %q", calls, want)
	}

	calls = nil
	if err := o.Sync(); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "restart ") {
			t.Errorf("second Sync unexpectedly restarted: %q", calls)
		}
	}
}

func TestSyncRestartsMigratedEnforce(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO tenants (name) VALUES ('acme')`,
			`INSERT INTO objects (kind, name, tenant) VALUES
				('network', 'strict.acme', 'acme'),
				('network', 'audited.acme', 'acme'),
				('box', 'running.acme', 'acme'),
				('box', 'stopped.acme', 'acme'),
				('box', 'other.acme', 'acme')`,
			`INSERT INTO settings (kind, name, position, key, value) VALUES
				('network', 'strict.acme', 0, 'Route', 'default service:direct'),
				('network', 'strict.acme', 1, 'Egress', 'enforce'),
				('network', 'audited.acme', 0, 'Route', 'default service:direct'),
				('network', 'audited.acme', 1, 'Egress', 'audit'),
				('box', 'running.acme', 0, 'Image', 'i'),
				('box', 'running.acme', 1, 'Network', 'strict'),
				('box', 'stopped.acme', 0, 'Image', 'i'),
				('box', 'stopped.acme', 1, 'Network', 'strict'),
				('box', 'other.acme', 0, 'Image', 'i'),
				('box', 'other.acme', 1, 'Network', 'audited')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st, err = state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	var calls []string
	o := &Objects{
		State: st, Run: &run.Runner{State: dir, Dir: filepath.Join(dir, "run")},
		Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		},
	}
	if err := os.MkdirAll(o.Run.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"acme.router.json", "running.acme.box.json", "other.acme.box.json", "target-started"} {
		if err := os.WriteFile(filepath.Join(o.Run.Dir, f), []byte("[]"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := o.Sync(); err != nil {
		t.Fatal(err)
	}
	want := "restart --no-block cradle-router@acme.service cradle-box@running.acme.service"
	if !slices.Contains(calls, want) {
		t.Errorf("first Sync calls = %q, want %q", calls, want)
	}

	calls = nil
	if err := o.Sync(); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "restart ") {
			t.Errorf("second Sync unexpectedly restarted: %q", calls)
		}
	}
}
