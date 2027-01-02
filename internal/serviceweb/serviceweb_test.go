package serviceweb

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

type fakeObjects struct {
	core.Objects
	state    *core.State
	observer core.Observer
}

func (f *fakeObjects) Load() (*core.State, error) { return f.state, nil }
func (f *fakeObjects) Observe(o core.Observer)    { f.observer = o }

type fakeOpeners struct {
	by   map[string]string
	base string
}

func (f fakeOpeners) TenantOpeners(*http.Request) (map[string]string, error) { return f.by, nil }
func (f fakeOpeners) URL(path string) string                                 { return f.base + path }

func TestForward(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "web.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s?%s user=%s svc=%s base=%s",
			r.Method, r.URL.Path, r.URL.RawQuery,
			r.Header.Get("X-Cradle-User"), r.Header.Get("X-Cradle-Service"), r.Header.Get("X-Cradle-Base-URL"))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	st := &core.State{Config: &conf.Config{Services: map[string]*conf.Service{
		"github.default": {Name: "github.default", Process: &conf.Process{Program: "cradle-github", WebFlag: "-web-socket"}},
		"github.acme":    {Name: "github.acme", Process: &conf.Process{Program: "cradle-github", WebFlag: "-web-socket"}},
		"inject.default": {Name: "inject.default", Process: &conf.Process{Program: "cradle-inject"}},
	}}}
	objs := &fakeObjects{state: st}
	p := New(objs, fakeOpeners{by: map[string]string{"default": "token:1"}, base: "https://boxes.example.com"})
	p.Socket = func(name string) string {
		if name == "github.default" {
			return sock
		}
		return filepath.Join(t.TempDir(), "missing.sock")
	}
	mux := http.NewServeMux()
	p.Routes(http.NewServeMux(), mux)

	// Authorized forward strips prefix and injects trusted headers.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/github.default/callback?code=abc&state=xyz", nil)
	req.Header.Set("X-Cradle-User", "spoofed")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	want := "GET /callback?code=abc&state=xyz user=token:1 svc=github.default base=https://boxes.example.com/__cradle/services/github.default"
	if rec.Body.String() != want {
		t.Errorf("got %q, want %q", rec.Body.String(), want)
	}

	// Bare service path redirects to trailing slash.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/github.default", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/__cradle/services/github.default/" {
		t.Errorf("redirect: status %d loc %q", rec.Code, rec.Header().Get("Location"))
	}

	// Unqualified service name returns 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/github/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unqualified name: status %d, want 404", rec.Code)
	}

	// Cross-tenant service is forbidden (caller only has default tenant open).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/github.acme/", nil))
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-tenant: status %d, want 403", rec.Code)
	}

	// Service without WebFlag returns 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/inject.default/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("non-web service: status %d, want 404", rec.Code)
	}

	// Non-existent service returns 404 for authorized tenant.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/nope.default/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing service: status %d, want 404", rec.Code)
	}

	// Down service returns 502.
	p.Socket = func(string) string { return filepath.Join(t.TempDir(), "down.sock") }
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "https://boxes.example.com/__cradle/services/github.default/", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "unavailable") {
		t.Errorf("down service: status %d body %q", rec.Code, rec.Body.String())
	}
}

func TestRemoveCleansStateDir(t *testing.T) {
	objs := &fakeObjects{state: &core.State{Config: &conf.Config{}}}
	p := New(objs, nil)
	root := t.TempDir()
	p.StateRoot = root

	privDir := filepath.Join(root, "private", "cradle-service", "github.default")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privDir, "token.json"), []byte(`{"access_token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "cradle-service")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "github.default")
	if err := os.Symlink(privDir, link); err != nil {
		t.Fatal(err)
	}

	if objs.observer.Remove != nil {
		t.Error("cleanup should run in Changed (after save/apply), not Remove")
	}
	if err := objs.observer.Changed(&core.Event{Remove: []conf.Key{{Kind: conf.KindService, Name: "github.default"}}}); err != nil {
		t.Fatalf("Changed: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("symlink still exists: %v", err)
	}
	if _, err := os.Stat(privDir); !os.IsNotExist(err) {
		t.Errorf("private state dir still exists: %v", err)
	}
}
