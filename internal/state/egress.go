package state

import (
	"database/sql"
	"fmt"
	"log/slog"
	"slices"

	"github.com/makethisright/cradle/internal/conf"
)

// replaceEgress gives each network with the Egress= of an older cradle a portal
// with that mode on its default route.
func replaceEgress(tx *sql.Tx) error {
	objs, err := objects(tx)
	if err != nil {
		return err
	}
	for _, network := range objs {
		egress := network.Get("Egress")
		if network.Kind != conf.KindNetwork || len(egress) == 0 {
			continue
		}
		network.Set("Egress")
		routes := network.Routes()
		if i := slices.IndexFunc(routes, func(r conf.Route) bool { return r.Name == "" && r.IsService() }); i >= 0 {
			mode := conf.Enforce
			if egress[0] == conf.Audit {
				mode = conf.Audit
			}
			portal := conf.Object{Kind: conf.KindPortal, Name: freePortal(objs, network.Name), Settings: []conf.Setting{{Key: "Mode", Value: mode}}}
			if err := portal.Attach(conf.KindService+":"+conf.NameOf(routes[i].Target), []string{conf.DefaultRoute}, false); err != nil {
				return err
			}
			if err := network.Attach(conf.KindPortal+":"+conf.NameOf(portal.Name), []string{conf.DefaultRoute}, true); err != nil {
				return err
			}
			if err := saveObject(tx, portal); err != nil {
				return err
			}
			objs = append(objs, portal)
			slog.Warn("replaced Egress= with a portal; one that enforces refuses every domain until it is allowed",
				"network", network.Name, "portal", portal.Name, "mode", mode)
		}
		if err := saveObject(tx, network); err != nil {
			return err
		}
	}
	return nil
}

// freePortal is a full name for network's portal that no portal in objs has.
func freePortal(objs []conf.Object, network string) string {
	base := conf.NameOf(network)
	base = base[:min(len(base), 20)] + "-egress"
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		full := conf.FullName(name, conf.TenantOf(network))
		if !slices.ContainsFunc(objs, func(o conf.Object) bool { return o.Kind == conf.KindPortal && o.Name == full }) {
			return full
		}
	}
}
