package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/archive"
)

// exportCmds are export, import, and duplicate.
func exportCmds() []*cobra.Command {
	var out string
	var creds bool
	export := &cobra.Command{
		Use:   "export <box>",
		Short: "Export a box and its disks to a file",
		Long: `Exports box <box> to a file that cradle box import restores, on this host
or another: its configuration, its disks as they are now (a running box's
as if power were cut), and its exposed ports. Its own credentials are
included only with --credentials, unencrypted. Grants and addresses are
omitted.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := boxName(args[0])
			if out == "" && term.IsTerminal(int(os.Stdout.Fd())) {
				return usageErr(errors.New("pass a file with -o or pipe stdout"))
			}
			if !cmd.Flags().Changed("credentials") && interactive() {
				var err error
				if creds, err = askYes("Include " + name + "'s own credentials in the export, unencrypted?"); err != nil {
					return err
				}
			}
			body, err := exportStream(name, creds)
			if err != nil {
				return err
			}
			defer body.Close()
			if out == "" {
				_, err = io.Copy(os.Stdout, body)
				return err
			}
			f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, body)
			if err = errors.Join(err, f.Close()); err != nil {
				os.Remove(out)
			}
			return err
		},
	}
	export.Flags().StringVarP(&out, "output", "o", "", "Output file, which must not exist (default: stdout)")
	export.Flags().BoolVar(&creds, "credentials", false, "Include the box's own credentials in the export")

	var name string
	var id identity
	imp := &cobra.Command{
		Use:   "import [<file>]",
		Short: "Import a box from a file created by cradle box export",
		Long: `Creates a box from an export read from <file> or stdin, named <name>
or as exported. --machine-id and --host-keys control whether the box keeps
its machine ID and SSH host keys (keep, the default) or generates new ones.
Its hostname follows a new name. On a terminal, prompts for unspecified flags.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := id.validate(); err != nil {
				return err
			}
			in, from, err := openExport(args)
			if err != nil {
				return err
			}
			defer in.Close()
			if interactive() {
				if !cmd.Flags().Changed("name") {
					if name, err = prompt("Name of the new box?", shortName(from), func(s string) bool { return s != "" }); err != nil {
						return err
					}
				}
				if err := id.ask(cmd); err != nil {
					return err
				}
			}
			return importBox(in, name, id)
		},
	}
	imp.Flags().StringVar(&name, "name", "", "Name for the imported box (default: exported box's name)")
	id.flags(imp, "keep")

	var dupID identity
	var dupCreds bool
	duplicate := &cobra.Command{
		Use:   "duplicate <box> <name>",
		Short: "Duplicate a box and its disks into a new box",
		Long: `Duplicates box <box> to a new box <name>, as cradle box export and
cradle box import would. The copy receives a new machine ID and SSH host keys
unless --machine-id or --host-keys is set to keep, and its own credentials
only with --credentials. On a terminal, prompts for unspecified flags.`,
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeBox,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := dupID.validate(); err != nil {
				return err
			}
			from := boxName(args[0])
			if interactive() {
				if err := dupID.ask(cmd); err != nil {
					return err
				}
				if !cmd.Flags().Changed("credentials") {
					var err error
					if dupCreds, err = askYes("Copy " + from + "'s own credentials too?"); err != nil {
						return err
					}
				}
			}
			body, err := exportStream(from, dupCreds)
			if err != nil {
				return err
			}
			defer body.Close()
			return importBox(body, args[1], dupID)
		},
	}
	duplicate.Flags().BoolVar(&dupCreds, "credentials", false, "Copy the box's own credentials")
	dupID.flags(duplicate, "new")

	return []*cobra.Command{export, imp, duplicate}
}

// identity is whether an imported box keeps the machine ID and the SSH
// host keys of the box it was exported as: keep or new.
type identity struct{ machineID, hostKeys string }

func (id *identity) flags(cmd *cobra.Command, def string) {
	cmd.Flags().StringVar(&id.machineID, "machine-id", def, "Keep or generate a new machine ID: keep or new")
	cmd.Flags().StringVar(&id.hostKeys, "host-keys", def, "Keep or generate new SSH host keys: keep or new")
}

func (id *identity) validate() error {
	if !keepOrNew(id.machineID) || !keepOrNew(id.hostKeys) {
		return usageErr(errors.New("--machine-id and --host-keys accept keep or new"))
	}
	return nil
}

// ask asks for what the flags of cmd didn't say.
func (id *identity) ask(cmd *cobra.Command) error {
	var err error
	if !cmd.Flags().Changed("machine-id") {
		if id.machineID, err = prompt("Machine ID: keep or new?", id.machineID, keepOrNew); err != nil {
			return err
		}
	}
	if !cmd.Flags().Changed("host-keys") {
		id.hostKeys, err = prompt("SSH host keys: keep or new?", id.hostKeys, keepOrNew)
	}
	return err
}

func keepOrNew(s string) bool { return s == "keep" || s == "new" }

// importBox sends the export in to the daemon, to make box name of.
func importBox(in io.Reader, name string, id identity) error {
	if err := id.validate(); err != nil {
		return err
	}
	q := url.Values{"machine_id": {id.machineID}, "host_keys": {id.hostKeys}}
	if name != "" {
		q.Set("name", boxName(name))
	}
	body, err := apiClient().Stream("POST", "/v1/boxes/import?"+q.Encode(), in)
	if err != nil {
		return err
	}
	defer body.Close()
	var got api.Imported
	if err := json.NewDecoder(body).Decode(&got); err != nil {
		return err
	}
	fmt.Println(shortName(got.Name))
	fmt.Fprintf(os.Stderr, "Start it with: cradle box start %s\n", shortName(got.Name))
	return nil
}

// openExport opens the export file args name, or stdin, and says which
// box it holds if it can tell without reading stdin.
func openExport(args []string) (in io.ReadCloser, from string, err error) {
	if len(args) == 0 || args[0] == "-" {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			return nil, "", usageErr(errors.New("pass a file or pipe an export on stdin"))
		}
		return os.Stdin, "", nil
	}
	f, err := os.Open(args[0])
	if err != nil {
		return nil, "", err
	}
	a, err := archive.NewReader(f)
	if err == nil {
		from = a.Manifest.Name
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, "", fmt.Errorf("%s: %w", args[0], err)
	}
	return f, from, nil
}

// interactive says whether to ask for what flags left out: there is a
// terminal to ask on, and stdin isn't carrying data.
func interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

var stdin = bufio.NewReader(os.Stdin)

// prompt asks question on stderr until the answer is ok, or empty for def.
func prompt(question, def string, ok func(string) bool) (string, error) {
	for {
		fmt.Fprintf(os.Stderr, "%s [%s] ", question, def)
		line, err := stdin.ReadString('\n')
		if err != nil {
			return "", err
		}
		answer := strings.TrimSpace(line)
		if answer == "" {
			return def, nil
		}
		if ok(answer) {
			return answer, nil
		}
	}
}

func exportStream(name string, creds bool) (io.ReadCloser, error) {
	path := "/v1/boxes/" + url.PathEscape(name) + "/export"
	if creds {
		path += "?credentials=yes"
	}
	return apiClient().Stream("GET", path, nil)
}

func askYes(question string) (bool, error) {
	answer, err := prompt(question+" (y/n)", "n", func(s string) bool { return s == "y" || s == "n" })
	return answer == "y", err
}
