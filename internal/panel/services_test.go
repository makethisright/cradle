package panel

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
)

// settingsOf are those of a service, or nil if there is none.
func settingsOf(objs *objects.Objects, service string) []string {
	o, _ := must(objs.Load()).Object(conf.KindService, service)
	var out []string
	for _, s := range o.Settings {
		out = append(out, s.Key+"="+s.Value)
	}
	return out
}

// secretsOf lists each secret of tenant with the services that use it.
func secretsOf(t *testing.T, h http.Handler, tenant string) []string {
	t.Helper()
	var out []string
	for _, s := range graphOf(t, h, tenant).Secrets {
		out = append(out, strings.Join(append([]string{s.Name}, s.Services...), " "))
	}
	return out
}

// noService makes the test fail if body is accepted, or leaves a secret.
func noService(t *testing.T, body string, code int) {
	t.Helper()
	objs, _, h := testPanel(t, admins{"default"})
	w := post(h, "/services", body)
	if got := settingsOf(objs, "new.default"); w.Code != code || got != nil || secretsOf(t, h, "default") != nil {
		t.Errorf("%d %s: %q", w.Code, w.Body, got)
	}
}

func TestAddService(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default", "acme"})
	if w := post(h, "/services", `{"tenant":"default","name":"new","type":"echo","settings":{"Key":"secret:k","Word":""},"secrets":{"k":"hunter2"},"via":"vpn","networks":["dev"]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got, want := settingsOf(objs, "new.default"), []string{"Type=echo", "Key=secret:k", "Route=default service:vpn"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	if got := routesOf(t, objs, conf.KindNetwork, "dev.default"); !slices.Contains(got, "new.cyac.internal service:new") {
		t.Errorf("%q", got)
	}
	if got := secretsOf(t, h, "default"); !slices.Equal(got, []string{"k.default new.default"}) {
		t.Errorf("%q", got)
	}

	// The names are of the tenant.
	if w := post(h, "/services", `{"tenant":"acme","name":"new","type":"echo","settings":{"Key":"secret:k"},"secrets":{"k":"x"},"via":"direct","networks":["dev"]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := routesOf(t, objs, conf.KindNetwork, "dev.acme"); !slices.Equal(got, []string{"new.cyac.internal service:new"}) {
		t.Errorf("%q", got)
	}
	if got := secretsOf(t, h, "acme"); !slices.Equal(got, []string{"k.acme new.acme"}) {
		t.Errorf("%q", got)
	}
}

func TestAddServiceRefused(t *testing.T) {
	for name, c := range map[string]struct {
		change string // merged into a body that works
		code   int
	}{
		"path":                  {`{"settings":{"Key":"/etc/shadow"}}`, 400},
		"path as a secret":      {`{"settings":{"Key":"secret:../k"}}`, 400},
		"another's secret":      {`{"settings":{"Key":"secret:k.acme"}}`, 400},
		"no secret":             {`{"settings":{"Key":"secret:nope"}}`, 400},
		"unit":                  {`{"settings":{"Unit":"sshd.service"}}`, 400},
		"exit":                  {`{"settings":{"Exit":"wg0"}}`, 400},
		"another line":          {`{"settings":{"Word":"a\nUnit=sshd.service"}}`, 400},
		"no such type":          {`{"type":"nope"}`, 400},
		"no type":               {`{"type":""}`, 400},
		"no such network":       {`{"networks":["dev","nope"]}`, 400},
		"another's network":     {`{"networks":["dev.acme"]}`, 400},
		"no such exit":          {`{"via":"nope"}`, 400},
		"no exit":               {`{"via":""}`, 400},
		"another's exit":        {`{"via":"direct.acme"}`, 400},
		"through itself":        {`{"via":"new"}`, 400},
		"another's name":        {`{"name":"new.acme"}`, 400},
		"another tenant":        {`{"tenant":"acme"}`, 404},
		"another's new secret":  {`{"secrets":{"k":"x","k.acme":"x"}}`, 400},
		"empty new secret":      {`{"secrets":{"k":""}}`, 400},
		"too large a secret":    {`{"secrets":{"k":"` + strings.Repeat("x", 64<<10+1) + `"}}`, 400},
		"more than one, one no": {`{"secrets":{"k":"x","l":""}}`, 400},
	} {
		t.Run(name, func(t *testing.T) {
			body := map[string]any{
				"tenant": "default", "name": "new", "type": "echo", "settings": map[string]string{"Key": "secret:k"},
				"secrets": map[string]string{"k": "x"}, "via": "direct", "networks": []string{"dev"},
			}
			if err := json.Unmarshal([]byte(c.change), &body); err != nil {
				t.Fatal(err)
			}
			noService(t, string(must(json.Marshal(body))), c.code)
		})
	}

	// What exists stays as it is.
	objs, _, h := testPanel(t, admins{"default"})
	if w := post(h, "/secrets", `{"tenant":"default","name":"k","value":"x"}`); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	for _, body := range []string{
		`{"tenant":"default","name":"vpn","type":"echo","via":"direct"}`,
		`{"tenant":"default","name":"api","type":"echo","via":"direct"}`,
		`{"tenant":"default","name":"new","type":"echo","settings":{"Key":"secret:k"},"secrets":{"k":"y"},"via":"direct"}`,
	} {
		if w := post(h, "/services", body); w.Code != 400 || !strings.Contains(w.Body.String(), "already exists") {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if got := secretsOf(t, h, "default"); !slices.Equal(got, []string{"k.default"}) || settingsOf(objs, "new.default") != nil {
		t.Errorf("%q", got)
	}
}

func TestChangeService(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default"})
	routes := core.Change{AddRules: []core.Rule{{From: core.Ref{Kind: conf.KindService, Name: "api.default"}, Name: "up.com", To: core.Ref{Kind: conf.KindService, Name: "direct.default"}}}}
	must(objs.Apply(routes))
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/services/api.default", `{"settings":{"Key":"secret:k","Word":"a"},"secrets":{"k":"x"}}`, 200},
		{"/services/api.default", `{"settings":{"Key":"/etc/shadow"}}`, 400},
		{"/services/api.default", `{"settings":{"Key":"secret:l","Word":"a\nb"},"secrets":{"l":"x"}}`, 400},
		{"/services/api.default", `{"settings":{"Route":"default service:direct"}}`, 400},
		{"/services/vpn.default", `{"settings":{}}`, 400},
		{"/services/nope.default", `{"settings":{}}`, 400},
		{"/services/api.acme", `{"settings":{}}`, 404},
		{"/services/vpn.default/remove", "", 400},
		{"/services/api.default/remove", "", 400}, // dev has routes to it
		{"/services/api.acme/remove", "", 404},
	} {
		if w := post(h, c.path, c.body); w.Code != c.code {
			t.Errorf("%s %s: %d %s", c.path, c.body, w.Code, w.Body)
		}
	}
	if got := settingsOf(objs, "api.default"); !slices.Equal(got, []string{"Type=echo", "Route=up.com service:direct", "Key=secret:k", "Word=a"}) {
		t.Errorf("%q", got)
	}
	if got := secretsOf(t, h, "default"); !slices.Equal(got, []string{"k.default api.default"}) {
		t.Errorf("%q", got)
	}

	post(h, "/routes", `{"from":"network:dev.default","changes":[{"name":"b.com","was":"api"},{"name":"api.cyac.internal","was":"api"}]}`)
	if w := post(h, "/services/api.default/remove", ""); w.Code != http.StatusOK || settingsOf(objs, "api.default") != nil {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// A service with a file of the host is only shown.
func TestServiceWithPath(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default"})
	must(objs.Apply(core.Change{Put: []conf.Object{{Kind: conf.KindService, Name: "path.default", Settings: []conf.Setting{{Key: "Type", Value: "echo"}, {Key: "Key", Value: "/run/key"}}}}}))
	for _, path := range []string{"/services/path.default", "/services/path.default/remove"} {
		if w := post(h, path, `{"settings":{"Key":""}}`); w.Code != 400 || !strings.Contains(w.Body.String(), "only cradle") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, n := range graphOf(t, h, "default").Nodes {
		if n.Kind != conf.KindService {
			continue
		}
		if got := slices.Contains(n.Actions, actionEdit); got != (n.Name == "api") {
			t.Errorf("%s: %q", n.ID, n.Actions)
		}
	}
}

func TestSecrets(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	objs, _, h := testPanel(t, admins{"default"})
	var systemctl []string
	objs.Systemctl = func(args ...string) error {
		if args[0] == "try-restart" {
			systemctl = append(systemctl, strings.Join(args, " "))
		}
		return nil
	}
	var answers strings.Builder
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/secrets/k.default", `{"value":"hunter2"}`, 400}, // there is none
		{"/secrets", `{"tenant":"default","name":"k","value":"hunter2"}`, 200},
		{"/secrets", `{"tenant":"default","name":"k","value":"hunter2"}`, 400}, // there is one
		{"/services/api.default", `{"settings":{"Key":"secret:k"}}`, 200},
		{"/secrets/k.default", `{"value":"hunter2"}`, 200},
		{"/secrets/k.default/remove", "", 400}, // api uses it
		{"/secrets", `{"tenant":"default","name":"l","value":"hunter2"}`, 200},
		{"/secrets/l.default/remove", "", 200},
		{"/secrets/l.default/remove", "", 400},
		{"/secrets", `{"tenant":"default","name":"l.acme","value":"hunter2"}`, 400},
		{"/secrets", `{"tenant":"acme","name":"l","value":"hunter2"}`, 404},
		{"/secrets/k.acme", `{"value":"hunter2"}`, 404},
		{"/secrets/k.acme/remove", "", 404},
		{"/secrets/..%2Fk", `{"value":"hunter2"}`, 404},
	} {
		w := post(h, c.path, c.body)
		if w.Code != c.code {
			t.Errorf("%s %s: %d %s", c.path, c.body, w.Code, w.Body)
		}
		answers.Write(w.Body.Bytes())
	}
	if want := []string{"try-restart --no-block cradle-service@api.default.service"}; !slices.Equal(systemctl, want) {
		t.Errorf("%q", systemctl)
	}
	answers.WriteString(get(h, "/graph").Body.String())
	if !strings.Contains(log.String(), "secret replaced") || strings.Contains(log.String()+answers.String(), "hunter2") {
		t.Errorf("log:\n%s\nanswers:\n%s", &log, &answers)
	}
}

// If the host doesn't follow a new service, both it and its secret are saved.
func TestServiceNotApplied(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default"})
	objs.Observe(core.Observer{Changed: func(*core.Event) error { return errors.New("boom") }})
	w := post(h, "/services", `{"tenant":"default","name":"new","type":"echo","settings":{"Key":"secret:k"},"secrets":{"k":"x"},"via":"direct"}`)
	if got := secretsOf(t, h, "default"); w.Code != 500 || !slices.Equal(got, []string{"k.default new.default"}) {
		t.Errorf("%d %s: %q", w.Code, w.Body, got)
	}
}

func TestWireGuardService(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default", "acme"})
	const validWG = "[Interface]\nPrivateKey = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\nAddress = 10.64.0.2/32\nDNS = 10.64.0.1\n\n[Peer]\nPublicKey = BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA=\nAllowedIPs = 0.0.0.0/0\nEndpoint = 198.51.100.1:51820\n"
	wgBody := func(extra map[string]any) string {
		body := map[string]any{
			"tenant":   "default",
			"name":     "mullvad",
			"type":     "wireguard",
			"settings": map[string]string{"ConfigFile": "secret:mullvad", "DNS": "10.64.0.1"},
			"secrets":  map[string]string{"mullvad": validWG},
			"via":      "direct",
		}
		for k, v := range extra {
			body[k] = v
		}
		return string(must(json.Marshal(body)))
	}

	// Rejects invalid wg-quick configs, host paths, explicit Exit=, bad DNS, and
	// replacing a network's default route without replace:true — leaving no secret.
	for name, extra := range map[string]map[string]any{
		"bad wg config":          {"secrets": map[string]string{"mullvad": "[Interface]\nPrivateKey = K\n"}},
		"hook in wg config":      {"secrets": map[string]string{"mullvad": "[Interface]\nAddress = 10.0.0.2/32\nPostUp = id\n"}},
		"host path":              {"settings": map[string]string{"ConfigFile": "/etc/wg/mullvad.conf"}},
		"explicit exit":          {"settings": map[string]string{"ConfigFile": "secret:mullvad", "Exit": "wg0"}},
		"bad dns":                {"settings": map[string]string{"ConfigFile": "secret:mullvad", "DNS": "nope"}},
		"existing default route": {"networks": []string{"dev"}},
	} {
		t.Run(name, func(t *testing.T) {
			if w := post(h, "/services", wgBody(extra)); w.Code != 400 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if got := settingsOf(objs, "mullvad.default"); got != nil || secretsOf(t, h, "default") != nil {
				t.Errorf("left state behind: settings=%q secrets=%q", got, secretsOf(t, h, "default"))
			}
		})
	}

	// DNS= is still rejected on non-exit types.
	if w := post(h, "/services", `{"tenant":"default","name":"new","type":"echo","settings":{"Key":"secret:k","DNS":"1.1.1.1"},"secrets":{"k":"x"},"via":"direct"}`); w.Code != 400 {
		t.Fatalf("DNS on non-exit: %d %s", w.Code, w.Body)
	}

	// Creates a WireGuard exit replacing dev's default route when replace:true is set.
	if w := post(h, "/services", wgBody(map[string]any{"networks": []string{"dev"}, "replace": true})); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got, want := settingsOf(objs, "mullvad.default"), []string{"Type=wireguard", "ConfigFile=secret:mullvad", "DNS=10.64.0.1", "Route=default service:direct"}; !slices.Equal(got, want) {
		t.Errorf("settings = %q, want %q", got, want)
	}
	if got := routesOf(t, objs, conf.KindNetwork, "dev.default"); !slices.Contains(got, "default service:mullvad") || slices.Contains(got, "default service:vpn") {
		t.Errorf("dev routes = %q", got)
	}
	if got := secretsOf(t, h, "default"); !slices.Equal(got, []string{"mullvad.default mullvad.default"}) {
		t.Errorf("secrets = %q", got)
	}

	// Graph exposes it as an editable exit service with Route="default".
	g := graphOf(t, h, "default")
	i := slices.IndexFunc(g.Nodes, func(n *Node) bool { return n.ID == "service:mullvad.default" })
	if i < 0 {
		t.Fatal("missing service:mullvad.default in graph")
	}
	n := g.Nodes[i]
	if n.Route != conf.DefaultRoute || n.Detail != "wireguard" || !slices.Contains(n.Actions, actionEdit) || !slices.Contains(n.Actions, actionRemove) {
		t.Errorf("node = %+v", n)
	}

	// Another prefab service can route via the WireGuard exit.
	if w := post(h, "/services", `{"tenant":"default","name":"prox","type":"echo","settings":{"Key":"secret:k"},"secrets":{"k":"x"},"via":"mullvad"}`); w.Code != http.StatusOK {
		t.Fatalf("via wireguard: %d %s", w.Code, w.Body)
	}
	if got := routesOf(t, objs, conf.KindService, "prox.default"); !slices.Equal(got, []string{"default service:mullvad"}) {
		t.Errorf("prox routes = %q", got)
	}

	// Replacing the secret rejects invalid wg-quick config and accepts a valid one.
	if w := post(h, "/secrets/mullvad.default", `{"value":"not a wg config"}`); w.Code != 400 {
		t.Errorf("invalid replace: %d %s", w.Code, w.Body)
	}
	if w := post(h, "/secrets/mullvad.default", string(must(json.Marshal(map[string]string{"value": validWG})))); w.Code != http.StatusOK {
		t.Errorf("valid replace: %d %s", w.Code, w.Body)
	}

	// Editing DNS works and clearing it removes DNS=.
	if w := post(h, "/services/mullvad.default", `{"settings":{"ConfigFile":"secret:mullvad","DNS":""}}`); w.Code != http.StatusOK {
		t.Fatalf("edit DNS: %d %s", w.Code, w.Body)
	}
	if got, want := settingsOf(objs, "mullvad.default"), []string{"Type=wireguard", "ConfigFile=secret:mullvad", "Route=default service:direct"}; !slices.Equal(got, want) {
		t.Errorf("after edit = %q, want %q", got, want)
	}

	// Creates a WireGuard exit in acme without replacing any default route.
	if w := post(h, "/services", wgBody(map[string]any{"tenant": "acme", "networks": []string{"dev"}})); w.Code != http.StatusOK {
		t.Fatalf("acme wg: %d %s", w.Code, w.Body)
	}
	if got := routesOf(t, objs, conf.KindNetwork, "dev.acme"); !slices.Equal(got, []string{"default service:mullvad"}) {
		t.Errorf("dev.acme routes = %q", got)
	}

	// Removing mullvad once nothing routes to it succeeds.
	if w := post(h, "/services/prox.default/remove", ""); w.Code != http.StatusOK {
		t.Fatalf("remove prox: %d %s", w.Code, w.Body)
	}
	if w := post(h, "/routes", `{"from":"network:dev.default","changes":[{"name":"default","was":"mullvad","to":"direct"}]}`); w.Code != http.StatusOK {
		t.Fatalf("move default: %d %s", w.Code, w.Body)
	}
	if w := post(h, "/services/mullvad.default/remove", ""); w.Code != http.StatusOK || settingsOf(objs, "mullvad.default") != nil {
		t.Errorf("remove mullvad: %d %s", w.Code, w.Body)
	}
}
