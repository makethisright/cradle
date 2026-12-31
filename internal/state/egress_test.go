package state

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
)

func TestReplaceEgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	network := func(name string, settings ...conf.Setting) conf.Object {
		return conf.Object{Kind: conf.KindNetwork, Name: name, Settings: settings}
	}
	route := conf.Setting{Key: "Route", Value: "default service:direct"}
	audit, enforce := conf.Setting{Key: "Egress", Value: "audit"}, conf.Setting{Key: "Egress", Value: "enforce"}
	named := conf.Setting{Key: "Route", Value: "a.com service:direct"}
	if err := s.Tx(func(tx *sql.Tx) error {
		if err := addTenant(tx, "acme"); err != nil {
			return err
		}
		for _, o := range []conf.Object{
			network("audited.default", route, audit),
			network("strict.acme", named, route, enforce),
			network("plain.default", route),
			network("names.default", named, enforce),
			network("a-network-with-the-longest-name.default", route, audit),
			network("taken.default", route, audit),
			{Kind: conf.KindPortal, Name: "taken-egress.default"},
			{Kind: conf.KindBox, Name: "web.default", Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "audited"}}},
		} {
			if err := saveObject(tx, o); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	for i := range 2 { // the second time, there is nothing to replace
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		gotTenants, gotEnforce := s.MigratedEgress()
		if i == 0 {
			wantTenants := []string{"acme", conf.DefaultTenant}
			wantEnforce := []string{conf.FullName("names", conf.DefaultTenant), "strict.acme"}
			if !slices.Equal(gotTenants, wantTenants) || !slices.Equal(gotEnforce, wantEnforce) {
				t.Errorf("MigratedEgress() = (%v, %v), want (%v, %v)", gotTenants, gotEnforce, wantTenants, wantEnforce)
			}
		} else if len(gotTenants) != 0 || len(gotEnforce) != 0 {
			t.Errorf("second Open MigratedEgress() = (%v, %v), want empty", gotTenants, gotEnforce)
		}
		st := load(t, s)
		if len(st.Problems) > 0 {
			t.Errorf("problems: %v", st.Problems)
		}
		if len(st.Config.Portals) != 5 || st.Config.Boxes["web.default"] == nil {
			t.Errorf("portals %v, boxes %v", st.Config.Portals, st.Config.Boxes)
		}
		for name, want := range map[string]struct{ portal, mode, exit string }{
			"audited.default": {"audited-egress.default", conf.Audit, "direct.default"},
			"strict.acme":     {"strict-egress.acme", conf.Enforce, "direct.acme"},
			"a-network-with-the-longest-name.default": {"a-network-with-the-l-egress.default", conf.Audit, "direct.default"},
			"taken.default": {"taken-egress-2.default", conf.Audit, "direct.default"},
			"plain.default": {},
			"names.default": {},
		} {
			var got string
			for _, r := range st.Config.Networks[name].Routes {
				if r.IsPortal() {
					got = r.Target
				}
			}
			if got != want.portal {
				t.Errorf("%s has portal %q, want %q", name, got, want.portal)
			} else if p := st.Config.Portals[got]; got != "" && (p.Mode != want.mode || p.Exit() != want.exit) {
				t.Errorf("%s: %+v", name, p)
			}
		}
		s.Close()
	}
}
