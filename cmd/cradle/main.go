// Command cradle is the daemon (`cradle daemon`), which owns the state
// directory, and the CLI, which talks to the daemon over a unix socket. The
// proxy is cradle-proxy.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/client"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/egress"
	"github.com/makethisright/cradle/internal/helper"
	"github.com/makethisright/cradle/internal/mapping"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/runtime/cloudhypervisor"
	"github.com/makethisright/cradle/internal/version"
)

type exitCodeError int

func (e exitCodeError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// usageError marks an invalid argument or usage error (exit code 2).
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func usageErr(err error) error { return usageError{err: err} }

func main() {
	log.SetFlags(0)
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	root := rootCmd()
	root.SetArgs(fallbackBox(root, args))
	cmd, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	if code, ok := errors.AsType[exitCodeError](err); ok {
		return int(code)
	}
	fmt.Fprintln(os.Stderr, "cradle:", err)
	var ue usageError
	if cmd == nil || !cmd.SilenceUsage || errors.As(err, &ue) {
		return 2
	}
	return 1
}

// fallbackBox rewrites an unknown top-level command to `box <cmd> ...` when
// <cmd> matches a subcommand or alias of `cradle box`, including after `help`
// and shell completion commands once the command word is complete.
func fallbackBox(root *cobra.Command, args []string) []string {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return args
	}
	switch args[0] {
	case "help":
		if len(args) > 1 {
			return append([]string{"help"}, fallbackBox(root, args[1:])...)
		}
		return args
	case cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		if len(args) >= 3 {
			return append([]string{args[0]}, fallbackBox(root, args[1:])...)
		}
		return args
	case "completion":
		return args
	}
	if strings.HasPrefix(args[0], "__") {
		return args
	}
	if cmd, _, err := root.Find([]string{args[0]}); err == nil && cmd != root {
		return args
	}
	for _, c := range root.Commands() {
		if c.Name() != "box" {
			continue
		}
		if sub, _, err := c.Find([]string{args[0]}); err == nil && sub != nil && sub != c {
			return append([]string{"box"}, args...)
		}
	}
	return args
}

// groupCmd is a parent command that prints help with no arguments (or "help")
// and exits 2 on unknown subcommands.
func groupCmd(use, groupID, short string) *cobra.Command {
	return &cobra.Command{
		Use:     use,
		GroupID: groupID,
		Short:   short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || (len(args) == 1 && args[0] == "help") {
				return nil
			}
			return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "cradle",
		Version: version.String(),
		Short:   "Disk-backed VMs under Cloud Hypervisor, behind a closed-by-default proxy",
		Long: `Disk-backed VMs under Cloud Hypervisor, behind a closed-by-default proxy.

A box is in one network, and its network's routes say what it can reach:
  cradle network create dev
  cradle attach dev direct
  cradle box create web --network dev --start

The CLI talks to the daemon on $CRADLE_SOCKET (default: /run/cradle/cradle.sock).
The daemon keeps state in /var/lib/cradle, and box disks as zvols
under the ZFS dataset $CRADLE_ZFS (e.g. rpool/cradle).`,
		SilenceErrors: true,
		// Arguments and flags are checked before this runs: past it, an
		// error is the command's own, not a reason to print its usage.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.ValidateFlagGroups(); err != nil {
				return usageErr(err)
			}
			cmd.SilenceUsage = true
			return checkContext(cmd)
		},
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.Flags().BoolP("version", "V", false, "Print the release and commit")
	root.AddGroup(
		&cobra.Group{ID: "box", Title: "Boxes:"},
		&cobra.Group{ID: "network", Title: "Networks and services:"},
		&cobra.Group{ID: "access", Title: "Access:"},
		&cobra.Group{ID: "host", Title: "Run by the host's units:"},
	)
	root.AddCommand(boxCmd(), routeCmd(), pruneCmd())
	root.AddCommand(objectCmds()...)
	root.AddCommand(contextCmd())
	root.AddCommand(tokenCmd(), grantCmd(), credentialCmd(), secretCmd(), requestCmd())
	root.AddCommand(hostCmds()...)
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the release and commit",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Println(version.String()) },
	})
	return root
}

// hostCmds are what the host's units run, and the daemon itself.
func hostCmds() []*cobra.Command {
	var d daemonOptions
	var endpoints []string
	daemonCmd := &cobra.Command{
		Use:     "daemon",
		GroupID: "host",
		Short:   "Serve the API and write the units",
		Long: `Serves the API on $CRADLE_SOCKET. Writes the units of every box, network and
service to /run/systemd/system.

Exposed ports are served at endpoints. Each has a cradle-proxy, which gets the
endpoint's ports, grants and connections to boxes on
` + linkDir + `/<name>.sock.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			d.Socket, d.Dataset = env("CRADLE_SOCKET", api.DefaultSocket), os.Getenv("CRADLE_ZFS")
			for _, s := range endpoints {
				e, err := proxyplugin.ParseEndpoint(s)
				if err != nil {
					return usageErr(err)
				}
				d.Endpoints = append(d.Endpoints, e)
			}
			return daemon(d)
		},
	}
	f := daemonCmd.Flags()
	f.StringVar(&d.Group, "group", "", "Allow this group to use the API socket, like the docker group (default: root only)")
	f.StringArrayVar(&endpoints, "endpoint", nil, "Serve exposed ports at <name>=https://<domain>[:<port>]; box b's port p answers at p.b.<domain> (repeatable; first is default)")
	f.StringToStringVar(&d.LinkGroups, "link-group", nil, "Allow a group, that of the endpoint's proxy, to use its socket, as <endpoint>=<group> (repeatable; default: root only)")
	f.StringVar(&d.Pages, "pages", "", "Endpoint serving the approval page and admin panel on its root domain (default: none)")
	f.StringVar(&d.MetricsAddr, "metrics-addr", "", "Listen address for Prometheus /metrics, such as 127.0.0.1:9100 (default: disabled)")

	return []*cobra.Command{daemonCmd, {
		Use:     "run (start|stop|reload) <kind> <name>",
		GroupID: "host",
		Short:   "Start or stop one object; run by the units the daemon writes",
		Long:    "Starts or stops one object, or gives a running router its new routes. A box runs in the foreground.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && !slices.Contains([]string{"start", "stop", "reload"}, args[0]) {
				return fmt.Errorf("unknown verb %q for %q (to run a command in a box, use cradle box run)", args[0], cmd.CommandPath())
			}
			return cobra.ExactArgs(3)(cmd, args)
		},
		ValidArgs: []string{"start", "stop", "reload"},
		RunE:      func(_ *cobra.Command, args []string) error { return runUnit(args) },
	}, {
		Use:     "dns <tenant>",
		GroupID: "host",
		Short:   "Serve a tenant's resolver; run by cradle-dns@.service",
		Args:    cobra.ExactArgs(1),
		RunE:    func(_ *cobra.Command, args []string) error { return serveDNS(args[0]) },
	}, {
		Use:     "map <tenant> <socket>",
		GroupID: "host",
		Short:   "Set where virtual IPs lead, for the tenant's resolver; run by cradle-map@.service",
		Args:    cobra.ExactArgs(2),
		RunE:    func(_ *cobra.Command, args []string) error { return serveMap(args[0], args[1]) },
	}, {
		Use:     "egress <tenant> <socket>",
		GroupID: "host",
		Short:   "Allow and record what boxes connect to, for the tenant's resolver; run by cradle-egress@.service",
		Args:    cobra.ExactArgs(2),
		RunE:    func(_ *cobra.Command, args []string) error { return serveEgress(args[0], args[1]) },
	}, {
		// The daemon runs this on a pty to exec into a VM.
		Use:                "agent-exec <vsock socket> <cmd>...",
		GroupID:            "host",
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			status, err := agent.Run(args[0], args[1:])
			if err == nil {
				os.Exit(status)
			}
			return err
		},
	}}
}

// stateDir is where the daemon and the units keep their state.
const stateDir = "/var/lib/cradle"

var errNoDataset = errors.New("CRADLE_ZFS must name the ZFS dataset for disks, e.g. rpool/cradle")

// runUnit is ExecStart, ExecStop or ExecReload of a unit that the daemon
// wrote (see package units).
func runUnit(args []string) error {
	verb, kind, name := args[0], args[1], args[2]
	rt, err := newRuntime(stateDir)
	if err != nil {
		return err
	}
	ds := os.Getenv("CRADLE_ZFS")
	if ds == "" && kind == conf.KindBox {
		return errNoDataset
	}
	c := apiClient().WithTimeout(5 * time.Second)
	r := &run.Runner{
		Dir: run.Dir, DNS: dns.Dir, Exec: run.Command(os.Stderr), State: stateDir, Dataset: ds, Runtime: rt,
		Load: func(ctx context.Context, kind, name string) (*conf.Config, error) {
			return loadUnit(ctx, c, kind, name)
		},
		Prepare: func(ctx context.Context, name string, op func(string)) (*box.Record, error) {
			return prepareBox(ctx, apiClient(), name, op)
		},
		Report: func(kind, name string, st api.State) error {
			return c.Do("PUT", "/v1/state/"+kind+"/"+name, st, nil)
		},
	}
	switch verb {
	case "start":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return r.Start(ctx, kind, name)
	case "stop":
		return r.StopUnit(kind, name)
	case "reload":
		return r.Reload(context.Background(), kind, name)
	}
	return errors.New("usage: cradle run start|stop|reload <kind> <name>")
}

// loadUnit asks the daemon for the objects to start kind/name with.
func loadUnit(ctx context.Context, c *client.Client, kind, name string) (*conf.Config, error) {
	var out conf.Config
	err := askDaemon(ctx, func() error {
		return c.Do("GET", "/v1/units/"+url.PathEscape(kind)+"/"+url.PathEscape(name), nil, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// prepareBox asks the daemon to prepare box name's disks and logs its progress.
func prepareBox(ctx context.Context, c *client.Client, name string, op func(string)) (*box.Record, error) {
	var out box.Record
	err := askDaemon(ctx, func() error {
		data, err := c.Prepare(ctx, name, func(p api.Prepare) {
			if p.Op != "" {
				op(p.Op)
			}
			if p.Log != "" {
				log.Print(p.Log)
			}
		})
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// askDaemon retries ask until the daemon answers. Because the daemon may be
// restarting, it retries for 30 seconds from the start or from a cut-off response.
func askDaemon(ctx context.Context, ask func() error) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := ask()
		if errors.Is(err, client.ErrCutOff) {
			deadline = time.Now().Add(30 * time.Second)
		}
		if err == nil || !client.Unreachable(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// serveDNS is cradle-dns@<tenant>.service: the tenant's resolver, on port 53 of
// the netns the unit put it in (the router's).
func serveDNS(tenant string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cradle dns <tenant>")
	}
	mapper, err := passed("mapping")
	if err != nil {
		return err
	}
	auditor, err := passed("egress")
	if err != nil {
		return err
	}
	pc, err := net.ListenPacket("udp", ":53")
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", ":53")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var lost atomic.Bool
	check := func(err error) error {
		if errors.Is(err, helper.ErrLost) {
			lost.Store(true)
			stop()
		}
		return err
	}
	s := &dns.Server{
		File:     dns.Path(dns.Dir, tenant),
		Forward:  dns.Upstream,
		Map:      func(vip, addr netip.Addr) error { return check(mapping.Map(mapper, vip, addr)) },
		Resolved: func(l dns.Lookup) error { return check(egress.Report(auditor, l)) },
	}
	if err := ready(); err != nil {
		return err
	}
	s.Serve(ctx, pc, l)
	if lost.Load() {
		return helper.ErrLost // systemd restarts it with a new connection
	}
	return nil
}

// passed is the connection to a helper that systemd passed under name (see
// sd_listen_fds(3)).
func passed(name string) (*helper.Client, error) {
	i := slices.Index(strings.Split(os.Getenv("LISTEN_FDNAMES"), ":"), name)
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || i < 0 {
		return nil, fmt.Errorf("no connection to the %s helper: it comes from the unit's OpenFile=", name)
	}
	f := os.NewFile(uintptr(3+i), name)
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("%s helper: %w", name, err)
	}
	return helper.NewClient(c), nil
}

// serveMap is cradle-map@<tenant>.service: it sets where the virtual IPs of
// tenant's router lead, in the netns the unit put it in (the router's).
func serveMap(tenant, socket string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cradle map <tenant> <socket>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	h := &mapping.Helper{File: dns.Path(dns.Dir, tenant), Exec: run.Command(io.Discard)}
	return serveHelper(ctx, socket, h.Handle)
}

// serveEgress is cradle-egress@<tenant>.service, which runs in the tenant's
// router netns (see package egress).
func serveEgress(tenant, socket string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cradle egress <tenant> <socket>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	h := &egress.Helper{
		File:   dns.Path(dns.Dir, tenant),
		Tenant: tenant,
		Node:   env("CRADLE_NODE", "local"),
		Sets:   &egress.Sets{},
	}
	go h.Collect(ctx)
	go func() {
		if err := egress.ServeControl(ctx, egress.CtrlSocket(socket), h); err != nil {
			log.Printf("egress control socket: %v", err)
		}
	}()
	return serveHelper(ctx, socket, h.Handle)
}

// serveHelper answers the resolver's requests on socket until ctx ends.
func serveHelper(ctx context.Context, socket string, handle func(string) error) error {
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { l.Close() })
	if err := ready(); err != nil {
		return err
	}
	return helper.Serve(l, handle)
}

// ready tells systemd that a Type=notify unit is up (see sd_notify(3)).
func ready() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	c, err := net.Dial("unixgram", path)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte("READY=1"))
	return err
}

// newRuntime returns what boots the boxes (see run.Runner).
func newRuntime(dir string) (driver.Runtime, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// The static PID 1 of a VM's initramfs; the Nix package sets it.
	init := env("CRADLE_INIT", filepath.Join(filepath.Dir(self), "cradle-init"))
	return cloudhypervisor.Runtime{Kernel: filepath.Join(dir, "vmlinux"), Init: init}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func every(ctx context.Context, d time.Duration, fn func()) {
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				fn()
			}
		}
	}()
}

// lock takes an exclusive lock on dir and returns the open lock file. The
// caller must keep the file open for as long as the lock should be held.
func lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is in use by another cradle daemon", dir)
	}
	return f, nil
}

// listenUnix opens a socket, readable and writable by root only, or also by
// group if one is given. That is the only access control, so the group of the
// API's socket is as good as root, as with docker's.
func listenUnix(path, group string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	os.Remove(path) // stale socket from an earlier run; the store lock rules out a live one
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ul := ln.(*net.UnixListener)
	if group == "" {
		return ul, os.Chmod(path, 0o600)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		ul.Close()
		return nil, err
	}
	gid, _ := strconv.Atoi(g.Gid)
	if err := os.Chown(path, 0, gid); err != nil {
		ul.Close()
		return nil, err
	}
	return ul, os.Chmod(path, 0o660)
}

// days is time.ParseDuration that also takes <n>d, and only more than 0.
func days(s string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		days, err = strconv.Atoi(n)
		if err == nil && (days < 1 || days > math.MaxInt64/int(24*time.Hour)) {
			err = fmt.Errorf("%q is out of range", s)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(s)
	}
	if err == nil && d <= 0 {
		err = fmt.Errorf("%q is not more than 0", s)
	}
	return d, err
}

// printable drops control characters but newlines and tabs: an error
// can quote a box's console.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

// describe is a state in a few words: "running", "starting: reseeding",
// "stopped (failed)".
func describe(st api.State) string {
	s := st.Phase
	switch {
	case st.Op != "":
		s += ": " + st.Op
	case st.Phase == api.Stopped && st.Error != "":
		s += " (failed)"
	}
	return s
}

func printExposed(e api.Exposed) {
	bare := map[string]bool{} // the endpoints with a host that no grant opens
	for _, h := range slices.Sorted(maps.Keys(e.Hosts)) {
		host := e.Hosts[h]
		fmt.Printf("%s → :%d", host.URL, host.Port)
		switch {
		case host.Public:
			fmt.Print("  (public: anyone may use it)")
		case host.Grants == 0:
			fmt.Print("  (nobody may open it yet)")
			bare[host.Endpoint] = true
		}
		fmt.Println()
	}
	if len(bare) > 0 {
		fmt.Fprintf(os.Stderr, "Create a token with: cradle token create --endpoint %s <box> [<port-name>]\n", strings.Join(slices.Sorted(maps.Keys(bare)), ","))
	}
}
