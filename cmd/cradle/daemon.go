package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/egress"
	"github.com/makethisright/cradle/internal/export"
	"github.com/makethisright/cradle/internal/mcp"
	"github.com/makethisright/cradle/internal/metrics"
	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/panel"
	"github.com/makethisright/cradle/internal/portal"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/server"
	"github.com/makethisright/cradle/internal/serviceweb"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
	"github.com/makethisright/cradle/internal/version"
)

// linkDir has the socket of each endpoint, <name>.sock.
const linkDir = "/run/cradle/links"

type daemonOptions struct {
	Socket      string // of the API
	Dataset     string // the ZFS dataset for disks
	Group       string // of the API socket
	Endpoints   []proxyplugin.Endpoint
	LinkGroups  map[string]string // of the endpoints' sockets, by endpoint
	Pages       string            // the endpoint with the pages
	MetricsAddr string            // optional Prometheus /metrics listen address
}

// daemonCore is the daemon without its plugins.
func daemonCore() fx.Option {
	return fx.Options(
		fx.Provide(openState, newRunner, newObjects, newBoxes, newServer, func() synced { return make(synced) }),
		fx.Provide(
			func(o *objects.Objects) core.Objects { return o },
			func(o *objects.Objects) core.Services { return o },
			func(b *boxes.Boxes) core.Boxes { return b },
			func(o core.Objects) core.Firewall { return &firewall.Firewall{Objects: o} },
		),
		fx.Invoke(serveAPI, followBoxes, runPlugins, func(o *objects.Objects, rn *run.Runner) {
			o.Observe(pullImages(rn.PullImage))
		}),
	)
}

// pullImages pulls each newly added box's image in the background. If a pull
// fails, the box's first start retries it and reports the error.
func pullImages(pull func(*conf.Box) error) core.Observer {
	return core.Observer{Changed: func(ev *core.Event) error {
		for name, b := range ev.After.Config.Boxes {
			if ev.Before.Config.Boxes[name] != nil {
				continue
			}
			go func() {
				if err := pull(b); err != nil {
					slog.Warn("background image pull failed", "box", name, "error", err)
				}
			}()
		}
		return nil
	}}
}

// daemonPlugins are the features that the daemon also runs without.
func daemonPlugins() []fx.Option {
	return []fx.Option{
		fx.Options(
			fx.Provide(func() credential.Store { return credential.Store{Dir: filepath.Join(stateDir, "credentials")} }, credential.New, func(p *credential.Plugin) panel.Credentials { return p }),
			plugin(func(p *credential.Plugin) *credential.Plugin { return p }, fx.As(new(export.Part))),
		),
		fx.Options(
			fx.Provide(newSecrets, func(p *secret.Plugin) panel.Secrets { return p }),
			plugin(func(p *secret.Plugin) *secret.Plugin { return p }),
		),
		fx.Options(fx.Provide(openPortals, newPortals, func(p *portal.Plugin) core.Portals { return p }), plugin(func(p *portal.Plugin) *portal.Plugin { return p })),
		plugin(metrics.New),
		fx.Invoke(serveMetrics),
		fx.Options(
			fx.Provide(openGrants, newProxy, func(p *proxyplugin.Plugin) (mcp.Approvers, panel.Admins, serviceweb.Openers) { return p, p, p }),
			plugin(func(p *proxyplugin.Plugin) *proxyplugin.Plugin { return p }),
			fx.Invoke(serveLinks),
		),
		fx.Options(fx.Provide(openRequests), plugin(newMCP)),
		plugin(newPanel),
		plugin(newServiceWeb),
		plugin(newExport),
	}
}

// plugin adds what constructor returns to the group of the daemon's plugins, and
// also to the groups of that name for other types.
func plugin(constructor any, also ...fx.Annotation) fx.Option {
	return fx.Provide(fx.Annotate(constructor, append(also, fx.As(new(core.Plugin)), fx.ResultTags(`group:"plugins"`))...))
}

// daemon owns the state directory: it serves the API on the unix socket, and
// what the proxies get on those of the endpoints (see package link).
func daemon(o daemonOptions) error {
	if o.Dataset == "" {
		return errNoDataset
	}
	applog.Setup()
	if err := pages.LoadDefault(); err != nil {
		return fmt.Errorf("loading pages: %w", err)
	}
	lockFile, err := lock(stateDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	slog.Info("cradle daemon starting", "version", version.String(), "state_dir", stateDir, "socket", o.Socket)

	var objs *objects.Objects
	var rn *run.Runner
	var done synced
	app := fx.New(
		fx.WithLogger(func() fxevent.Logger {
			l := &fxevent.SlogLogger{Logger: slog.Default()}
			l.UseLogLevel(slog.LevelDebug)
			l.UseErrorLevel(slog.LevelDebug) // Err, Start and Stop return them
			return l
		}),
		fx.Supply(o), daemonCore(), fx.Options(daemonPlugins()...), fx.Populate(&objs, &rn, &done),
	)
	if err := app.Err(); err != nil {
		return dig.RootCause(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), app.StartTimeout())
	defer cancel()
	if err := app.Start(ctx); err != nil {
		return err
	}
	stopped := app.Wait()

	if err := objs.Sync(); err != nil {
		// What runs is still served, and the next change tries again.
		slog.Error("updating the units", "error", err)
	}
	if err := ready(); err != nil {
		return err
	}
	close(done)

	// Boxes are their units' business; they outlive the daemon. A box waiting
	// for its disks to be prepared will retry with the next daemon.
	sig := <-stopped
	slog.Info("exiting", "signal", sig.Signal)
	rn.Close()
	ctx, cancel = context.WithTimeout(context.Background(), app.StopTimeout())
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		return err
	}
	if sig.ExitCode != 0 {
		return errors.New("the daemon failed")
	}
	return nil
}

// Nothing closes the databases before the process ends, because requests and
// plugins can still use them.

func openState() (*state.Store, error) {
	return state.Open(filepath.Join(stateDir, "state.db"), serviceTypes...)
}

func openGrants() (*grants.Store, error) { return grants.Open(filepath.Join(stateDir, "tokens.db")) }

func openRequests() (*mcp.Store, error) {
	return mcp.OpenStore(filepath.Join(stateDir, "requests.db"))
}

func openPortals() (*portal.Store, error) {
	return portal.OpenStore(filepath.Join(stateDir, "portals.db"))
}

func newPortals(st *portal.Store, objs *objects.Objects) *portal.Plugin {
	p := portal.New(portal.Options{
		Store:   st,
		Objects: objs,
		Node:    env("CRADLE_NODE", portal.DefaultNode),
	})
	objs.PortalRules = func() (map[string]dns.PortalRules, error) {
		byPortal, err := st.RulesByPortal("")
		if err != nil {
			return nil, err
		}
		out := make(map[string]dns.PortalRules, len(byPortal))
		for name, r := range byPortal {
			out[name] = dns.PortalRules{Allow: r.Allow, Deny: r.Deny}
		}
		return out, nil
	}
	p.SetHooks(portalHooks(st, objs, egress.TenantCtrlSocket))
	return p
}

// portalHooks connects the portals to each tenant's cradle-egress@, whose
// control socket is at socket(tenant).
func portalHooks(st *portal.Store, objs *objects.Objects, socket func(tenant string) string) (portal.SyncFunc, portal.DrainFunc) {
	node := env("CRADLE_NODE", portal.DefaultNode)
	sync := func(ctx context.Context, tenant string) error {
		if err := objs.WriteZones(); err != nil {
			return err
		}
		cur, err := objs.Load()
		if err != nil {
			return err
		}
		var errs []error
		for name := range cur.Config.Portals {
			if conf.TenantOf(name) != tenant {
				continue
			}
			pairs, err := st.ActiveAllowedIPs(name, node)
			if err != nil {
				return err
			}
			err = egress.Sync(ctx, socket(tenant), name, pairs)
			if errors.Is(err, egress.ErrNotRunning) {
				return nil
			}
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}
	drain := func(ctx context.Context, tenant, ack string) (portal.DrainBatch, error) {
		return egress.Drain(ctx, socket(tenant), ack)
	}
	return sync, drain
}

type portalScraper struct {
	objs  core.Objects
	store *portal.Store
	node  string
}

func (s portalScraper) ScrapePortals(ctx context.Context) ([]metrics.PortalPromMetrics, error) {
	st, err := s.objs.Load()
	if err != nil {
		return nil, err
	}
	rulesByPortal, err := s.store.RulesByPortal("")
	if err != nil {
		return nil, err
	}
	tenantSnaps := map[string]egress.MetricsSnapshot{}
	for _, tenant := range st.Config.RouterTenants() {
		if snap, err := egress.ScrapeMetrics(ctx, egress.TenantCtrlSocket(tenant)); err == nil {
			tenantSnaps[tenant] = snap
		}
	}
	var out []metrics.PortalPromMetrics
	for name := range st.Config.Portals {
		tenant := conf.TenantOf(name)
		r := rulesByPortal[name]
		pm := tenantSnaps[tenant].Portals[name]
		out = append(out, metrics.PortalPromMetrics{
			Tenant:             tenant,
			Portal:             conf.NameOf(name),
			Node:               s.node,
			AllowRules:         len(r.Allow),
			DenyRules:          len(r.Deny),
			Lookups:            pm.Lookups,
			UnresolvedPackets:  pm.UnresolvedPackets,
			CardinalityDropped: pm.CardinalityDropped,
			DNSDurationBuckets: egress.DNSDurationBuckets,
			DNSDurationCounts:  pm.DNSDurationCounts,
			DNSDurationSum:     pm.DNSDurationSum,
			DNSDurationTotal:   pm.DNSDurationTotal,
		})
	}
	return out, nil
}

type metricsIn struct {
	fx.In

	LC      fx.Lifecycle
	Options daemonOptions
	Objects core.Objects
	Boxes   core.Boxes
	Portals *portal.Store `optional:"true"`
}

func serveMetrics(in metricsIn) error {
	if in.Options.MetricsAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", in.Options.MetricsAddr)
	if err != nil {
		return fmt.Errorf("metrics listen %s: %w", in.Options.MetricsAddr, err)
	}
	node := env("CRADLE_NODE", portal.DefaultNode)
	var scraper metrics.PortalMetricSource
	if in.Portals != nil {
		scraper = portalScraper{objs: in.Objects, store: in.Portals, node: node}
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics.PrometheusHandler(in.Boxes, scraper, node))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	in.LC.Append(fx.Hook{
		OnStart: func(context.Context) error {
			go func() {
				if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Error("metrics server", "error", err)
				}
			}()
			slog.Info("serving prometheus metrics", "addr", in.Options.MetricsAddr)
			return nil
		},
		OnStop: func(ctx context.Context) error { return srv.Shutdown(ctx) },
	})
	return nil
}

func newSecrets(objs core.Objects, services core.Services) *secret.Plugin {
	return secret.New(secret.Store{Dir: conf.SecretsDir}, objs, services, serviceTypes...)
}

func newRunner(o daemonOptions) (*run.Runner, error) {
	rt, err := newRuntime(stateDir)
	if err != nil {
		return nil, err
	}
	return &run.Runner{
		Dir: run.Dir, State: stateDir, Dataset: o.Dataset, Runtime: rt,
		Unpacks: make(chan struct{}, 2),
	}, nil
}

func newObjects(st *state.Store, rn *run.Runner) (*objects.Objects, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &objects.Objects{
		State: st, Run: rn, Units: units.Dir, Zones: dns.Dir, Systemctl: units.Real, States: units.States,
		// Not self: the Nix package wraps cradle, for its PATH.
		Cradle: filepath.Join(filepath.Dir(self), "cradle"),
	}, nil
}

func newBoxes(objs *objects.Objects, rn *run.Runner) *boxes.Boxes {
	return &boxes.Boxes{Objects: objs, Run: rn, Systemctl: units.Real}
}

type serverIn struct {
	fx.In

	Objects *objects.Objects
	Boxes   *boxes.Boxes
	Run     *run.Runner
	Plugins []core.Plugin `group:"plugins"`
}

func newServer(in serverIn) *server.Server {
	return &server.Server{Objects: in.Objects, Boxes: in.Boxes, Plugins: in.Plugins, Run: in.Run}
}

type proxyIn struct {
	fx.In

	Options  daemonOptions
	Objects  core.Objects
	Firewall core.Firewall
	Boxes    core.Boxes
	Grants   *grants.Store
}

func newProxy(in proxyIn) (*proxyplugin.Plugin, error) {
	return proxyplugin.New(proxyplugin.Options{
		Endpoints: in.Options.Endpoints, Pages: in.Options.Pages,
		Homes: map[string]string{auth.Approve: mcp.RequestsPath, auth.Admin: panel.Path},
	}, in.Objects, in.Firewall, in.Boxes, in.Grants)
}

type mcpIn struct {
	fx.In

	Store     *mcp.Store
	Objects   core.Objects
	Firewall  core.Firewall
	Boxes     core.Boxes
	Approvers mcp.Approvers `optional:"true"`
}

func newMCP(in mcpIn) *mcp.Plugin {
	return mcp.New(in.Store, in.Objects, in.Firewall, in.Boxes, in.Approvers)
}

type panelIn struct {
	fx.In

	Objects  core.Objects
	Firewall core.Firewall
	Services core.Services
	Boxes    core.Boxes
	Portals  core.Portals      `optional:"true"`
	Admins   panel.Admins      `optional:"true"`
	Secrets  panel.Secrets     `optional:"true"`
	Creds    panel.Credentials `optional:"true"`
}

func newPanel(in panelIn) *panel.Plugin {
	p := panel.New(in.Objects, in.Firewall, in.Services, in.Boxes, in.Admins, in.Secrets, in.Creds, serviceTypes...).
		WithPortals(in.Portals)
	if fsys := pages.PanelFS(); fsys != nil {
		p.WithFiles(fsys)
	}
	return p
}

type serviceWebIn struct {
	fx.In

	Objects core.Objects
	Openers serviceweb.Openers `optional:"true"`
}

func newServiceWeb(in serviceWebIn) *serviceweb.Plugin {
	return serviceweb.New(in.Objects, in.Openers)
}

type exportIn struct {
	fx.In

	Options daemonOptions
	Objects core.Objects
	Boxes   core.Boxes
	Parts   []export.Part `group:"plugins"`
}

func newExport(in exportIn) *export.Plugin {
	var endpoint string
	if len(in.Options.Endpoints) > 0 {
		endpoint = in.Options.Endpoints[0].Name
	}
	return export.New(in.Objects, in.Boxes, in.Parts, endpoint)
}

func serveAPI(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, s *server.Server) {
	api, _ := s.Handlers()
	hs := &http.Server{Handler: api, ConnContext: server.ConnContext}
	serveUnix(lc, sh, o.Socket, o.Group, func(ln *net.UnixListener) error { return hs.Serve(ln) })
}

// serveLinks serves what the proxies get, on a socket for each endpoint.
func serveLinks(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, p *proxyplugin.Plugin, s *server.Server) error {
	_, pages := s.Handlers()
	sources := p.Sources(pages)
	for name := range o.LinkGroups {
		if sources[name] == nil {
			return fmt.Errorf("--link-group %s: no such endpoint", name)
		}
	}
	for name, src := range sources {
		serveUnix(lc, sh, filepath.Join(linkDir, name+".sock"), o.LinkGroups[name], func(ln *net.UnixListener) error {
			return link.Serve(ln, src)
		})
	}
	return nil
}

// serveUnix has serve answer on a unix socket while the daemon runs. The daemon
// ends if serve does.
func serveUnix(lc fx.Lifecycle, sh fx.Shutdowner, path, group string, serve func(*net.UnixListener) error) {
	var ln *net.UnixListener
	lc.Append(fx.StartStopHook(func() (err error) {
		if ln, err = listenUnix(path, group); err != nil {
			return err
		}
		slog.Info("listening", "socket", path)
		go func() {
			if err := serve(ln); !errors.Is(err, net.ErrClosed) {
				slog.Error("serving", "socket", path, "error", err)
				sh.Shutdown(fx.ExitCode(1))
			}
		}()
		return nil
	}, func() error { return ln.Close() }))
}

// followBoxes learns what the boxes do, and keeps their files up to date.
func followBoxes(lc fx.Lifecycle, rn *run.Runner, b *boxes.Boxes) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		go func() {
			if err := rn.Supervised(b.Recovered); err != nil {
				slog.Error("asking supervisors", "error", err)
			}
		}()
		every(ctx, 5*time.Second, b.SyncFiles)
	}, cancel))
}

type pluginsIn struct {
	fx.In

	Plugins []core.Plugin `group:"plugins"`
	Synced  synced
}

// synced is closed once the units are up to date and systemd knows that the
// daemon is ready. Plugins only run then: a change that they make can wait for
// units that start after the daemon.
type synced chan struct{}

func runPlugins(lc fx.Lifecycle, in pluginsIn) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		for _, p := range in.Plugins {
			go func() {
				select {
				case <-in.Synced:
				case <-ctx.Done():
					return
				}
				if err := p.Run(ctx); err != nil {
					slog.Error("a plugin stopped", "plugin", fmt.Sprintf("%T", p), "error", err)
				}
			}()
		}
	}, cancel))
}
