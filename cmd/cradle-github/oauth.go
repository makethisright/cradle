package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// __Host- prevents subdomain cookie tossing from box hosts on *.<pages-domain>,
	// while not starting with auth.CookiePrefix (__Host-cradle_) so the proxy passes it through.
	oauthStateCookie = "__Host-github_oauth_state"
	oauthStateTTL    = 10 * time.Minute
	maxPendingStates = 64
)

type oauthConfig struct {
	ClientID      string
	ClientSecret  string
	Scopes        string // space-separated; empty omits the scope parameter
	Host          string // primary hostname boxes use to reach this service
	GitHubURL     string // default https://github.com
	APIURL        string // default https://api.github.com
	CAPEM         []byte
	CAFingerprint string
	HTTPClient    *http.Client
}

type pendingState struct {
	who         string
	callbackURL string
	expires     time.Time
}

type oauthServer struct {
	cfg   oauthConfig
	store *tokenStore

	mu      sync.Mutex
	pending map[string]pendingState
}

func newOAuthServer(cfg oauthConfig, store *tokenStore) *oauthServer {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &oauthServer{
		cfg:     cfg,
		store:   store,
		pending: map[string]pendingState{},
	}
}

func (o *oauthServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", o.handleStatus)
	mux.HandleFunc("POST /start", o.handleStart)
	mux.HandleFunc("GET /callback", o.handleCallback)
	mux.HandleFunc("POST /disconnect", o.handleDisconnect)
	mux.HandleFunc("GET /ca.crt", o.handleCA)
	return mux
}

func (o *oauthServer) baseURL(r *http.Request) (fullURL, basePath string) {
	if raw := strings.TrimRight(r.Header.Get("X-Cradle-Base-URL"), "/"); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
			return raw, strings.TrimRight(u.Path, "/")
		}
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return "https://" + host, ""
}

func (o *oauthServer) setPageHeaders(w http.ResponseWriter) {
	formAction := "'self'"
	if u, err := url.Parse(o.cfg.GitHubURL); err == nil && u.Scheme != "" && u.Host != "" {
		formAction += " " + u.Scheme + "://" + u.Host
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action "+formAction+"; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

type statusPageData struct {
	Service       string
	User          string
	Host          string
	BasePath      string
	CallbackURL   string
	CAFingerprint string
	Scopes        string
	Status        TokenStatus
	Error         string
}

func (o *oauthServer) renderStatus(w http.ResponseWriter, r *http.Request, code int, errMsg string) {
	fullURL, basePath := o.baseURL(r)
	data := statusPageData{
		Service:       r.Header.Get("X-Cradle-Service"),
		User:          r.Header.Get("X-Cradle-User"),
		Host:          o.cfg.Host,
		BasePath:      basePath,
		CallbackURL:   fullURL + "/callback",
		CAFingerprint: o.cfg.CAFingerprint,
		Scopes:        o.cfg.Scopes,
		Status:        o.store.Status(),
		Error:         errMsg,
	}
	if data.Service == "" {
		data.Service = "github.default"
	}
	o.setPageHeaders(w)
	w.WriteHeader(code)
	if err := statusTemplate.Execute(w, data); err != nil {
		slog.Warn("rendering status page", "error", err)
	}
}

func (o *oauthServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	o.renderStatus(w, r, http.StatusOK, "")
}

func (o *oauthServer) handleStart(w http.ResponseWriter, r *http.Request) {
	fullURL, _ := o.baseURL(r)
	callbackURL := fullURL + "/callback"

	state, err := randomState()
	if err != nil {
		o.renderStatus(w, r, http.StatusInternalServerError, "failed to generate OAuth state")
		return
	}
	now := time.Now()
	o.mu.Lock()
	for k, v := range o.pending {
		if now.After(v.expires) {
			delete(o.pending, k)
		}
	}
	if len(o.pending) >= maxPendingStates {
		// Evict oldest entry if flooded.
		var oldestKey string
		var oldestExp time.Time
		for k, v := range o.pending {
			if oldestKey == "" || v.expires.Before(oldestExp) {
				oldestKey, oldestExp = k, v.expires
			}
		}
		delete(o.pending, oldestKey)
	}
	o.pending[state] = pendingState{
		who:         r.Header.Get("X-Cradle-User"),
		callbackURL: callbackURL,
		expires:     now.Add(oauthStateTTL),
	}
	o.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    state,
		Path:     "/",
		MaxAge:   int(oauthStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})

	q := url.Values{
		"client_id":    {o.cfg.ClientID},
		"redirect_uri": {callbackURL},
		"state":        {state},
	}
	if o.cfg.Scopes != "" {
		q.Set("scope", o.cfg.Scopes)
	}
	authorizeURL := strings.TrimRight(o.cfg.GitHubURL, "/") + "/login/oauth/authorize?" + q.Encode()
	http.Redirect(w, r, authorizeURL, http.StatusSeeOther)
}

func (o *oauthServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	_, basePath := o.baseURL(r)

	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		o.renderStatus(w, r, http.StatusBadRequest, "missing state in GitHub callback")
		return
	}

	c, err := r.Cookie(oauthStateCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		// Use 400 (not 403): proxy/pages.go intercepts 403 on browser GETs as a Cradle grant failure.
		// Do not clear the state cookie here so a crafted link cannot cancel an in-flight login.
		o.renderStatus(w, r, http.StatusBadRequest, "OAuth state cookie mismatch; start the flow again from this browser")
		return
	}
	clearStateCookie(w)

	o.mu.Lock()
	ps, ok := o.pending[state]
	delete(o.pending, state)
	o.mu.Unlock()

	if !ok || time.Now().After(ps.expires) {
		o.renderStatus(w, r, http.StatusBadRequest, "OAuth state expired or already used; start the flow again")
		return
	}
	if who := r.Header.Get("X-Cradle-User"); ps.who != who {
		o.renderStatus(w, r, http.StatusBadRequest, "OAuth flow was started by another Cradle identity")
		return
	}

	if ghErr := q.Get("error"); ghErr != "" {
		desc := q.Get("error_description")
		msg := "GitHub authorization denied: " + ghErr
		if desc != "" {
			msg += " (" + desc + ")"
		}
		o.renderStatus(w, r, http.StatusBadRequest, msg)
		return
	}

	code := q.Get("code")
	if code == "" {
		o.renderStatus(w, r, http.StatusBadRequest, "missing code in GitHub callback")
		return
	}

	tok, err := o.exchangeCode(r.Context(), code, ps.callbackURL)
	if err != nil {
		slog.Warn("GitHub OAuth token exchange failed", "error", err)
		o.renderStatus(w, r, http.StatusBadGateway, "GitHub token exchange failed: "+err.Error())
		return
	}
	login, uid, err := o.fetchUser(r.Context(), tok.AccessToken)
	if err != nil {
		slog.Warn("GitHub user lookup failed", "error", err)
		o.renderStatus(w, r, http.StatusBadGateway, "GitHub user verification failed: "+err.Error())
		return
	}
	tok.Login = login
	tok.UserID = uid
	tok.AuthorizedBy = ps.who
	tok.AuthorizedAt = time.Now().UTC().Truncate(time.Second)
	if err := o.store.Save(tok); err != nil {
		slog.Error("saving GitHub token", "error", err)
		o.renderStatus(w, r, http.StatusInternalServerError, "failed to save token: "+err.Error())
		return
	}
	slog.Info("GitHub OAuth authorized", "github_user", login, "by", ps.who, "scope", tok.Scope)
	http.Redirect(w, r, basePath+"/", http.StatusSeeOther)
}

func (o *oauthServer) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	_, basePath := o.baseURL(r)
	if err := o.store.Clear(); err != nil {
		slog.Error("clearing GitHub token", "error", err)
		o.renderStatus(w, r, http.StatusInternalServerError, "failed to disconnect: "+err.Error())
		return
	}
	slog.Info("GitHub OAuth disconnected", "by", r.Header.Get("X-Cradle-User"))
	http.Redirect(w, r, basePath+"/", http.StatusSeeOther)
}

func (o *oauthServer) handleCA(w http.ResponseWriter, r *http.Request) {
	if len(o.cfg.CAPEM) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", `attachment; filename="cradle-github-ca.crt"`)
	w.Write(o.cfg.CAPEM)
}

type ghTokenResponse struct {
	AccessToken           string `json:"access_token"`
	TokenType             string `json:"token_type"`
	Scope                 string `json:"scope"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Error                 string `json:"error"`
	ErrorDescription      string `json:"error_description"`
}

func (o *oauthServer) exchangeCode(ctx context.Context, code, callbackURL string) (Token, error) {
	form := url.Values{
		"client_id":     {o.cfg.ClientID},
		"client_secret": {o.cfg.ClientSecret},
		"code":          {code},
		"redirect_uri":  {callbackURL},
	}
	return o.postToken(ctx, form)
}

func (o *oauthServer) refreshToken(ctx context.Context, refreshToken string) (Token, error) {
	form := url.Values{
		"client_id":     {o.cfg.ClientID},
		"client_secret": {o.cfg.ClientSecret},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	return o.postToken(ctx, form)
}

func (o *oauthServer) postToken(ctx context.Context, form url.Values) (Token, error) {
	endpoint := strings.TrimRight(o.cfg.GitHubURL, "/") + "/login/oauth/access_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cradle-github")

	resp, err := o.cfg.HTTPClient.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Token{}, fmt.Errorf("HTTP %d from GitHub token endpoint", resp.StatusCode)
	}
	var res ghTokenResponse
	if err := json.Unmarshal(body, &res); err != nil {
		return Token{}, fmt.Errorf("decode GitHub token response: %w", err)
	}
	if res.Error != "" {
		if res.ErrorDescription != "" {
			return Token{}, fmt.Errorf("%s: %s", res.Error, res.ErrorDescription)
		}
		return Token{}, errors.New(res.Error)
	}
	if res.AccessToken == "" {
		return Token{}, errors.New("GitHub returned an empty access_token")
	}
	now := time.Now().UTC()
	tok := Token{
		AccessToken:  res.AccessToken,
		TokenType:    res.TokenType,
		Scope:        res.Scope,
		RefreshToken: res.RefreshToken,
	}
	if res.ExpiresIn > 0 {
		tok.ExpiresAt = now.Add(time.Duration(res.ExpiresIn) * time.Second).Truncate(time.Second)
	}
	if res.RefreshTokenExpiresIn > 0 {
		tok.RefreshTokenExpiresAt = now.Add(time.Duration(res.RefreshTokenExpiresIn) * time.Second).Truncate(time.Second)
	}
	return tok, nil
}

func (o *oauthServer) fetchUser(ctx context.Context, accessToken string) (string, int64, error) {
	endpoint := strings.TrimRight(o.cfg.APIURL, "/") + "/user"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cradle-github")

	resp, err := o.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("HTTP %d from GitHub /user", resp.StatusCode)
	}
	var user struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&user); err != nil {
		return "", 0, err
	}
	if user.Login == "" {
		return "", 0, errors.New("empty login in GitHub /user response")
	}
	return user.Login, user.ID, nil
}

func clearStateCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func randomState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

var statusTemplate = template.Must(template.New("status").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>cradle-github — {{.Service}}</title>
<style>
  :root { color-scheme: light dark; }
  body { font-family: system-ui, -apple-system, sans-serif; max-width: 760px; margin: 2rem auto; padding: 0 1rem; line-height: 1.5; }
  h1, h2 { margin-top: 1.5rem; margin-bottom: 0.5rem; }
  .card { border: 1px solid color-mix(in srgb, currentColor 20%, transparent); border-radius: 8px; padding: 1rem 1.25rem; margin: 1rem 0; }
  .badge { display: inline-block; padding: 0.15rem 0.55rem; border-radius: 999px; font-size: 0.85rem; font-weight: 600; }
  .ok { background: #1f883d22; color: #1f883d; border: 1px solid #1f883d66; }
  .off { background: #9a670022; color: #9a6700; border: 1px solid #9a670066; }
  .err { background: #cf222e22; color: #cf222e; border: 1px solid #cf222e66; padding: 0.75rem 1rem; border-radius: 6px; margin: 1rem 0; }
  .actions { display: flex; gap: 0.75rem; flex-wrap: wrap; margin-top: 1rem; }
  button { font: inherit; padding: 0.5rem 1rem; border-radius: 6px; border: 1px solid color-mix(in srgb, currentColor 30%, transparent); cursor: pointer; background: transparent; color: inherit; }
  button.primary { background: #1f883d; color: #fff; border-color: #1f883d; font-weight: 600; }
  button.danger { color: #cf222e; border-color: #cf222e66; }
  pre, code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9rem; }
  pre { background: color-mix(in srgb, currentColor 7%, transparent); padding: 0.85rem 1rem; border-radius: 6px; overflow-x: auto; }
  dl { display: grid; grid-template-columns: max-content 1fr; gap: 0.25rem 1rem; margin: 0.75rem 0; }
  dt { opacity: 0.7; }
  dd { margin: 0; word-break: break-all; }
</style>
</head>
<body>
<h1>GitHub OAuth Service: <code>{{.Service}}</code></h1>
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}

<div class="card">
  {{if .Status.Connected}}
    <span class="badge ok">Connected</span>
    <dl>
      <dt>GitHub account</dt><dd><strong>@{{.Status.Login}}</strong></dd>
      {{if .Status.Scope}}<dt>Granted scopes</dt><dd><code>{{.Status.Scope}}</code></dd>{{end}}
      {{if .Status.AuthorizedBy}}<dt>Authorized by</dt><dd><code>{{.Status.AuthorizedBy}}</code></dd>{{end}}
      {{if not .Status.AuthorizedAt.IsZero}}<dt>Authorized at</dt><dd>{{.Status.AuthorizedAt.Format "2006-01-02 15:04:05 UTC"}}</dd>{{end}}
      {{if not .Status.ExpiresAt.IsZero}}<dt>Access token expires</dt><dd>{{.Status.ExpiresAt.Format "2006-01-02 15:04:05 UTC"}}{{if .Status.CanRefresh}} (auto-refresh enabled){{end}}</dd>{{end}}
    </dl>
    <div class="actions">
      <form method="post" action="{{.BasePath}}/start"><button class="primary" type="submit">Reconnect GitHub</button></form>
      <form method="post" action="{{.BasePath}}/disconnect"><button class="danger" type="submit">Disconnect</button></form>
    </div>
    <p><small>Every box routed to <code>{{.Host}}</code> shares this GitHub account. Disconnect clears the stored token locally; revoke the OAuth app in GitHub settings to invalidate it upstream.</small></p>
  {{else}}
    <span class="badge off">Not connected</span>
    <p>Authorize this service with GitHub so boxes routed to <code>{{.Host}}</code> can use <code>gh</code> and <code>git</code> without holding GitHub credentials. Every box routed to this service will act as the connected account.</p>
    <div class="actions">
      <form method="post" action="{{.BasePath}}/start"><button class="primary" type="submit">Connect GitHub</button></form>
    </div>
  {{end}}
</div>

<div class="card">
  <h2>OAuth App Configuration</h2>
  <dl>
    <dt>Callback URL</dt><dd><code>{{.CallbackURL}}</code></dd>
    {{if .Scopes}}<dt>Requested scopes</dt><dd><code>{{.Scopes}}</code></dd>{{end}}
    <dt>Service host</dt><dd><code>{{.Host}}</code></dd>
    {{if .CAFingerprint}}<dt>Local CA SHA-256</dt><dd><code>{{.CAFingerprint}}</code> (<a href="{{.BasePath}}/ca.crt">download ca.crt</a>)</dd>{{end}}
  </dl>
</div>

<div class="card">
  <h2>Box Setup</h2>
  <p>Inside any box on a network routed to <code>{{.Host}}</code>:</p>
  <pre># 1. Trust the service's local CA (required for gh, which uses https://)
curl -fsSL http://{{.Host}}/ca.crt -o /usr/local/share/ca-certificates/cradle-github.crt
update-ca-certificates

# 2. Point gh at this service (token value is ignored by cradle-github)
export GH_HOST={{.Host}}
export GH_ENTERPRISE_TOKEN=ignored

# 3. Use gh and git with no GitHub credentials on the box
gh api user
gh repo list
git clone https://{{.Host}}/&lt;owner&gt;/&lt;repo&gt;.git
# Plain HTTP also works for git without installing the CA:
git clone http://{{.Host}}/&lt;owner&gt;/&lt;repo&gt;.git</pre>
</div>
</body>
</html>
`))
