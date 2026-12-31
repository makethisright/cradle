// Package serviceweb forwards authenticated proxy requests under
// /__cradle/services/<name>/ to a prefab service's web Unix socket.
package serviceweb

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/units"
)

// Path is the URL prefix on the pages endpoint for service web UIs (such as
// OAuth authorization callbacks).
const Path = "/__cradle/services"

// Openers authenticates requests to service web pages and builds their public
// URLs.
type Openers interface {
	// TenantOpeners returns the caller identity for each tenant where they hold
	// a live tenant-level open grant on the pages endpoint.
	TenantOpeners(r *http.Request) (map[string]string, error)
	// URL returns the public URL for path on the pages endpoint, or empty if none.
	URL(path string) string
}

// Plugin is a core.Plugin that proxies /__cradle/services/<name>/ to each web-
// enabled prefab service's Unix socket.
type Plugin struct {
	objects core.Objects
	openers Openers
	// Socket resolves a service's full name to its web Unix socket path.
	// Defaults to units.ServiceWebSocket.
	Socket func(name string) string
	// StateRoot is the parent of systemd's StateDirectory= (default "/var/lib").
	// When a service is removed, its persisted state under cradle-service/<name>
	// is deleted so a recreated service cannot inherit an old OAuth token or CA.
	StateRoot string
}

// New returns a serviceweb Plugin. If openers is nil, no web routes are
// registered, though state cleanup on service removal still runs.
func New(objects core.Objects, openers Openers) *Plugin {
	p := &Plugin{objects: objects, openers: openers, Socket: units.ServiceWebSocket, StateRoot: "/var/lib"}
	objects.Observe(core.Observer{Changed: p.changed})
	return p
}

// changed deletes persisted StateDirectory contents for removed services after
// the change has been saved and applied (so a failed removal never wipes state,
// and a recreated service or tenant never inherits a previous login).
func (p *Plugin) changed(ev *core.Event) error {
	if p.StateRoot == "" {
		return nil
	}
	for _, k := range ev.Remove {
		if k.Kind != conf.KindService || !conf.ValidFullName(k.Name) {
			continue
		}
		// With DynamicUser=yes, systemd stores StateDirectory=cradle-service/<name>
		// at <StateRoot>/private/cradle-service/<name> with a symlink at
		// <StateRoot>/cradle-service/<name>. Remove both cleanly.
		for _, dir := range []string{
			filepath.Join(p.StateRoot, "cradle-service", k.Name),
			filepath.Join(p.StateRoot, "private", "cradle-service", k.Name),
		} {
			if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (p *Plugin) Routes(_, pages *http.ServeMux) {
	if p.openers == nil {
		return
	}
	pages.HandleFunc("GET "+Path+"/{name}", p.redirect)
	pages.HandleFunc(Path+"/{name}/{rest...}", p.forward)
}

func (p *Plugin) Run(context.Context) error { return nil }

func (p *Plugin) authorize(w http.ResponseWriter, r *http.Request) (name, who string, ok bool) {
	name = r.PathValue("name")
	if !conf.ValidFullName(name) {
		http.NotFound(w, r)
		return "", "", false
	}
	by, err := p.openers.TenantOpeners(r)
	if err != nil {
		slog.Error("service web auth", "service", name, "error", err)
		http.Error(w, "the daemon failed", http.StatusInternalServerError)
		return "", "", false
	}
	who = by[conf.TenantOf(name)]
	if who == "" {
		http.Error(w, "tenant open permission required", http.StatusForbidden)
		return "", "", false
	}
	st, err := p.objects.Load()
	if err != nil {
		slog.Error("service web load", "service", name, "error", err)
		http.Error(w, "the daemon failed", http.StatusInternalServerError)
		return "", "", false
	}
	svc := st.Config.Services[name]
	if svc == nil || svc.Process == nil || svc.Process.WebFlag == "" {
		http.NotFound(w, r)
		return "", "", false
	}
	return name, who, true
}

func (p *Plugin) redirect(w http.ResponseWriter, r *http.Request) {
	name, _, ok := p.authorize(w, r)
	if !ok {
		return
	}
	target := Path + "/" + name + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (p *Plugin) forward(w http.ResponseWriter, r *http.Request) {
	name, who, ok := p.authorize(w, r)
	if !ok {
		return
	}
	prefix := Path + "/" + name
	sock := p.Socket(name)
	baseURL := p.openers.URL(prefix)
	if baseURL == "" && r.Host != "" {
		baseURL = "https://" + r.Host + prefix
	}
	rp := &httputil.ReverseProxy{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			subPath := strings.TrimPrefix(pr.In.URL.Path, prefix)
			if subPath == "" {
				subPath = "/"
			}
			var subRaw string
			if pr.In.URL.RawPath != "" {
				subRaw = strings.TrimPrefix(pr.In.URL.RawPath, prefix)
				if subRaw == "" {
					subRaw = "/"
				}
			}
			pr.SetURL(&url.URL{Scheme: "http", Host: "service"})
			pr.Out.URL.Path = subPath
			pr.Out.URL.RawPath = subRaw
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Set("X-Cradle-User", who)
			pr.Out.Header.Set("X-Cradle-Service", name)
			if baseURL != "" {
				pr.Out.Header.Set("X-Cradle-Base-URL", baseURL)
			} else {
				pr.Out.Header.Del("X-Cradle-Base-URL")
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Warn("forwarding to service web socket", "service", name, "socket", sock, "error", err)
			http.Error(w, "service "+name+" is unavailable", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

var _ core.Plugin = (*Plugin)(nil)
