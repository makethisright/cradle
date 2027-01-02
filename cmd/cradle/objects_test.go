package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
)

// fakeDaemon answers the CLI: get has the answers to GETs by path, and every
// other request gets null. It returns those other requests, each as "<method>
// <path> <body>".
func fakeDaemon(t *testing.T, get map[string]string) *[]string {
	t.Helper()
	// t.TempDir contains the test's name, which can be too long for a socket.
	dir, err := os.MkdirTemp("", "cradle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, get[r.URL.String()])
			return
		}
		body, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.String()+" "+string(body)))
		io.WriteString(w, "null")
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	t.Setenv("CRADLE_SOCKET", socket)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRADLE_TENANT", "acme")
	return &got
}

func TestObjectCommands(t *testing.T) {
	const dev = `[{"kind":"network","name":"dev.acme","settings":[]}]`
	const lab = `[{"kind":"network","name":"dev.acme"},{"kind":"network","name":"lab.acme"}]`
	for _, c := range []struct {
		args, networks string
		want           []string
		err            string
	}{
		{args: "box create web --image i --cpu 2 --memory 4G --autostart --env A=1 --env B=2 --start", networks: dev, want: []string{
			`POST /v1/objects/box/web.acme [{"key":"Image","value":"i"},{"key":"Network","value":"dev"},{"key":"CPU","value":"2"},{"key":"Memory","value":"4G"},{"key":"Env","value":"A=1"},{"key":"Env","value":"B=2"},{"key":"Autostart","value":"yes"}]`,
			`POST /v1/boxes/web.acme/start`,
		}},
		{args: "box create web --network lab", networks: lab, want: []string{`POST /v1/objects/box/web.acme [{"key":"Network","value":"lab"}]`}},
		{args: "box create web", networks: lab, err: "pass --network: dev, lab"},
		{args: "box create web", networks: "[]", err: "tenant acme has no network"},
		{args: "box set web.default --disk 20G --env= --autostart=false", want: []string{`PATCH /v1/objects/box/web.default {"Autostart":null,"DiskSize":["20G"],"Env":[]}`}},
		{args: "box set web", err: "nothing to change"},
		{args: "box remove web", want: []string{"DELETE /v1/objects/box/web.acme"}},
		{args: "box remove web --purge", want: []string{"DELETE /v1/objects/box/web.acme?purge=yes"}},
		{args: "portal create web --mode audit", want: []string{`POST /v1/objects/portal/web.acme [{"key":"Mode","value":"audit"}]`}},
		{args: "portal set web --mode enforce --reason locked", want: []string{`POST /v1/portals/web.acme/mode {"mode":"enforce","reason":"locked"}`}},
		{args: "portal delete web", want: []string{"DELETE /v1/objects/portal/web.acme"}},
		{args: "attach dev portal:web", want: []string{`PUT /v1/objects/network/dev.acme/routes {"service":"portal:web"}`}},
		{args: "attach portal:web direct", want: []string{`PUT /v1/objects/portal/web.acme/routes {"service":"direct"}`}},
		{args: "service create vpn --unit vpn.service --exit wg0", want: []string{
			`POST /v1/objects/service/vpn.acme [{"key":"Unit","value":"vpn.service"},{"key":"Exit","value":"wg0"}]`,
		}},
		{args: "service create api --type inject --upstream https://a.com/v1 --scheme Bearer --value-file /etc/../etc/key", want: []string{
			`POST /v1/objects/service/api.acme [{"key":"Type","value":"inject"},{"key":"Upstream","value":"https://a.com/v1"},{"key":"ValueFile","value":"/etc/key"},{"key":"Scheme","value":"Bearer"}]`,
		}},
		{args: "service create wg --type wireguard --config-file secret:wg --dns 10.64.0.1", want: []string{
			`POST /v1/objects/service/wg.acme [{"key":"Type","value":"wireguard"},{"key":"ConfigFile","value":"secret:wg"},{"key":"DNS","value":"10.64.0.1"}]`,
		}},
		{args: "service create gh --type github --client-id Ov23li123 --client-secret-file secret:gh-sec --scopes repo,read:org", want: []string{
			`POST /v1/objects/service/gh.acme [{"key":"Type","value":"github"},{"key":"ClientID","value":"Ov23li123"},{"key":"ClientSecretFile","value":"secret:gh-sec"},{"key":"Scopes","value":"repo,read:org"}]`,
		}},
		{args: "service set api --value-file secret:key", want: []string{`PATCH /v1/objects/service/api.acme {"ValueFile":["secret:key"]}`}},
		{args: "secret set key testdata/none", err: "no such file"},
		{args: "secret unset key", want: []string{"DELETE /v1/secrets/key.acme"}},
		{args: "service set api --scheme=", want: []string{`PATCH /v1/objects/service/api.acme {"Scheme":[]}`}},
		{args: "service restart api", want: []string{"POST /v1/objects/service/api.acme/restart"}},
		{args: "service create lan --direct --uplink eth0", want: []string{
			`POST /v1/objects/service/lan.acme [{"key":"Kind","value":"direct"},{"key":"Uplink","value":"eth0"}]`,
		}},
		{args: "service delete lan", want: []string{"DELETE /v1/objects/service/lan.acme"}},
		{args: "network create dev", want: []string{"POST /v1/objects/network/dev.acme []"}},
		{args: "network delete dev", want: []string{"DELETE /v1/objects/network/dev.acme"}},
		{args: "attach dev direct", want: []string{`PUT /v1/objects/network/dev.acme/routes {"service":"direct"}`}},
		{args: "attach service:vpn direct default --replace", want: []string{
			`PUT /v1/objects/service/vpn.acme/routes {"service":"direct","names":["default"],"replace":true}`,
		}},
		{args: "detach dev vpn a.com b.com", want: []string{"DELETE /v1/objects/network/dev.acme/routes?name=a.com&name=b.com&service=vpn"}},
		{args: "tenant create lab", want: []string{"POST /v1/tenants/lab"}},
		{args: "tenant delete lab", want: []string{"DELETE /v1/tenants/lab"}},
		{args: "request approve #3", want: []string{"POST /v1/requests/3/approve"}},
		{args: "request deny 3", want: []string{"POST /v1/requests/3/deny"}},
		{args: "request deny 3/../4", err: "invalid request id"},
		{args: "token create web app --expires never --note x", want: []string{`POST /v1/tokens {"note":"x","box":"web.acme","port":"app"}`}},
		{args: "token create --allow approve --expires never", want: []string{`POST /v1/tokens {"action":"approve","tenant":"acme"}`}},
		{args: "token create web --allow approve", err: "not a box"},
		{args: "token create --tenant lab --allow admin --expires never", want: []string{`POST /v1/tokens {"action":"admin","tenant":"lab"}`}},
		{args: "token create web --allow admin", err: "not a box"},
		{args: "token create", err: "pass --tenant, or a box"},
		{args: "grant add oidc:alice --tenant lab --endpoint public", want: []string{`POST /v1/grants {"to":"oidc:alice","tenant":"lab","endpoints":["public"]}`}},
		{args: "grant add token:3 web --tenant lab", err: "pass --tenant, or a box"},
		{args: "grant remove #3", want: []string{"DELETE /v1/grants/3"}},
		{args: "token delete token:3", want: []string{"DELETE /v1/tokens/3"}},
		{args: "credential unset web ssh-key", want: []string{"DELETE /v1/credentials/ssh-key?box=web.acme"}},
	} {
		t.Run(c.args, func(t *testing.T) {
			got := fakeDaemon(t, map[string]string{"/v1/objects/network?tenant=acme": c.networks})
			cmd := rootCmd()
			cmd.SetArgs(strings.Fields(c.args))
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("got %v, want %q", err, c.err)
			}
			if !slices.Equal(*got, c.want) {
				t.Errorf("got  %q\nwant %q", *got, c.want)
			}
		})
	}
}

func TestTypeSettings(t *testing.T) {
	got := typeSettings([]conf.ServiceType{
		{Name: "a", About: "one", Settings: []conf.TypeSetting{{Key: "ValueFile", Usage: "x", Required: true, File: true}}},
		{Name: "b", About: "two", Settings: []conf.TypeSetting{{Key: "ValueFile", Usage: "y", File: true}, {Key: "Port", Usage: "z"}}},
	})
	want := []setting{
		{flag: "type", key: "Type", usage: "Run a prefab instead of units: a is one; b is two", oneOf: []string{"a", "b"}},
		{flag: "value-file", key: "ValueFile", usage: "a: x, as secret:<secret> or a file on the host (required); b: y, as secret:<secret> or a file on the host", file: true},
		{flag: "port", key: "Port", usage: "b: z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestCompleteRoute(t *testing.T) {
	fakeDaemon(t, map[string]string{
		"/v1/objects/network": `[{"name":"dev.acme","settings":[{"key":"Route","value":"default service:direct"},{"key":"Route","value":"a.com service:vpn"},{"key":"Route","value":"b.com service:vpn"}]},{"name":"dev.default"}]`,
		"/v1/objects/service": `[{"name":"vpn.acme"},{"name":"other.default"}]`,
	})
	for _, c := range []struct {
		existing   bool
		args, want string
	}{
		{false, "", "dev dev.default service:vpn service:other.default"},
		{false, "dev", "direct vpn"},
		{false, "dev.default", "direct other"},
		{true, "dev", "direct vpn"},
		{true, "dev vpn", "a.com b.com"},
		{true, "dev vpn a.com", "b.com"},
	} {
		got, _ := completeRoute(c.existing)(nil, strings.Fields(c.args), "")
		if strings.Join(got, " ") != c.want {
			t.Errorf("existing %t, %q: got %q, want %q", c.existing, c.args, got, c.want)
		}
	}
}

func TestRunCLIExitCodes(t *testing.T) {
	fakeDaemon(t, map[string]string{"/v1/objects/network?tenant=acme": "[]"})
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"-V"}, 0},
		{[]string{"--version"}, 0},
		{[]string{"box"}, 0},
		{[]string{"box", "help"}, 0},
		{[]string{"--unknown-flag"}, 2},
		{[]string{"nonexistent"}, 2},
		{[]string{"box", "ls"}, 2},
		{[]string{"box", "typo"}, 2},
		{[]string{"network", "rm", "dev"}, 2},
		{[]string{"token", "new", "web"}, 2},
		{[]string{"box", "list", "--tenant", "a", "-A"}, 2},
		{[]string{"box", "duplicate", "--machine-id", "bad", "a", "b"}, 2},
		{[]string{"box", "import", "--machine-id", "bad", "/nope"}, 2},
		{[]string{"daemon", "--endpoint", "not-an-endpoint"}, 2},
		{[]string{"run", "web"}, 2},
		{[]string{"run", "web", "echo", "hi"}, 2},
		{[]string{"box", "set"}, 2},
		{[]string{"box", "set", "web"}, 2},
		{[]string{"set", "web"}, 2},
		{[]string{"request", "deny", "not-a-number"}, 2},
		{[]string{"box", "create", "web"}, 1},
		{[]string{"create", "web"}, 1},
	} {
		if got := runCLI(tc.args); got != tc.want {
			t.Errorf("runCLI(%q) = %d, want %d", tc.args, got, tc.want)
		}
	}
}

func TestBoxFallbackAndHiddenShellAlias(t *testing.T) {
	got := fakeDaemon(t, map[string]string{
		"/v1/objects/network?tenant=acme": `[{"kind":"network","name":"dev.acme","settings":[]}]`,
		"/v1/boxes":                       `[{"name":"web.acme","state":{"phase":"running"}}]`,
	})
	for _, args := range [][]string{
		{"start", "web"},
		{"set", "web", "--memory", "4G"},
		{"remove", "web", "--purge"},
	} {
		if code := runCLI(args); code != 0 {
			t.Fatalf("runCLI(%q) = %d, want 0", args, code)
		}
	}
	want := []string{
		`POST /v1/boxes/web.acme/start`,
		`PATCH /v1/objects/box/web.acme {"Memory":["4G"]}`,
		`DELETE /v1/objects/box/web.acme?purge=yes`,
	}
	if !slices.Equal(*got, want) {
		t.Errorf("got  %q\nwant %q", *got, want)
	}

	// `cradle shell` and `cradle shell --root` reach the exec endpoint.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"shell", "web"}, "/v1/boxes/web.acme/exec"},
		{[]string{"shell", "--root", "web", "id"}, "/v1/boxes/web.acme/exec"},
	} {
		*got = nil
		_ = runCLI(tc.args) // fakeDaemon returns 200 instead of 101 Switching Protocols
		if len(*got) != 1 || !strings.Contains((*got)[0], tc.want) {
			t.Errorf("runCLI(%q) requests = %q, want %q", tc.args, *got, tc.want)
		}
	}

	root := rootCmd()
	for _, tc := range []struct {
		in, want []string
	}{
		{[]string{"shell", "web"}, []string{"box", "shell", "web"}},
		{[]string{"help", "start"}, []string{"help", "box", "start"}},
		{[]string{"help", "shell"}, []string{"help", "box", "shell"}},
		{[]string{"__complete", "start", ""}, []string{"__complete", "box", "start", ""}},
		{[]string{"__complete", "sh"}, []string{"__complete", "sh"}},
		{[]string{"run", "start", "box", "web"}, []string{"run", "start", "box", "web"}},
		{[]string{"nonexistent"}, []string{"nonexistent"}},
	} {
		if args := fallbackBox(root, tc.in); !slices.Equal(args, tc.want) {
			t.Errorf("fallbackBox(%q) = %q, want %q", tc.in, args, tc.want)
		}
	}

	// Completion for `cradle start <TAB>` resolves boxes; `cradle sh<TAB>` does not expose `shell`.
	var compOut strings.Builder
	compCmd := rootCmd()
	compCmd.SetOut(&compOut)
	compCmd.SetErr(io.Discard)
	compCmd.SetArgs(fallbackBox(compCmd, []string{"__complete", "start", ""}))
	if err := compCmd.Execute(); err != nil {
		t.Fatalf("__complete start: %v", err)
	}
	if !strings.Contains(compOut.String(), "web\trunning") {
		t.Errorf("__complete start output = %q, want box completion", compOut.String())
	}

	compOut.Reset()
	compCmd = rootCmd()
	compCmd.SetOut(&compOut)
	compCmd.SetErr(io.Discard)
	compCmd.SetArgs(fallbackBox(compCmd, []string{"__complete", "sh"}))
	if err := compCmd.Execute(); err != nil {
		t.Fatalf("__complete sh: %v", err)
	}
	if strings.Contains(compOut.String(), "shell") {
		t.Errorf("__complete sh leaked shell alias: %q", compOut.String())
	}

	// `cradle help start` shows box start help.
	var helpOut strings.Builder
	helpCmd := rootCmd()
	helpCmd.SetOut(&helpOut)
	helpCmd.SetArgs(fallbackBox(helpCmd, []string{"help", "start"}))
	if err := helpCmd.Execute(); err != nil {
		t.Fatalf("help start: %v", err)
	}
	if !strings.Contains(helpOut.String(), "cradle box start <box>") {
		t.Errorf("help start output = %q", helpOut.String())
	}

	for _, helpArgs := range [][]string{{"box", "--help"}, {"box", "run", "--help"}} {
		var buf strings.Builder
		cmd := rootCmd()
		cmd.SetOut(&buf)
		cmd.SetArgs(helpArgs)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%q: %v", helpArgs, err)
		}
		if strings.Contains(buf.String(), "shell") || strings.Contains(buf.String(), "Aliases:") {
			t.Errorf("%q unexpectedly exposed shell alias:\n%s", helpArgs, buf.String())
		}
	}
}
