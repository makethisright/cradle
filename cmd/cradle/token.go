package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
)

// defaultExpiry is how long a new token works unless --expires says.
const defaultExpiry = "90d"

// tokenCmd is `cradle token`.
func tokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "token",
		GroupID: "access",
		Short:   "Manage the tokens that open exposed hosts",
	}

	list := &cobra.Command{
		Use:               "list [<box> [<port-name>]]",
		Short:             "List tokens that open a box's hosts, with their sign-in links",
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			var toks []api.Token
			if err := apiClient().Do("GET", "/v1/tokens?"+opening(args), nil, &toks); err != nil {
				return err
			}
			for i, t := range toks {
				if i > 0 {
					fmt.Println()
				}
				printToken(t)
			}
			return nil
		},
	}

	var a allow
	var note string
	create := &cobra.Command{
		Use:   "create (--tenant <tenant> | <box> [<port-name>] | --allow approve|admin [--tenant <tenant>])",
		Short: "Create a token for a tenant, box, port, approval page, or admin panel",
		Long: `Creates a token for every box of the tenant, a box, or one named port of it.
It expires in ` + defaultExpiry + ` unless --expires says otherwise. cradle grant add
adds more grants to it.

With --allow approve, the token opens no hosts. Whoever holds it can approve
and deny access requests from boxes of the tenant (default: the context's).
With --allow admin, they can use the tenant's admin panel instead.
Do not store either in a box.`,
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			on, err := a.on(args)
			if err != nil {
				return err
			}
			var t api.Token
			if err := apiClient().Do("POST", "/v1/tokens", api.NewToken{Note: note, Allow: on}, &t); err != nil {
				return err
			}
			printToken(t)
			return nil
		},
	}
	a.flags(create, defaultExpiry)
	create.Flags().StringVar(&note, "note", "", "Note shown by cradle token list")

	expire := &cobra.Command{
		Use:               "expire <id> [<in>]",
		Short:             "Expire a token now or in <in> (<n>d or <n>h); it stays listed until deleted",
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := number("token", args[0])
			if err != nil {
				return err
			}
			var at time.Time
			if len(args) == 2 {
				d, err := days(args[1])
				if err != nil {
					return usageErr(fmt.Errorf("invalid duration %q, want <n>d or <n>h", args[1]))
				}
				at = time.Now().Add(d)
			}
			return apiClient().Do("POST", "/v1/tokens/"+id+"/expire", api.Expire{At: at}, nil)
		},
	}

	del := &cobra.Command{
		Use:               "delete <id>",
		Short:             "Delete a token and its grants",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := number("token", args[0])
			if err != nil {
				return err
			}
			return apiClient().Do("DELETE", "/v1/tokens/"+id, nil, nil)
		},
	}

	cmd.AddCommand(list, create, expire, del)
	return cmd
}

// number is the id of a kind, as "3", or as list prints it: "#3" or "<kind>:3".
func number(kind, s string) (string, error) {
	id := strings.TrimPrefix(strings.TrimPrefix(s, "#"), kind+":")
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", usageErr(fmt.Errorf("invalid %s id %q", kind, s))
	}
	return id, nil
}

// expiry turns "90d", "12h" or "never" into a time from now (zero for
// never).
func expiry(s string) (time.Time, error) {
	if s == "never" {
		return time.Time{}, nil
	}
	d, err := days(s)
	if err != nil {
		return time.Time{}, usageErr(fmt.Errorf("invalid expiry %q, want <n>d, <n>h, or never", s))
	}
	return time.Now().Add(d), nil
}

func printToken(t api.Token) {
	fmt.Printf("#%d  %s", t.ID, expires(t.Expires))
	if t.Note != "" {
		fmt.Printf("  %q", t.Note)
	}
	fmt.Println()
	for _, g := range t.Grants {
		fmt.Printf("  grant #%d: %s  [%s]", g.ID, grantScope(g), g.Endpoint)
		if !g.Expires.Equal(t.Expires) {
			fmt.Printf("  %s", expires(g.Expires))
		}
		fmt.Println()
	}
	fmt.Printf("  token: %s\n", t.Secret)
	if t.Login != "" {
		fmt.Printf("  login: %s\n", t.Login)
	}
	for _, h := range t.Hosts {
		fmt.Printf("  opens: %s\n", h)
	}
}

func until(t time.Time) string {
	d := time.Until(t)
	if d >= 48*time.Hour {
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
	return "in " + d.Round(time.Minute).String()
}
