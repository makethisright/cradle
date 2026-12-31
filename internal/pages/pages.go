// Package pages has the HTML pages of the proxy and of the daemon's plugins.
// By default it serves minimal built-in HTML pages; Load replaces them with
// themed pages from a directory (such as cradle-pages).
package pages

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
)

// DefaultDir is the fallback filesystem location for cradle-pages.
const DefaultDir = "/usr/share/cradle/pages"

// EnvDir is the environment variable naming the cradle-pages directory.
const EnvDir = "CRADLE_PAGES"

var (
	defaultSplash = []byte(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex"><title>cradle</title></head>
<body><p>[ cradle ]</p></body>
</html>
`)
	defaultLogin = template.Must(template.New("login.html").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex"><title>Log in</title></head>
<body>
<p>{{.Host}}</p>
<h1>Log in</h1>
<p><span>{{.Code}}</span> <span>{{.Status}}</span></p>
{{with .Error}}<p><strong>No access</strong>: {{.}}</p>{{end}}
{{range .Methods}}{{if .Field}}<form method="post" action="{{.URL}}">
<input type="text" name="username" value="{{$.Host}}" autocomplete="username" hidden>
<label for="{{.Field}}">{{.Label}}</label>
<input id="{{.Field}}" name="{{.Field}}" type="password" required autofocus autocomplete="current-password" spellcheck="false">
<button type="submit">Connect</button>
</form>{{else}}<div><a href="{{.URL}}">{{.Label}}</a></div>{{end}}{{end}}
</body>
</html>
`))
	defaultUnavailable = template.Must(template.New("unavailable.html").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex">{{if .Retry}}
<meta http-equiv="refresh" content="10">{{end}}<title>Box unavailable</title></head>
<body>
<p>{{.Host}}</p>
<h1>Box unavailable</h1>
<p><span>{{.Code}}</span> <span>{{.Status}}</span></p>
<p><a href="">Reconnect</a>{{if .Retry}} Retrying every 10s{{end}}</p>
</body>
</html>
`))
	defaultRequests = template.Must(template.New("requests.html").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex"><title>Access requests</title></head>
<body>
<main>
<p>{{.Host}}</p>
<h1>Access requests</h1>
{{with .Error}}<p><strong>Failed</strong>: {{.}}</p>{{end}}
{{with .Access.Request}}<section>
<h2>Request {{.ID}}</h2>
<dl>
<div><dt>Box</dt><dd><code>{{.Box}}</code></dd></div>
<div><dt>DNS names</dt><dd><ul>{{range .Names}}<li><code>{{.}}</code></li>{{end}}</ul></dd></div>
<div><dt>Through service</dt><dd><code>{{.Service}}</code></dd></div>
<div><dt>Reason given by the box</dt><dd><p>{{.Reason}}</p></dd></div>
<div><dt>Requested</dt><dd>{{.Created.UTC.Format "2006-01-02 15:04 UTC"}}</dd></div>
<div><dt>Status</dt><dd>{{.Status}}{{with .By}} by {{.}}{{end}}{{if not .Decided.IsZero}}, {{.Decided.UTC.Format "2006-01-02 15:04 UTC"}}{{end}}{{with .Note}}<p>{{.}}</p>{{end}}</dd></div>
</dl>
{{if eq .Status "pending"}}
<p>Approving gives the names to <strong>every box</strong> of network <code>{{.Network}}</code>:</p>
<ul>{{range $.Access.Boxes}}<li><code>{{.}}</code></li>{{end}}</ul>
<form method="post" action="{{$.Action}}"><input type="hidden" name="id" value="{{.ID}}">
<button type="submit" name="do" value="approve">Approve</button>
<button type="submit" name="do" value="deny">Deny</button>
</form>
{{end}}
</section>{{end}}
<section>
<h2>{{if .Access.Request}}Other pending requests{{else}}Pending requests{{end}}</h2>
{{if .Access.Pending}}<table><thead><tr><th>Request</th><th>Box</th><th>DNS names</th><th>Service</th></tr></thead><tbody>
{{range .Access.Pending}}<tr><td><a href="{{.URL}}">{{.ID}}</a></td><td>{{.Box}}</td><td><ul>{{range .Names}}<li><code>{{.}}</code></li>{{end}}</ul></td><td>{{.Service}}</td></tr>
{{end}}</tbody></table>{{else}}<p>None.</p>{{end}}
</section>
<section>
<h2>Existing access</h2>
{{if .Access.Access}}<table><thead><tr><th>Network</th><th>DNS name</th><th>Service</th><th>Approved</th><th></th></tr></thead><tbody>
{{range .Access.Access}}<tr><td>{{.Network}}</td><td><code>{{.Name}}</code></td><td>{{.Service}}</td>
{{if .Approved.IsZero}}<td>set on the host</td><td></td>
{{else}}<td>by {{.By}} for {{.Box}}, {{.Approved.UTC.Format "2006-01-02 15:04 UTC"}}</td><td><form method="post" action="{{$.Action}}"><input type="hidden" name="network" value="{{.Network}}"><input type="hidden" name="service" value="{{.Service}}"><input type="hidden" name="name" value="{{.Name}}"><button type="submit" name="do" value="revoke">Revoke</button></form></td>{{end}}</tr>
{{end}}</tbody></table>
<p>Revoking removes the route. Connections that are open stay open.</p>{{else}}<p>None.</p>{{end}}
</section>
</main>
</body>
</html>
`))
)

// Splash is what the bare root domain shows.
var Splash = defaultSplash

var (
	Login       = defaultLogin
	Unavailable = defaultUnavailable
	Requests    = defaultRequests
)

// Dir returns the pages directory to use: CRADLE_PAGES if set, then
// ../share/cradle/pages relative to the running executable if it exists, then
// DefaultDir if it exists, or "" if none is found.
func Dir() string {
	if dir := os.Getenv(EnvDir); dir != "" {
		return dir
	}
	if self, err := os.Executable(); err == nil {
		if rel := filepath.Join(filepath.Dir(self), "..", "share", "cradle", "pages"); isDir(rel) {
			return rel
		}
	}
	if isDir(DefaultDir) {
		return DefaultDir
	}
	return ""
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// Load parses login.html, unavailable.html, requests.html and reads splash.html
// from dir. If dir is empty, it resets to the built-in minimal pages.
func Load(dir string) error {
	if dir == "" {
		Reset()
		return nil
	}
	return LoadFS(os.DirFS(dir))
}

// LoadFS parses the HTML pages from fsys.
func LoadFS(fsys fs.FS) error {
	login, err := template.ParseFS(fsys, "login.html")
	if err != nil {
		return fmt.Errorf("login.html: %w", err)
	}
	unavailable, err := template.ParseFS(fsys, "unavailable.html")
	if err != nil {
		return fmt.Errorf("unavailable.html: %w", err)
	}
	requests, err := template.ParseFS(fsys, "requests.html")
	if err != nil {
		return fmt.Errorf("requests.html: %w", err)
	}
	splash, err := fs.ReadFile(fsys, "splash.html")
	if err != nil {
		return fmt.Errorf("splash.html: %w", err)
	}
	Login, Unavailable, Requests, Splash = login, unavailable, requests, splash
	return nil
}

// LoadDefault loads pages from CRADLE_PAGES when set. In builds without
// embedded pages, it also checks Dir() (../share/cradle/pages relative to the
// executable, then DefaultDir).
func LoadDefault() error {
	if dir := os.Getenv(EnvDir); dir != "" {
		return Load(dir)
	}
	if embedded {
		return nil
	}
	dir := Dir()
	if dir == "" {
		return nil
	}
	return Load(dir)
}

// Reset restores the default pages (embedded when built with -tags embedpages,
// otherwise the built-in minimal pages).
func Reset() {
	Login, Unavailable, Requests, Splash = defaultLogin, defaultUnavailable, defaultRequests, defaultSplash
}

// PanelFS returns the panel assets directory on disk, or nil to keep embedded
// assets (or none in standalone builds without panel files on disk).
func PanelFS() fs.FS {
	var dir string
	if embedded {
		dir = os.Getenv(EnvDir)
	} else {
		dir = Dir()
	}
	if dir == "" {
		return nil
	}
	panelDir := filepath.Join(dir, "panel")
	if !isDir(panelDir) {
		return nil
	}
	return os.DirFS(panelDir)
}

// Page is what the pages show.
type Page struct {
	Code    int // the status code and its text, which the decoration shows
	Status  string
	Host    string        // the host the page is about
	Error   string        // login, requests: why the last try failed
	Methods []LoginMethod // login: the ways to sign in
	Retry   bool          // unavailable: reload on a timer (only after a GET)
	Action  string        // requests: where the forms post
	Access  any           // requests: an api.AccessPage
}

// LoginMethod is a form with one field, or without Field, a link.
type LoginMethod struct{ URL, Label, Field string }

// csp lets a page use its inline styles and fonts and post its form to
// its own host, and nothing else; no one may frame it.
const csp = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// Write answers with page t, which shows p.
func Write(w http.ResponseWriter, code int, t *template.Template, p Page) {
	p.Code, p.Status = code, http.StatusText(code)
	var buf bytes.Buffer
	if err := t.Execute(&buf, p); err != nil {
		slog.Error("writing a page", "page", t.Name(), "error", err)
		http.Error(w, http.StatusText(code), code)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	w.Write(buf.Bytes())
}
