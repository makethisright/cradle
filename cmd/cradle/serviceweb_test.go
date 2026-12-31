package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/server"
	"github.com/makethisright/cradle/internal/serviceweb"
	"github.com/makethisright/cradle/internal/state"
)

// TestServiceWebThroughProxy exercises the full proxy -> link -> daemon ->
// serviceweb -> service Unix socket path, verifying tenant-level open auth,
// OAuth callback navigation, cookie handling, and CSRF protection.
func TestServiceWebThroughProxy(t *testing.T) {
	dir := must(os.MkdirTemp("", "cradle-svcweb"))
	t.Cleanup(func() { os.RemoveAll(dir) })
	site := link.Site{Domain: "x.test"}

	// Fake service web socket (like cradle-github's -web-socket).
	svcSock := filepath.Join(dir, "github-web.sock")
	svcLn := must(net.Listen("unix", svcSock))
	t.Cleanup(func() { svcLn.Close() })
	svcHTTP := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cookies []string
		for _, c := range r.Cookies() {
			cookies = append(cookies, c.Name+"="+c.Value)
		}
		fmt.Fprintf(w, "%s %s?%s user=%s svc=%s base=%s cookies=%s",
			r.Method, r.URL.Path, r.URL.RawQuery,
			r.Header.Get("X-Cradle-User"),
			r.Header.Get("X-Cradle-Service"),
			r.Header.Get("X-Cradle-Base-URL"),
			strings.Join(cookies, ","))
	})}
	go svcHTTP.Serve(svcLn)
	t.Cleanup(func() { svcHTTP.Close() })

	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run"), Runtime: fakeRuntime{socket: filepath.Join(dir, "mcp")}}
	objs := &objects.Objects{
		State: must(state.Open(filepath.Join(dir, "state.db"), serviceTypes...)), Run: rn,
		Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"),
		Cradle: "/bin/cradle", Systemctl: func(...string) error { return nil },
		States: func(...string) ([]string, error) { return nil, nil },
	}
	bx, fw := &boxes.Boxes{Objects: objs, Run: rn}, &firewall.Firewall{Objects: objs}
	px := must(proxyplugin.New(proxyplugin.Options{
		Endpoints: []proxyplugin.Endpoint{{Name: "local", Site: site}}, Pages: "local",
	}, objs, fw, bx, must(grants.Open(filepath.Join(dir, "tokens.db")))))
	sw := serviceweb.New(objs, px)
	sw.Socket = func(name string) string {
		if name == "github.default" {
			return svcSock
		}
		return filepath.Join(dir, "missing.sock")
	}

	must(objs.Apply(core.Change{Put: []conf.Object{
		{Kind: conf.KindNetwork, Name: "dev.default"},
		{Kind: conf.KindBox, Name: "a.default", Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}},
		{Kind: conf.KindService, Name: "github.default", Settings: []conf.Setting{
			{Key: "Type", Value: "github"},
			{Key: "ClientID", Value: "Ov23li123"},
			{Key: "ClientSecretFile", Value: "/etc/gh-secret"},
		}},
	}}))

	daemonAPI, pages := (&server.Server{Objects: objs, Boxes: bx, Run: rn, Plugins: []core.Plugin{px, sw}}).Handlers()
	linkLn := must(net.Listen("unix", filepath.Join(dir, "link")))
	t.Cleanup(func() { linkLn.Close() })
	go link.Serve(linkLn, px.Sources(pages)["local"])

	// Mint a tenant-level open token and a box-only open token.
	makeToken := func(allow api.Allow) api.Token {
		t.Helper()
		b, _ := json.Marshal(api.NewToken{Allow: allow})
		rec := httptest.NewRecorder()
		daemonAPI.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/tokens", bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("create token: %d %s", rec.Code, rec.Body.String())
		}
		var tok api.Token
		must(0, json.Unmarshal(rec.Body.Bytes(), &tok))
		return tok
	}
	tenantTok := makeToken(api.Allow{Tenant: "default"})
	boxTok := makeToken(api.Allow{Box: "a.default"})

	cache := proxy.NewCache(site, link.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "link"))
	}))
	sessions := must(auth.NewSessions(make([]byte, 32)))
	p := proxy.New(cache, sessions, token.New(cache.Token))

	// Helper to send a request to the proxy with a cookie jar.
	jar := must(cookiejar.New(nil))
	do := func(req *http.Request) *httptest.ResponseRecorder {
		for _, c := range jar.Cookies(req.URL) {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		jar.SetCookies(req.URL, rec.Result().Cookies())
		return rec
	}

	// 1. Box-scoped open token cannot open service web UI.
	req := httptest.NewRequest("GET", "https://x.test/__cradle/services/github.default/", nil)
	req.Header.Set("Authorization", "Bearer "+boxTok.Secret)
	if rec := do(req); rec.Code != http.StatusForbidden {
		t.Fatalf("box-only token: got %d, want 403", rec.Code)
	}

	// 2. Tenant-level open token logs in via token login link, getting a session cookie.
	loginReq := httptest.NewRequest("GET", tenantTok.Login, nil)
	loginReq.Header.Set("Sec-Fetch-Site", "none")
	loginReq.Header.Set("Sec-Fetch-Mode", "navigate")
	loginReq.Header.Set("Sec-Fetch-Dest", "document")
	if rec := do(loginReq); rec.Code != http.StatusSeeOther {
		t.Fatalf("token login: got %d, want 303", rec.Code)
	}

	// 3. Browser with tenant-open session reaches /__cradle/services/github.default/.
	statusReq := httptest.NewRequest("GET", "https://x.test/__cradle/services/github.default/", nil)
	statusReq.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := do(statusReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("status page: got %d: %s", rec.Code, rec.Body.String())
	}
	wantPrefix := "GET /? user=token:1 svc=github.default base=https://x.test/__cradle/services/github.default cookies="
	if rec.Body.String() != wantPrefix {
		t.Errorf("got %q, want %q", rec.Body.String(), wantPrefix)
	}

	// 4. Cross-site GET callback from GitHub passes proxy with session + OAuth state cookie,
	//    while __Host-cradle_session is stripped before reaching the service.
	cbReq := httptest.NewRequest("GET", "https://x.test/__cradle/services/github.default/callback?code=c1&state=s1", nil)
	cbReq.Header.Set("Sec-Fetch-Site", "cross-site")
	cbReq.Header.Set("Sec-Fetch-Mode", "navigate")
	cbReq.Header.Set("Sec-Fetch-Dest", "document")
	cbReq.AddCookie(&http.Cookie{Name: "__Host-github_oauth_state", Value: "s1"})
	rec = do(cbReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("OAuth callback: got %d: %s", rec.Code, rec.Body.String())
	}
	wantCB := "GET /callback?code=c1&state=s1 user=token:1 svc=github.default base=https://x.test/__cradle/services/github.default cookies=__Host-github_oauth_state=s1"
	if rec.Body.String() != wantCB {
		t.Errorf("callback got %q, want %q", rec.Body.String(), wantCB)
	}

	// 5. Cross-site POST (e.g. CSRF from a box) is refused by the proxy.
	csrfReq := httptest.NewRequest("POST", "https://x.test/__cradle/services/github.default/disconnect", nil)
	csrfReq.Header.Set("Sec-Fetch-Site", "same-site")
	csrfReq.Header.Set("Origin", "https://app.a.x.test")
	if rec := do(csrfReq); rec.Code != http.StatusForbidden {
		t.Errorf("CSRF POST: got %d, want 403", rec.Code)
	}
}
