package units

import (
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/conf/conftest"
)

var update = flag.Bool("update", false, "rewrite testdata/units.golden")

// TestGenerate renders testdata/conf and compares every file and symlink
// with testdata/units.golden, which is meant to be read in review.
func TestGenerate(t *testing.T) {
	objs := conftest.Objects(t, "testdata/conf")
	c, probs := conf.Build(objs, conf.ServiceType{
		Name:     "test",
		Settings: []conf.TypeSetting{{Key: "Text"}, {Key: "File", File: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{Program: "program", Args: []string{"-text", s["Text"]}, Files: map[string]string{"-file": s["File"]}}, nil
		},
	})
	o := Generate(c, probs, "/bin/cradle")
	for _, names := range []map[string]string{o.Files, o.Symlinks} {
		for name := range names {
			if !ours.MatchString(name) {
				t.Errorf("%s isn't recognized as cradle's", name)
			}
		}
	}

	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(o.Files)) {
		b.WriteString("==> " + name + " <==\n" + o.Files[name] + "\n")
	}
	for _, name := range slices.Sorted(maps.Keys(o.Symlinks)) {
		b.WriteString("==> " + name + " -> " + o.Symlinks[name] + "\n")
	}
	golden := filepath.Join("testdata", "units.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("output differs from %s; run go test ./internal/units -update and review the diff", golden)
	}
}

// Sync replaces what differs, removes what is gone, and leaves other
// software's units alone.
func TestSync(t *testing.T) {
	dir := t.TempDir()
	others := []string{"cradle.service", "cradle-relay-home.service", "vpn.service", "web.service.d/override.conf"}
	for _, name := range others {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sync := func(o Output, wantStale []string, wantChanged bool) {
		t.Helper()
		if stale, err := o.Stale(dir); err != nil || !slices.Equal(stale, wantStale) {
			t.Errorf("Stale = %v, %v; want %v", stale, err, wantStale)
		}
		if changed, err := o.Sync(dir); err != nil || changed != wantChanged {
			t.Errorf("Sync = %v, %v; want %v", changed, err, wantChanged)
		}
	}
	o := Output{
		Files: map[string]string{
			"cradle.target": "x", "cradle-box@a.service": "y", "cradle-netns@vpn.service": "z",
			"vpn.service.d/50-cradle.conf": "z", "web.service.d/50-cradle.conf": "z",
		},
		Symlinks: map[string]string{"cradle.target.wants/cradle-box@a.service": "../cradle-box@a.service"},
	}
	sync(o, nil, true)
	sync(o, nil, false)
	if got, err := os.ReadFile(filepath.Join(dir, "cradle.target.wants", "cradle-box@a.service")); err != nil || string(got) != "y" {
		t.Errorf("symlink resolves to %q, %v", got, err)
	}

	o = Output{Files: map[string]string{"cradle.target": "x", "cradle-box@a.service": "new"}}
	sync(o, []string{"cradle-netns@vpn.service", "vpn.service", "web.service"}, true)
	if got, _ := os.ReadFile(filepath.Join(dir, "cradle-box@a.service")); string(got) != "new" {
		t.Errorf("cradle-box@a.service contains %q", got)
	}
	var left []string
	filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, path); rel != "." {
			left = append(left, rel)
		}
		return err
	})
	want := append(others, "cradle.target", "cradle-box@a.service", "web.service.d")
	slices.Sort(want)
	slices.Sort(left)
	if !slices.Equal(left, want) {
		t.Errorf("dir contains %v, want %v", left, want)
	}
}

func TestGenerateOneshotExit(t *testing.T) {
	wg := conf.ServiceType{
		Name:     "wireguard",
		Exit:     "wg0",
		Settings: []conf.TypeSetting{{Key: "ConfigFile", Required: true, File: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{
				Program:  "cradle-wg",
				Args:     []string{"up", "wg0"},
				Stop:     []string{"down", "wg0"},
				Files:    map[string]string{"config": s["ConfigFile"]},
				NetAdmin: true,
			}, nil
		},
	}
	c, probs := conf.Build([]conf.Object{
		{Kind: conf.KindService, Name: "mullvad.default", Settings: []conf.Setting{
			{Key: "Type", Value: "wireguard"},
			{Key: "ConfigFile", Value: "secret:mullvad"},
			{Key: "Route", Value: "default service:direct"},
		}},
	}, wg)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	o := Generate(c, probs, "/bin/cradle")
	got := o.Files["cradle-service@mullvad.default.service"]
	for _, want := range []string{
		"Type=oneshot\n",
		"RemainAfterExit=yes\n",
		"StartLimitIntervalSec=0\n\n[Service]\n",
		"TimeoutStartSec=10\n",
		"Restart=on-failure\n",
		"RestartSec=5\n",
		"ExecStart=/bin/cradle-wg up wg0 %d/config\n",
		"ExecStop=/bin/cradle-wg down wg0\n",
		"AmbientCapabilities=CAP_NET_ADMIN\n",
		"CapabilityBoundingSet=CAP_NET_ADMIN\n",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK\n",
		"LoadCredential=config:" + conf.SecretsDir + "/default/mullvad\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestGenerateOwnDNS(t *testing.T) {
	inj := conf.ServiceType{
		Name:     "inject",
		Settings: []conf.TypeSetting{{Key: "Upstream", Required: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{
				Program: "cradle-inject",
				Args:    []string{"-upstream", s["Upstream"]},
				OwnDNS:  true,
			}, nil
		},
	}
	c, probs := conf.Build([]conf.Object{
		{Kind: conf.KindService, Name: "api.default", Settings: []conf.Setting{
			{Key: "Type", Value: "inject"},
			{Key: "Upstream", Value: "https://example.com"},
			{Key: "Route", Value: "default service:direct"},
		}},
	}, inj)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	o := Generate(c, probs, "/bin/cradle")
	drop := o.Files["cradle-service@api.default.service.d/50-cradle.conf"]
	if strings.Contains(drop, "BindReadOnlyPaths=") || strings.Contains(drop, "/etc/resolv.conf") {
		t.Errorf("OwnDNS service drop-in should not bind-mount /etc/resolv.conf:\n%s", drop)
	}
	if !strings.Contains(drop, "After=cradle-dns@default.service\n") {
		t.Errorf("OwnDNS service drop-in missing dns ordering:\n%s", drop)
	}
}

func TestBrokenPortalUnit(t *testing.T) {
	portalName := conf.FullName("bad", conf.DefaultTenant)
	u := Name(conf.KindPortal, portalName)
	c, _ := conf.Build(nil)
	o := Generate(c, []conf.Problem{{Kind: conf.KindPortal, Name: portalName, Err: errors.New("bad mode")}}, "/bin/cradle")
	if _, ok := o.Files[u]; !ok {
		t.Fatalf("missing broken portal unit %s", u)
	}
	if !ours.MatchString(u) {
		t.Fatalf("%s does not match ours", u)
	}

	dir := t.TempDir()
	if changed, err := o.Sync(dir); err != nil || !changed {
		t.Fatalf("Sync broken portal: changed=%v err=%v", changed, err)
	}

	empty := Generate(c, nil, "/bin/cradle")
	if stale, err := empty.Stale(dir); err != nil || !slices.Equal(stale, []string{u}) {
		t.Fatalf("Stale = %v, %v; want [%s]", stale, err, u)
	}
	if changed, err := empty.Sync(dir); err != nil || !changed {
		t.Fatalf("Sync empty: changed=%v err=%v", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, u)); !os.IsNotExist(err) {
		t.Errorf("%s still exists: %v", u, err)
	}
}

func TestProcessStateWebAndDefaultHost(t *testing.T) {
	c, probs := conf.Build([]conf.Object{{
		Kind: conf.KindService, Name: "gh.acme",
		Settings: []conf.Setting{{Key: "Type", Value: "web"}, {Key: "Secret", Value: "secret:gh"}},
	}}, conf.ServiceType{
		Name:     "web",
		Settings: []conf.TypeSetting{{Key: "Secret", File: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{
				Program:         "cradle-github",
				Args:            []string{"-client-id", "abc"},
				Files:           map[string]string{"-client-secret-file": s["Secret"]},
				StateFlag:       "-state-dir",
				WebFlag:         "-web-socket",
				DefaultHostFlag: "-host",
				OwnDNS:          true,
			}, nil
		},
	})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	o := Generate(c, probs, "/bin/cradle")
	got := o.Files["cradle-service@gh.acme.service"]
	for _, want := range []string{
		"ExecStart=/bin/cradle-github -client-id abc -client-secret-file %d/client-secret-file -host gh.cyac.internal -state-dir /var/lib/cradle-service/gh.acme -web-socket /run/cradle-service/gh.acme/web.sock",
		"LoadCredential=client-secret-file:/var/lib/cradle/secrets/acme/gh",
		"StateDirectory=cradle-service/gh.acme",
		"StateDirectoryMode=0700",
		"RuntimeDirectory=cradle-service/gh.acme",
		"RuntimeDirectoryMode=0700",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("unit missing %q:\n%s", want, got)
		}
	}
	drop := o.Files["cradle-service@gh.acme.service.d/50-cradle.conf"]
	if strings.Contains(drop, "/etc/resolv.conf") {
		t.Errorf("OwnDNS service drop-in should not bind-mount /etc/resolv.conf:\n%s", drop)
	}
}
