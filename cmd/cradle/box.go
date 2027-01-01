package main

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/client"
	"github.com/makethisright/cradle/internal/conf"
)

func apiClient() *client.Client { return client.New(env("CRADLE_SOCKET", api.DefaultSocket)) }

func boxPath(arg, suffix string) string {
	return "/v1/boxes/" + url.PathEscape(boxName(arg)) + suffix
}

func boxAction(use, short string, fn func(arg string) error) *cobra.Command {
	return &cobra.Command{
		Use:               use + " <box>",
		Short:             short,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE:              func(_ *cobra.Command, args []string) error { return fn(args[0]) },
	}
}

// boxCmd is `cradle box`.
func boxCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "box",
		GroupID: "box",
		Short:   "Manage boxes",
	}

	var listIn tenants
	list := &cobra.Command{
		Use:   "list [--tenant <tenant> | -A]",
		Short: "List boxes with their network, state, image, route count, and last metrics",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			q, err := listIn.query()
			if err != nil {
				return err
			}
			return listBoxes(q, listIn.all)
		},
	}
	listIn.flags(list)

	startOnCreate := false
	create := createCmd(conf.KindBox, "box", onlyNetwork, func(name string) error {
		if !startOnCreate {
			return nil
		}
		return apiClient().Do("POST", boxPath(name, "/start"), nil, nil)
	})
	create.Long = `Creates a box. Without --network, it goes into its tenant's only network.
Its disk is made from the image on its first start. If a removed box of
the same name left its disk, the new box gets that, and --image has no default.`
	create.Flags().BoolVar(&startOnCreate, "start", false, "Start the box after creation")

	set := setCmd(conf.KindBox, "box")
	set.Long += "\n\nRestart a running box to apply changes."

	purge := false
	remove := &cobra.Command{
		Use:               "remove <box>",
		Short:             "Stop and remove a box",
		Long:              "Stops a box, stops serving its ports, and removes its settings. Its disks, credentials, and grants remain unless --purge is passed.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(conf.KindBox),
		RunE: func(_ *cobra.Command, args []string) error {
			query := ""
			if purge {
				query = "?purge=yes"
			}
			return change("DELETE", objectPath(conf.KindBox, args[0], query), nil)
		},
	}
	remove.Flags().BoolVar(&purge, "purge", false, "Delete the box's disks, credentials, and grants")

	start := boxAction("start", "Start a box", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/start"), nil, nil)
	})
	stop := boxAction("stop", "Stop a box", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/stop"), nil, nil)
	})
	kill := boxAction("kill", "Cut power to a box immediately", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/kill"), nil, nil)
	})
	kill.Long = `Cuts power to the box's VM immediately. Unsaved data is lost.
Use this when a box does not shut down; it also ends a pending stop.
Fails if the VM is not running, such as while disks are being prepared.`
	restart := boxAction("restart", "Restart a box to apply new settings", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/restart"), nil, nil)
	})
	console := boxAction("console", "Attach to a box's serial console (Ctrl-] or Enter ~ . detaches)", func(a string) error {
		return apiClient().Console(boxName(a))
	})

	var runRoot bool
	runCmd := &cobra.Command{
		Use:               "run <box> [<cmd>...]",
		Aliases:           []string{"shell"},
		Short:             "Run a command in a box with this terminal attached",
		Long:              "Runs <cmd> in the box (default: bash -l) as the image's login user, or as root with --root.",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			command := args[1:]
			if len(command) == 0 {
				command = []string{"/bin/bash", "-l"}
			}
			code, err := apiClient().Exec(boxName(args[0]), command, runRoot)
			if err != nil {
				return err
			}
			if code != 0 {
				return exitCodeError(code)
			}
			return nil
		},
	}
	runCmd.SetUsageTemplate(strings.ReplaceAll(runCmd.UsageTemplate(), "{{if gt (len .Aliases) 0}}\n\nAliases:\n  {{.NameAndAliases}}{{end}}", ""))
	// Flags go before the box; the command's own flags pass through as is.
	runCmd.Flags().SetInterspersed(false)
	runCmd.Flags().BoolVar(&runRoot, "root", false, "Run as root instead of the image's login user")

	var req api.Reseed
	reseed := boxAction("reseed", "Reseed a box's disk from its Image=", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/reseed"), req, nil)
	})
	reseed.Long = `Seeds the box's disk again from its Image= if that resolves to another
image (such as a moved tag), or always with --force; restarts the box if
running. Refuses while the previous reseed's old disk holds data not yet
copied to the box's volumes, unless --force --destructive is passed.`
	reseed.Flags().BoolVarP(&req.Force, "force", "f", false, "Reseed even if the image is unchanged")
	reseed.Flags().BoolVar(&req.Destructive, "destructive", false, "With --force: discard data not yet copied to volumes")

	var public bool
	var exposeAt []string
	expose := &cobra.Command{
		Use:   "expose <box> [<port-name>=<port>...]",
		Short: "Expose a box's ports at https://<port-name>.<box>.<root-domain>",
		Long: `Serves each <port-name>=<port> at https://<port-name>.<box>.<root-domain>,
or with no ports given, the image's cyac.nullvoid.space/expose.<port-name>=<port>
labels; previously exposed ports remain. A host is open to identities with a
grant for it (cradle token, cradle grant). With --public, the given ports are
open to anyone; without it, they require a grant again.

--endpoint <name> serves the given ports there instead of at the daemon's
first endpoint. A port removed from another endpoint loses its grants there.`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			ports := map[string]int{}
			for _, a := range args[1:] {
				name, p, ok := strings.Cut(a, "=")
				port, err := strconv.Atoi(p)
				if !ok || err != nil {
					return usageErr(fmt.Errorf("invalid port %q, want <port-name>=<port>", a))
				}
				if _, dup := ports[name]; dup {
					return usageErr(fmt.Errorf("port %q specified twice", name))
				}
				ports[name] = port
			}
			var e api.Exposed
			if err := apiClient().Do("PUT", boxPath(args[0], "/route"), api.Expose{Ports: ports, Public: public, Endpoints: exposeAt}, &e); err != nil {
				return err
			}
			printExposed(e)
			return nil
		},
	}
	expose.Flags().BoolVar(&public, "public", false, "Allow anyone to open the given ports without a grant")
	expose.Flags().StringSliceVar(&exposeAt, "endpoint", nil, "Serve the given ports at this endpoint (repeatable; default: the daemon's first)")

	var unexposeAt []string
	unexpose := &cobra.Command{
		Use:               "unexpose <box> [<port-name>...]",
		Short:             "Stop exposing a box's ports (default: all)",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			q := url.Values{"port": args[1:], "endpoint": unexposeAt}
			return apiClient().Do("DELETE", boxPath(args[0], "/route?")+q.Encode(), nil, nil)
		},
	}
	unexpose.Flags().StringSliceVar(&unexposeAt, "endpoint", nil, "Stop serving only at this endpoint (repeatable; default: all)")

	cmd.AddCommand(list, create, set, showCmd(conf.KindBox, "box"), remove,
		start, stop, kill, restart, runCmd, console, reseed, expose, unexpose)
	cmd.AddCommand(exportCmds()...)
	return cmd
}

func routeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "route",
		GroupID: "access",
		Short:   "Inspect exposed host routes",
	}
	var listIn tenants
	list := &cobra.Command{
		Use:               "list [--tenant <tenant> | -A | <box>]",
		Short:             "List exposed host routes for boxes",
		Args:              listIn.orBox,
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return listRoutes("", boxName(args[0]))
			}
			q, err := listIn.query()
			if err != nil {
				return err
			}
			return listRoutes(q, "")
		},
	}
	listIn.flags(list)
	cmd.AddCommand(list)
	return cmd
}

func pruneCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "prune [<unused-for>]",
		GroupID: "box",
		Short:   "Delete unpacked images that no disk needs (default: unused for 30d)",
		Long: `Deletes each unpacked image that no box was seeded from in
<unused-for> (<n>d or <n>h, default: 30d) and that no disk is cloned from.
A box keeps the image of its last reseed's previous disk until its next
reseed. A box whose Image= was pruned unpacks it again.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			s := "30d"
			if len(args) == 1 {
				s = args[0]
			}
			unused, err := days(s)
			if err != nil {
				return usageErr(err)
			}
			var out api.Pruned
			if err := apiClient().Do("POST", "/v1/images/prune", api.Prune{Before: time.Now().Add(-unused)}, &out); err != nil {
				return err
			}
			for _, id := range out.Images {
				fmt.Println(id)
			}
			return nil
		},
	}
}

func percent(n, size uint64) string {
	if size == 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", n*100/size)
}

func listRoutes(q, box string) error {
	var boxes []api.Box
	if err := apiClient().Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	if box != "" && !slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Name == box }) {
		return fmt.Errorf("no box %q", box)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "BOX\tPNAME\tHOST\tPORT\tACCESS\tENDPOINT")
	for _, b := range boxes {
		if (box != "" && b.Name != box) || b.Route == nil {
			continue
		}
		for _, h := range slices.Sorted(maps.Keys(b.Route.Hosts)) {
			access := "grant"
			if slices.Contains(b.Route.Public, h) {
				access = "public"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
				shortName(b.Name), b.Route.PortNames[h], b.Route.URLs[h], b.Route.Hosts[h], access, b.Route.Endpoints[h])
		}
	}
	return w.Flush()
}

func listBoxes(q string, withTenant bool) error {
	var boxes []api.Box
	if err := apiClient().Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	var objs []api.Object // boxes lacks those that can't be used
	if err := apiClient().Do("GET", "/v1/objects/"+conf.KindBox+"?"+q, nil, &objs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if withTenant {
		fmt.Fprint(w, "TENANT\t")
	}
	fmt.Fprintln(w, "NAME\tNETWORK\tSTATE\tIMAGE\tROUTES\tLOAD\tMEM AVAIL\tROOT FREE\tDATA FREE")
	for _, b := range boxes {
		routes := 0
		if b.Route != nil {
			routes = len(b.Route.Hosts)
		}
		state := describe(b.State)
		if b.Unresponsive {
			state += ", unresponsive"
		}
		load, mem, root, data := "-", "-", "-", "-"
		if m := b.Metrics; m != nil {
			load = fmt.Sprintf("%.2f", m.Load[0])
			mem = percent(m.MemAvailable, m.MemTotal)
			root = percent(m.Disks["root"].Free, m.Disks["root"].Size)
			data = percent(m.Disks["data"].Free, m.Disks["data"].Size)
		}
		if withTenant {
			fmt.Fprintf(w, "%s\t", conf.TenantOf(b.Name))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", shortName(b.Name), b.Network, state, b.Image, routes, load, mem, root, data)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, b := range boxes {
		if b.State.Error != "" {
			fmt.Fprintf(os.Stderr, "\n%s: %s\n", shortName(b.Name), printable(b.State.Error))
		}
		if b.Unresponsive {
			last := "not since it started"
			if b.Metrics != nil {
				last = "last " + time.Since(b.Metrics.At).Round(time.Second).String() + " ago"
			}
			fmt.Fprintf(os.Stderr, "\n%s: agent unresponsive (%s): hung or too busy\n", shortName(b.Name), last)
		}
	}
	printUnusable(objs)
	return nil
}
