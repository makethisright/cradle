package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/servicetype/wireguard"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/version"
)

// admins has the tenants of every visitor.
type admins []string

func (a admins) Admin(*http.Request) (map[string]string, error) {
	by := map[string]string{}
	for _, t := range a {
		by[t] = "token:1"
	}
	return by, nil
}

// testPanel has the tenants default and acme. In default, box web is in the
// network dev, which reaches service api and, through vpn, everything else.
func testPanel(t *testing.T, who admins) (*objects.Objects, *boxes.Boxes, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	echo := conf.ServiceType{
		Name:     "echo",
		Settings: []conf.TypeSetting{{Key: "Key", File: true}, {Key: "Word"}},
		Process: func(map[string]string) (conf.Process, error) {
			return conf.Process{Program: "echo", Hosts: []string{"up.com"}}, nil
		},
	}
	st, err := state.Open(filepath.Join(dir, "state.db"), echo, wireguard.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
		States: func(units ...string) (out []string, err error) {
			for _, u := range units {
				out = append(out, map[string]string{"wg.service": "failed"}[u])
				if out[len(out)-1] == "" {
					out[len(out)-1] = "active"
				}
			}
			return out, nil
		},
	}
	bx := &boxes.Boxes{Objects: objs, Run: rn}
	bx.Describe(func(boxes []api.Box) error {
		for i := range boxes {
			if boxes[i].Name == "web.default" {
				boxes[i].Unresponsive = true
				boxes[i].Metrics = &api.Metrics{
					Load: [3]float64{0.5, 0.25, 0.1}, MemTotal: 2 << 30, MemAvailable: 1 << 30,
					Disks: map[string]api.Disk{"root": {Size: 50 << 30, Free: 25 << 30}},
				}
				boxes[i].Route = &api.Route{
					URLs:      map[string]string{"app.web.default.x.test": "https://app.web.default.x.test/"},
					Endpoints: map[string]string{"app.web.default.x.test": "local"},
					PortNames: map[string]string{"app.web.default.x.test": "app"},
				}
			}
		}
		return nil
	})
	secrets := secret.New(secret.Store{Dir: filepath.Join(dir, "secrets")}, objs, objs, echo, wireguard.Type)
	image, bin := filepath.Join(dir, "disks", "web.default", "image.json"), t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := errors.Join(os.WriteFile(filepath.Join(bin, "zfs"), []byte("#!/bin/sh\n"), 0o755), os.MkdirAll(filepath.Dir(image), 0o700), os.WriteFile(image, []byte(`{"credentials": ["key", "other"], "credential_about": {"key": "<i>a key</i>"}}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	creds := credential.New(credential.Store{Dir: filepath.Join(dir, "credentials")}, objs, bx)
	object := func(kind, name string, settings ...string) conf.Object {
		o := conf.Object{Kind: kind, Name: name}
		for _, s := range settings {
			k, v, _ := strings.Cut(s, "=")
			o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
		}
		return o
	}
	if _, err := objs.Apply(core.Change{
		AddTenants: []string{"acme"},
		Put: []conf.Object{
			object(conf.KindNetwork, "dev.default", "Route=default service:vpn", "Route=api.cyac.internal service:api", "Route=b.com service:api"),
			object(conf.KindNetwork, "dev.acme"),
			object(conf.KindBox, "web.default", "Image=i", "Network=dev", "Env=KEY=hunter2"),
			object(conf.KindBox, "other.acme", "Image=i", "Network=dev"),
			object(conf.KindService, "api.default", "Type=echo"),
			object(conf.KindService, "vpn.default", "Unit=wg.service", "Exit=wg0", "Route=default service:direct"),
			object(conf.KindService, "idle.default", "Unit=wg2.service"),
		},
		AddRules: []core.Rule{core.Expose("local", "web.default", "app", 80, true), core.Expose("gone", "web.default", "app", 80, false)},
	}); err != nil {
		t.Fatal(err)
	}
	bx.Report("web.default", api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "<b>boom</b>"})
	mux := http.NewServeMux()
	files := fstest.MapFS{
		"panel.html": {Data: []byte("<!doctype html><title>panel</title>")},
		"panel.js":   {Data: []byte("console.log('panel');")},
		"panel.css":  {Data: []byte("body{}")},
	}
	New(objs, &firewall.Firewall{Objects: objs}, objs, bx, who, secrets, creds, echo, wireguard.Type).WithFiles(files).Routes(nil, mux)
	return objs, bx, mux
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", Path+path, nil))
	return w
}

func graphOf(t *testing.T, h http.Handler, tenant string) (g Graph) {
	t.Helper()
	w := get(h, "/graph?tenant="+tenant)
	if err := json.Unmarshal(w.Body.Bytes(), &g); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return g
}

func TestGraph(t *testing.T) {
	_, _, h := testPanel(t, admins{"default", "acme"})
	got := graphOf(t, h, "")
	want := Graph{
		Tenants: []string{"acme", "default"}, Tenant: "acme", Version: version.String(), DefaultImage: conf.DefaultImage,
		Nodes: []*Node{
			{ID: "box:other.acme", Kind: "box", Name: "other", Status: "stopped", Detail: got.Nodes[0].Detail, Settings: []api.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}, Actions: []string{"start", "edit", "remove"}},
			{ID: "network:dev.acme", Kind: "network", Name: "dev", Detail: "sealed", Actions: []string{"route"}},
			{ID: "network:default.acme", Kind: "network", Name: "default", Detail: "sealed", Actions: []string{"route"}},
			{ID: "service:direct.acme", Kind: "service", Name: "direct", Detail: "internet", Route: "default", Direct: true},
		},
		Edges: []*Edge{{From: "box:other.acme", To: "network:dev.acme", Kind: edgeMember}},
		Types: []conf.ServiceType{
			{Name: "echo", Settings: []conf.TypeSetting{{Key: "Key", File: true}, {Key: "Word"}}},
			{Name: "wireguard", About: wireguard.Type.About, Exit: "wg0", Settings: []conf.TypeSetting{{Key: "ConfigFile", Usage: wireguard.Type.Settings[0].Usage, Required: true, File: true, Multiline: true}}},
		},
		Secrets: []api.Secret{}, Credentials: []api.Credential{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s", must(json.Marshal(got)))
	}

	got = graphOf(t, h, "default")
	type summary struct{ Detail, Status, Problems string }
	nodes := map[string]summary{}
	for _, n := range got.Nodes {
		if n.Kind == conf.KindBox {
			n.Detail = "" // its address
		}
		nodes[n.ID] = summary{n.Detail, n.Status, strings.Join(n.Problems, " ")}
	}
	if want := map[string]summary{
		"endpoint:gone":              {},
		"endpoint:local":             {},
		"box:web.default":            {"", "stopping: cleaning up", "<b>boom</b> Box doesn't respond."},
		"network:default.default":    {"sealed", "", ""},
		"network:dev.default":        {"", "", ""},
		"service:api.default":        {"echo", "running", "No route to up.com."},
		"service:direct.default":     {"internet", "", ""},
		"service:idle.default":       {"wg2.service", "running", ""},
		"service:vpn.default":        {"exit wg0", "not running", "wg.service is not running (failed)."},
		"missing:api.default:up.com": {"", "no route", ""},
	}; !reflect.DeepEqual(nodes, want) {
		t.Errorf("nodes %+v", nodes)
	}
	if web := got.Nodes[slices.IndexFunc(got.Nodes, func(n *Node) bool { return n.ID == "box:web.default" })]; web.Metrics == nil || web.Metrics.MemTotal != 2<<30 {
		t.Errorf("web metrics = %+v", web.Metrics)
	}
	var edges []string
	for _, e := range got.Edges {
		edges = append(edges, string(must(json.Marshal(e))))
	}
	slices.Sort(edges)
	if want := []string{
		`{"from":"box:web.default","to":"network:dev.default","kind":"member"}`,
		`{"from":"endpoint:gone","to":"box:web.default","kind":"port","names":[{"name":"app","port":80}],"problems":["Port app isn't served, because the daemon has no endpoint gone."]}`,
		`{"from":"endpoint:local","to":"box:web.default","kind":"port","names":[{"name":"app","port":80,"url":"https://app.web.default.x.test/","public":true}]}`,
		`{"from":"network:dev.default","to":"service:api.default","kind":"route","names":[{"name":"api.cyac.internal"},{"name":"b.com"}]}`,
		`{"from":"network:dev.default","to":"service:vpn.default","kind":"route","names":[{"name":"default"}]}`,
		`{"from":"service:api.default","to":"missing:api.default:up.com","kind":"missing"}`,
		`{"from":"service:vpn.default","to":"service:direct.default","kind":"route","names":[{"name":"default"}]}`,
	}; !slices.Equal(edges, want) {
		t.Errorf("edges %s", strings.Join(edges, "\n"))
	}
	if body := get(h, "/graph?tenant=default").Body.String(); strings.Contains(body, "hunter2") || !strings.Contains(body, `{"key":"Env","value":"KEY"}`) {
		t.Errorf("Env: %s", body)
	}
}

// The graph is there without what the host can't tell.
func TestGraphWithoutStates(t *testing.T) {
	objs, bx, h := testPanel(t, admins{"default"})
	objs.States = func(...string) ([]string, error) { return nil, errors.New("no bus") }
	bx.Describe(func([]api.Box) error { return errors.New("boom") })
	g := graphOf(t, h, "default")
	if len(g.Problems) != 2 || len(g.Nodes) != 10 {
		t.Errorf("%s", must(json.Marshal(g)))
	}
	if web := g.Nodes[slices.IndexFunc(g.Nodes, func(n *Node) bool { return n.ID == "box:web.default" })]; !slices.Contains(web.Actions, actionStop) {
		t.Errorf("running box without list entry should still offer stop: %v", web.Actions)
	}
	for _, e := range g.Edges {
		if len(e.Problems) > 0 {
			t.Errorf("%s", must(json.Marshal(e)))
		}
	}
}

func TestAccess(t *testing.T) {
	_, _, nobody := testPanel(t, nil)
	_, _, acme := testPanel(t, admins{"acme"})
	for _, c := range []struct {
		h    http.Handler
		path string
		code int
	}{
		{nobody, "", http.StatusForbidden},
		{nobody, "/graph", http.StatusForbidden},
		{acme, "", http.StatusOK},
		{acme, "/panel.js", http.StatusOK},
		{acme, "/graph", http.StatusOK},
		{acme, "/graph?tenant=default", http.StatusNotFound},
		{acme, "/graph?tenant=nope", http.StatusNotFound},
	} {
		if w := get(c.h, c.path); w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.path, w.Code, c.code)
		}
	}
	if csp := get(acme, "").Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}

	// Without panel files, asset routes return 404.
	noFiles := http.NewServeMux()
	New(nil, nil, nil, nil, admins{"acme"}, nil, nil).WithFiles(nil).Routes(nil, noFiles)
	for _, p := range []string{"", "/panel.js", "/panel.css"} {
		if w := get(noFiles, p); w.Code != http.StatusNotFound {
			t.Errorf("without files %q: %d, want 404", p, w.Code)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
