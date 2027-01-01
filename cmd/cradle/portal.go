package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

func portalPath(name, suffix string) string {
	return "/v1/portals/" + url.PathEscape(boxName(name)) + suffix
}

func portalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "portal",
		GroupID: "network",
		Short:   "Manage egress policy portals",
	}

	setModeCmd := setCmd(conf.KindPortal, "portal")
	var setReason string
	setModeCmd.Flags().StringVar(&setReason, "reason", "", "Audit log reason for a mode change")
	origRun := setModeCmd.RunE
	setModeCmd.RunE = func(c *cobra.Command, args []string) error {
		if c.Flags().Changed("mode") {
			mode, _ := c.Flags().GetString("mode")
			return apiClient().Do("POST", portalPath(args[0], "/mode"), map[string]any{
				"mode":   mode,
				"reason": setReason,
			}, nil)
		}
		return origRun(c, args)
	}

	cmd.AddCommand(
		listCmd(conf.KindPortal, "portal", "MODE\tROUTES", "Mode", "Route"),
		createCmd(conf.KindPortal, "portal", nil, nil),
		setModeCmd,
		showCmd(conf.KindPortal, "portal"),
		deleteCmd(conf.KindPortal, "portal"),
		portalObservedCmd(),
		portalRulesCmd(),
		portalDecideCmd("allow", conf.ActionAllow, "Allow domains or wildcards on a portal"),
		portalDecideCmd("deny", conf.ActionDeny, "Deny domains or wildcards on a portal in both audit and enforce modes"),
		portalDecideCmd("clear", conf.ActionClear, "Clear explicit rules from a portal"),
		portalAllowObservedCmd(),
		portalAuditCmd(),
	)
	return cmd
}

func portalObservedCmd() *cobra.Command {
	var undecided, denied, ips bool
	var search, sortBy string
	cmd := &cobra.Command{
		Use:               "observed <portal>",
		Short:             "List observed domains and direct-IP attempts on a portal",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(conf.KindPortal),
		RunE: func(_ *cobra.Command, args []string) error {
			q := url.Values{}
			if undecided {
				q.Set("status", "undecided")
				q.Set("kind", "domain")
			} else if denied {
				q.Set("status", "denied")
			}
			if ips {
				q.Set("kind", "ip")
			}
			if search != "" {
				q.Set("search", search)
			}
			if sortBy != "" {
				q.Set("sort", sortBy)
			}
			var page core.PortalObservationPage
			if err := apiClient().Do("GET", portalPath(args[0], "/observed?"+q.Encode()), nil, &page); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "KIND\tTARGET\tSTATUS\tHITS\tLAST SEEN\tCLIENTS")
			for _, o := range page.Items {
				target := o.Target
				if o.Kind == "ip" {
					if o.Port > 0 {
						target = fmt.Sprintf("%s %s/%d", o.Target, o.Proto, o.Port)
					} else if o.Proto != "" {
						target = fmt.Sprintf("%s %s", o.Target, o.Proto)
					}
				}
				hits := o.AllowedCount + o.AuditedCount + o.DeniedCount
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
					o.Kind, target, o.Status, hits, o.LastSeen.UTC().Format("2006-01-02T15:04:05Z"), strings.Join(o.Clients, ", "))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&undecided, "undecided", false, "List only undecided observed domains")
	cmd.Flags().BoolVar(&denied, "denied", false, "List only denied observations")
	cmd.Flags().BoolVar(&ips, "ips", false, "List only direct-IP attempts bypassing DNS")
	cmd.Flags().StringVar(&search, "search", "", "Filter by target substring")
	cmd.Flags().StringVar(&sortBy, "sort", "last_seen", "Sort order: last_seen, hits, or target (default: last_seen)")
	return cmd
}

func portalRulesCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "rules <portal>",
		Short:             "List explicit allow/deny rules on a portal",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(conf.KindPortal),
		RunE: func(_ *cobra.Command, args []string) error {
			var rules []core.PortalRule
			if err := apiClient().Do("GET", portalPath(args[0], "/rules"), nil, &rules); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ACTION\tPATTERN\tBY\tVIA\tREASON")
			for _, r := range rules {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Action, r.Pattern, r.DecidedBy, r.DecidedVia, r.Reason)
			}
			return w.Flush()
		},
	}
}

func portalDecideCmd(use, action, short string) *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:               use + " <portal> <pattern>...",
		Short:             short,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: completeObject(conf.KindPortal),
		RunE: func(_ *cobra.Command, args []string) error {
			var changes []core.PortalRuleChange
			for _, pat := range args[1:] {
				changes = append(changes, core.PortalRuleChange{Pattern: pat, Action: action, Reason: reason})
			}
			return apiClient().Do("POST", portalPath(args[0], "/decide"), core.PortalDecision{
				Changes: changes,
				Actor:   core.AuditActor{Actor: "host", Source: "cli", Reason: reason},
			}, nil)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Audit log reason for this decision")
	return cmd
}

func portalAllowObservedCmd() *cobra.Command {
	var enforce bool
	var reason string
	cmd := &cobra.Command{
		Use:               "allow-observed <portal>",
		Short:             "Allow all undecided observed domains on a portal",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(conf.KindPortal),
		RunE: func(_ *cobra.Command, args []string) error {
			var res core.AllowObservedResult
			if err := apiClient().Do("POST", portalPath(args[0], "/allow-observed"), core.AllowObservedRequest{
				Enforce: enforce,
				Actor:   core.AuditActor{Actor: "host", Source: "cli:bulk-allow", Reason: reason},
			}, &res); err != nil {
				return err
			}
			fmt.Printf("allowed %d observed domain(s); mode=%s\n", len(res.Allowed), res.Mode)
			return nil
		},
	}
	cmd.Flags().BoolVar(&enforce, "enforce", false, "Switch the portal to enforce mode")
	cmd.Flags().StringVar(&reason, "reason", "", "Audit log reason")
	return cmd
}

func portalAuditCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:               "audit <portal>",
		Short:             "Show the decision audit log for a portal",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(conf.KindPortal),
		RunE: func(_ *cobra.Command, args []string) error {
			var entries []core.PortalAuditEntry
			path := fmt.Sprintf("/audit?limit=%d", limit)
			if err := apiClient().Do("GET", portalPath(args[0], path), nil, &entries); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tEVENT\tPATTERN\tCHANGE\tACTOR\tSOURCE\tREASON")
			for _, e := range entries {
				chg := e.NewValue
				if e.OldValue != "" && e.NewValue != "" {
					chg = e.OldValue + " -> " + e.NewValue
				} else if e.OldValue != "" {
					chg = e.OldValue + " -> (cleared)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					e.OccurredAt.UTC().Format("2006-01-02T15:04:05Z"), e.EventType, e.Pattern, chg, e.Actor, e.Source, e.Reason)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum number of entries (default: 50)")
	return cmd
}
