package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/credential"
)

// credentialCmd is `cradle credential`.
func credentialCmd() *cobra.Command {
	var tenant string
	cmd := &cobra.Command{
		Use:     "credential",
		GroupID: "access",
		Short:   "Manage box credentials",
		Long: `Manages credentials declared by box images. A box whose image has the label
cyac.nullvoid.space/credential.<name> receives credential <name> at
/run/cyac/credentials/<name> while running: its own, or else its tenant's.`,
	}
	cmd.PersistentFlags().StringVar(&tenant, "tenant", "", "Apply to every box of this tenant")
	cmd.RegisterFlagCompletionFunc("tenant", completeTenant)

	completeCred := func(forSet bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if tenant == "" && len(args) == 0 {
				return completeBox(cmd, args, toComplete)
			}
			box, rest := credentialArgs(tenant, args)
			if len(rest) == 0 {
				if box != "" {
					return credentialNames(box, forSet), cobra.ShellCompDirectiveNoFileComp
				}
				if !forSet {
					return tenantCredentials(tenant), cobra.ShellCompDirectiveNoFileComp
				}
			}
			if forSet && len(rest) == 1 {
				return nil, cobra.ShellCompDirectiveDefault // <file>
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
	}

	list := &cobra.Command{
		Use:   "list [--tenant <tenant> | <box>]",
		Short: "List stored credentials or a box image's declared credential slots",
		Long: `Without a box, lists credentials of the tenant (default: the context's) and
its boxes, without their values. With a box, lists credentials declared by
the box's image, their source (box, tenant, or unset), and their descriptions.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 || (len(args) == 1 && tenant != "") {
				return errors.New("pass --tenant or a box, not both")
			}
			return nil
		},
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 1 {
				return credentialSlots(args[0])
			}
			t := tenant
			if t == "" {
				t, _, _ = currentTenant()
			}
			var creds []api.Credential
			if err := apiClient().Do("GET", "/v1/credentials?"+url.Values{"tenant": {t}}.Encode(), nil, &creds); err != nil {
				return err
			}
			for _, cr := range creds {
				scope := "tenant " + cr.Tenant
				if cr.Box != "" {
					scope = "box " + cr.Box
				}
				fmt.Printf("%-24s %-20s %6d B  set %s\n", cr.Name, scope, cr.Size, cr.Modified.UTC().Format("2006-01-02T15:04:05Z"))
			}
			return nil
		},
	}

	set := &cobra.Command{
		Use:   "set (--tenant <tenant> | <box>) <name> [<file>]",
		Short: "Set a credential for a tenant or box",
		Long: `Sets credential <name> from <file> (default: stdin) for every box of the
tenant, or for one box, overriding the tenant's value.`,
		Args: func(_ *cobra.Command, args []string) error {
			if _, rest := credentialArgs(tenant, args); len(rest) < 1 || len(rest) > 2 {
				return errors.New("pass --tenant or a box, then <name> and optional <file>")
			}
			return nil
		},
		ValidArgsFunction: completeCred(true),
		RunE: func(_ *cobra.Command, args []string) error {
			box, rest := credentialArgs(tenant, args)
			in := io.Reader(os.Stdin)
			if len(rest) == 2 && rest[1] != "-" {
				f, err := os.Open(rest[1])
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			data, err := io.ReadAll(io.LimitReader(in, credential.MaxSize+1))
			if err != nil {
				return err
			}
			return apiClient().Do("PUT", "/v1/credentials/"+url.PathEscape(rest[0]), api.SetCredential{Tenant: tenant, Box: box, Data: data}, nil)
		},
	}

	unset := &cobra.Command{
		Use:   "unset (--tenant <tenant> | <box>) <name>",
		Short: "Unset a credential and remove it from running boxes",
		Args: func(_ *cobra.Command, args []string) error {
			if _, rest := credentialArgs(tenant, args); len(rest) != 1 {
				return errors.New("pass --tenant or a box, then <name>")
			}
			return nil
		},
		ValidArgsFunction: completeCred(false),
		RunE: func(_ *cobra.Command, args []string) error {
			box, rest := credentialArgs(tenant, args)
			q := url.Values{"tenant": {tenant}}
			if box != "" {
				q = url.Values{"box": {box}}
			}
			return apiClient().Do("DELETE", "/v1/credentials/"+url.PathEscape(rest[0])+"?"+q.Encode(), nil, nil)
		},
	}

	cmd.AddCommand(list, set, unset)
	return cmd
}

func credentialSlots(arg string) error {
	var slots []api.CredentialSlot
	if err := apiClient().Do("GET", boxPath(arg, "/credentials"), nil, &slots); err != nil {
		return err
	}
	for _, s := range slots {
		fmt.Printf("%-24s %-8s %s\n", s.Name, cmp.Or(s.From, "unset"), printable(s.About))
	}
	return nil
}

func credentialArgs(tenant string, args []string) (box string, rest []string) {
	if tenant != "" || len(args) == 0 {
		return "", args
	}
	return boxName(args[0]), args[1:]
}
