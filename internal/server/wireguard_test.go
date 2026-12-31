package server

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/servicetype/wireguard"
	"github.com/makethisright/cradle/internal/state"
)

// The API checks a secret that a service of Type=wireguard uses, and doesn't
// wait for the service, which can take long to start.
func TestWireGuard(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"), wireguard.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle"}
	s := &Server{Objects: objs, Boxes: &boxes.Boxes{Objects: objs, Run: rn}, Run: rn}
	s.Plugins = []core.Plugin{secret.New(secrets(s), objs, objs, wireguard.Type)}
	f := fakeSystemctl(s)
	h := handler(s)

	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	valid := api.SetSecret{Value: []byte("[Interface]\nPrivateKey = " + key + "\nAddress = 10.64.0.2/32\n[Peer]\nPublicKey = " + key + "\n")}
	other := api.SetSecret{Value: []byte("[\"hunter2\"]")}
	const service = "/v1/objects/service/vpn.default"
	settings := []api.Setting{{Key: "Type", Value: "wireguard"}, {Key: "ConfigFile", Value: "secret:vpn"}}

	mustCall(t, h, "PUT", "/v1/secrets/vpn.default", other, nil)
	if err := refused(t, s, "POST", service, settings); !strings.Contains(err, "want [Interface] or [Peer]") || strings.Contains(err, "hunter2") {
		t.Errorf("existing secret: %s", err)
	}
	mustCall(t, h, "PUT", "/v1/secrets/vpn.default", valid, nil)
	mustCall(t, h, "POST", service, settings, nil)
	if err := refused(t, s, "PUT", "/v1/secrets/vpn.default", other); !strings.Contains(err, "secret vpn.default can't be ConfigFile= of service vpn.default") {
		t.Errorf("replaced secret: %s", err)
	}

	f.calls = nil
	mustCall(t, h, "PUT", "/v1/secrets/vpn.default", valid, nil)
	if want := []string{"try-restart --no-block cradle-service@vpn.default.service"}; !slices.Equal(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}

	// A service whose secret is no longer valid can still be edited.
	if err := secrets(s).Set("vpn.default", other.Value); err != nil {
		t.Fatal(err)
	}
	mustCall(t, h, "PATCH", service, api.Patch{"DNS": {"10.64.0.1"}}, nil)

	// The router of a tenant with a running one starts the service.
	add(t, s, conf.KindNetwork, "dev.default")
	started(t, s, "router/default")
	f.calls = nil
	mustCall(t, h, "PUT", "/v1/objects/network/dev.default/routes", api.Attach{Service: "vpn"}, nil)
	if want := "start --no-block cradle-attach@vpn.default.service"; !slices.Contains(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}
}
