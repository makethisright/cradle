package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type targetKind int

const (
	targetNone targetKind = iota
	targetAPI
	targetUploads
	targetGit
)

const (
	maxRewriteBody   = 12 << 20 // 12 MiB cap for JSON URL rewriting (handles large /releases?per_page=100)
	maxRewriteActive = 4        // bound concurrent buffered JSON rewrites under MemoryMax=256M
	// enterpriseVersion is injected into /api/v3/meta responses when serving a
	// non-github.com host so gh CLI's feature detection (issue/PR search, labels,
	// workflow run) does not fail with "malformed version: ".
	enterpriseVersion = "3.21.0"
)

var validGitSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type resolvedTarget struct {
	kind       targetKind
	upstream   *url.URL
	path       string
	rawPath    string
	subdomains bool // true when matched via api.<host> or uploads.<host>
}

type boxProxy struct {
	primaryHost string
	githubURL   *url.URL
	apiURL      *url.URL
	uploadsURL  *url.URL
	caPEM       []byte
	token       func(context.Context) (string, error)
	transport   http.RoundTripper
	rewriteSem  chan struct{}
}

type routeContextKey struct{}

type routeInfo struct {
	target resolvedTarget
	token  string
	scheme string
	host   string
}

func newBoxProxy(primaryHost, githubRaw, apiRaw, uploadsRaw string, caPEM []byte, token func(context.Context) (string, error), transport http.RoundTripper) (*boxProxy, error) {
	ghURL, err := parseUpstream(githubRaw)
	if err != nil {
		return nil, fmt.Errorf("github-url: %w", err)
	}
	apiURL, err := parseUpstream(apiRaw)
	if err != nil {
		return nil, fmt.Errorf("api-url: %w", err)
	}
	upURL, err := parseUpstream(uploadsRaw)
	if err != nil {
		return nil, fmt.Errorf("uploads-url: %w", err)
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &boxProxy{
		primaryHost: strings.ToLower(strings.TrimSuffix(primaryHost, ".")),
		githubURL:   ghURL,
		apiURL:      apiURL,
		uploadsURL:  upURL,
		caPEM:       caPEM,
		token:       token,
		transport:   transport,
		rewriteSem:  make(chan struct{}, maxRewriteActive),
	}, nil
}

func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q: want http or https URL", raw)
	}
	return u, nil
}

func (p *boxProxy) handler() http.Handler {
	rp := &httputil.ReverseProxy{
		Transport:      p.transport,
		Rewrite:        p.rewrite,
		ModifyResponse: p.modifyResponse,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("upstream request failed", "method", r.Method, "path", r.URL.Path, "error", err)
			info, _ := r.Context().Value(routeContextKey{}).(routeInfo)
			writeProxyError(w, info.target.kind, http.StatusBadGateway, "upstream GitHub request failed")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ca.crt" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if len(p.caPEM) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-x509-ca-cert")
			if r.Method == http.MethodGet {
				w.Write(p.caPEM)
			}
			return
		}

		target, ok := p.resolveTarget(r)
		if !ok {
			http.Error(w, "cradle-github: unsupported endpoint (expected /api/v3, /api/graphql, /api/uploads, /<owner>/<repo>.git, or /ca.crt)", http.StatusNotFound)
			return
		}

		// Refuse browser-originated requests and CORS preflights so a web page
		// opened in a box's browser cannot act as the connected GitHub account.
		if isBrowserOriginRequest(r) {
			writeProxyError(w, target.kind, http.StatusForbidden, "cradle-github: browser cross-origin requests are refused")
			return
		}

		tok, err := p.token(r.Context())
		if err != nil {
			code := http.StatusServiceUnavailable
			if !errors.Is(err, errNotAuthorized) && !errors.Is(err, errTokenExpired) {
				slog.Warn("fetching GitHub access token", "error", err)
				code = http.StatusBadGateway
			}
			writeProxyError(w, target.kind, code, err.Error())
			return
		}

		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		reqHost := r.Host
		if reqHost == "" {
			reqHost = p.primaryHost
		}
		info := routeInfo{target: target, token: tok, scheme: scheme, host: reqHost}
		rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeContextKey{}, info)))
	})
}

func (p *boxProxy) resolveTarget(r *http.Request) (resolvedTarget, bool) {
	if hasUnsafePath(r.URL.Path) || (r.URL.RawPath != "" && hasUnsafePath(r.URL.RawPath)) {
		return resolvedTarget{}, false
	}

	reqHost := strings.ToLower(strings.TrimSuffix(withoutPort(r.Host), "."))
	switch reqHost {
	case "api." + p.primaryHost:
		path, rawPath := r.URL.Path, r.URL.RawPath
		if rest, rawRest, ok := stripPathPrefix(path, rawPath, "/api/v3"); ok {
			path, rawPath = rest, rawRest
		}
		return resolvedTarget{kind: targetAPI, upstream: p.apiURL, path: path, rawPath: rawPath, subdomains: true}, true
	case "uploads." + p.primaryHost:
		return resolvedTarget{kind: targetUploads, upstream: p.uploadsURL, path: r.URL.Path, rawPath: r.URL.RawPath, subdomains: true}, true
	}

	if rest, rawRest, ok := stripPathPrefix(r.URL.Path, r.URL.RawPath, "/api/v3"); ok {
		return resolvedTarget{kind: targetAPI, upstream: p.apiURL, path: rest, rawPath: rawRest}, true
	}
	if r.URL.Path == "/api/graphql" || r.URL.Path == "/api/graphql/" {
		return resolvedTarget{kind: targetAPI, upstream: p.apiURL, path: "/graphql"}, true
	}
	if rest, rawRest, ok := stripPathPrefix(r.URL.Path, r.URL.RawPath, "/api/uploads"); ok {
		return resolvedTarget{kind: targetUploads, upstream: p.uploadsURL, path: rest, rawPath: rawRest}, true
	}
	if isGitSmartHTTP(r) {
		return resolvedTarget{kind: targetGit, upstream: p.githubURL, path: r.URL.Path, rawPath: r.URL.RawPath}, true
	}
	return resolvedTarget{}, false
}

func hasUnsafePath(p string) bool {
	if strings.Contains(p, "\\") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func stripPathPrefix(path, rawPath, prefix string) (outPath, outRaw string, ok bool) {
	if path != prefix && !strings.HasPrefix(path, prefix+"/") {
		return "", "", false
	}
	outPath = strings.TrimPrefix(path, prefix)
	if outPath == "" {
		outPath = "/"
	}
	if rawPath != "" {
		if rawPath != prefix && !strings.HasPrefix(rawPath, prefix+"/") {
			return "", "", false
		}
		outRaw = strings.TrimPrefix(rawPath, prefix)
		if outRaw == "" {
			outRaw = "/"
		}
	}
	return outPath, outRaw, true
}

// isGitSmartHTTP reports whether r is a Git Smart HTTP request for
// /<owner>/<repo>[.git]/(info/refs|git-upload-pack|git-receive-pack).
func isGitSmartHTTP(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 {
		return false
	}
	owner, repo := parts[0], parts[1]
	if !validSegment(owner) || !validSegment(repo) {
		return false
	}
	tail := strings.Join(parts[2:], "/")
	switch tail {
	case "info/refs":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		svc := r.URL.Query().Get("service")
		return svc == "git-upload-pack" || svc == "git-receive-pack"
	case "git-upload-pack", "git-receive-pack":
		return r.Method == http.MethodPost
	default:
		return false
	}
}

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && validGitSegment.MatchString(s)
}

func (p *boxProxy) rewrite(pr *httputil.ProxyRequest) {
	info := pr.In.Context().Value(routeContextKey{}).(routeInfo)
	pr.SetURL(info.target.upstream)
	pr.Out.URL.Path = joinUpstreamPath(info.target.upstream.Path, info.target.path)
	if info.target.rawPath != "" {
		pr.Out.URL.RawPath = joinUpstreamPath(info.target.upstream.EscapedPath(), info.target.rawPath)
	} else {
		pr.Out.URL.RawPath = ""
	}

	// Strip caller credentials and forwarding metadata so the box's auth is
	// completely ignored and internal addresses are never disclosed.
	pr.Out.Header.Del("Authorization")
	pr.Out.Header.Del("Proxy-Authorization")
	pr.Out.Header.Del("Cookie")
	pr.Out.Header.Del("Forwarded")
	for k := range pr.Out.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Forwarded-") {
			pr.Out.Header.Del(k)
		}
	}

	switch info.target.kind {
	case targetAPI:
		pr.Out.Header.Set("Authorization", "Bearer "+info.token)
		// Let Go's http.Transport negotiate gzip transparently so ModifyResponse
		// can inspect/rewrite plain JSON bodies.
		pr.Out.Header.Del("Accept-Encoding")
	case targetUploads:
		pr.Out.Header.Set("Authorization", "Bearer "+info.token)
	case targetGit:
		creds := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + info.token))
		pr.Out.Header.Set("Authorization", "Basic "+creds)
	}
}

func joinUpstreamPath(base, sub string) string {
	base = strings.TrimRight(base, "/")
	if base == "" {
		return sub
	}
	if !strings.HasPrefix(sub, "/") {
		sub = "/" + sub
	}
	return base + sub
}

func (p *boxProxy) modifyResponse(resp *http.Response) error {
	info, ok := resp.Request.Context().Value(routeContextKey{}).(routeInfo)
	if !ok {
		return nil
	}

	// Strip CORS headers so browsers inside boxes never treat responses as readable.
	for k := range resp.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "Access-Control-") {
			resp.Header.Del(k)
		}
	}

	if info.target.kind == targetGit && resp.StatusCode == http.StatusUnauthorized {
		// git prompts for credentials (calling askpass) on any 401 even without
		// WWW-Authenticate; convert to 403 with a clear message instead.
		resp.Body.Close()
		msg := "cradle-github: GitHub rejected the service token; re-authorize via the Cradle proxy\n"
		resp.StatusCode = http.StatusForbidden
		resp.Status = "403 Forbidden"
		resp.Header.Del("WWW-Authenticate")
		resp.Header.Del("Content-Encoding")
		resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
		resp.Header.Set("Content-Length", strconv.Itoa(len(msg)))
		resp.ContentLength = int64(len(msg))
		resp.Body = io.NopCloser(strings.NewReader(msg))
		return nil
	}

	apiBase := strings.TrimRight(p.apiURL.String(), "/")
	uploadsBase := strings.TrimRight(p.uploadsURL.String(), "/")
	githubBase := strings.TrimRight(p.githubURL.String(), "/")

	var apiReplacement, uploadsReplacement, githubReplacement string
	if info.target.subdomains {
		port := ""
		if _, pNum, err := net.SplitHostPort(info.host); err == nil && pNum != "" {
			port = ":" + pNum
		}
		apiReplacement = info.scheme + "://api." + p.primaryHost + port
		uploadsReplacement = info.scheme + "://uploads." + p.primaryHost + port
		githubReplacement = info.scheme + "://" + p.primaryHost + port
	} else {
		base := info.scheme + "://" + info.host
		apiReplacement = base + "/api/v3"
		uploadsReplacement = base + "/api/uploads"
		githubReplacement = base
	}

	if linkVals := resp.Header.Values("Link"); len(linkVals) > 0 {
		repl := strings.NewReplacer(
			apiBase, apiReplacement,
			uploadsBase, uploadsReplacement,
		)
		resp.Header.Del("Link")
		for _, v := range linkVals {
			resp.Header.Add("Link", repl.Replace(v))
		}
	}

	if loc := resp.Header.Get("Location"); loc != "" {
		switch {
		case loc == apiBase || strings.HasPrefix(loc, apiBase+"/"):
			resp.Header.Set("Location", apiReplacement+strings.TrimPrefix(loc, apiBase))
		case loc == uploadsBase || strings.HasPrefix(loc, uploadsBase+"/"):
			resp.Header.Set("Location", uploadsReplacement+strings.TrimPrefix(loc, uploadsBase))
		case strings.HasPrefix(loc, githubBase+"/"):
			resp.Header.Set("Location", githubReplacement+strings.TrimPrefix(loc, githubBase))
		}
	}

	if info.target.kind != targetAPI {
		return nil
	}
	if resp.Request.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	injectMetaVersion := !info.target.subdomains && info.target.path == "/meta" && resp.StatusCode == http.StatusOK
	rewriteURLs := apiBase != apiReplacement || uploadsBase != uploadsReplacement
	if !injectMetaVersion && !rewriteURLs {
		return nil
	}
	if !isRewritableJSON(resp.Header.Get("Content-Type")) || resp.Header.Get("Content-Encoding") != "" {
		return nil
	}

	// Bound concurrent buffered JSON rewrites to stay within MemoryMax.
	select {
	case p.rewriteSem <- struct{}{}:
		defer func() { <-p.rewriteSem }()
	case <-resp.Request.Context().Done():
		return resp.Request.Context().Err()
	}

	origBody := resp.Body
	body, err := io.ReadAll(io.LimitReader(origBody, maxRewriteBody+1))
	if err != nil {
		origBody.Close()
		return err
	}
	if len(body) > maxRewriteBody {
		// Too large to rewrite in memory; stream the entire response unchanged.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(body), origBody),
			Closer: origBody,
		}
		return nil
	}
	origBody.Close()

	rewritten, changed := rewriteJSONBody(body, apiBase, apiReplacement, uploadsBase, uploadsReplacement, injectMetaVersion)
	if changed {
		body = rewritten
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// isRewritableJSON reports whether ct is a GitHub JSON API response whose
// structured URL fields should be rewritten. Raw/diff/patch/html/text media
// types (e.g. application/vnd.github.raw+json) return user file contents and
// must never be altered.
func isRewritableJSON(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	mt = strings.ToLower(mt)
	if mt == "application/json" {
		return true
	}
	if !strings.HasPrefix(mt, "application/vnd.github") || !strings.HasSuffix(mt, "+json") {
		return false
	}
	for _, raw := range []string{".raw", ".diff", ".patch", ".html", ".text"} {
		if strings.Contains(mt, raw) {
			return false
		}
	}
	return true
}

// rewriteJSONBody rewrites only JSON string fields named "url" or ending in
// "_url" so user content (issue bodies, file contents, commit messages) is
// untouched. When injectMetaVersion is true, it also adds "installed_version"
// if absent on a top-level JSON object.
func rewriteJSONBody(body []byte, apiBase, apiReplacement, uploadsBase, uploadsReplacement string, injectMetaVersion bool) ([]byte, bool) {
	if !injectMetaVersion && !bytes.Contains(body, []byte(apiBase)) && !bytes.Contains(body, []byte(uploadsBase)) {
		return body, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return body, false
	}
	changed := false
	if injectMetaVersion {
		if obj, ok := v.(map[string]any); ok {
			if _, has := obj["installed_version"]; !has {
				obj["installed_version"] = enterpriseVersion
				changed = true
			}
		}
	}
	if apiBase != apiReplacement || uploadsBase != uploadsReplacement {
		if rewriteJSONURLs(v, apiBase, apiReplacement, uploadsBase, uploadsReplacement) {
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return body, false
	}
	return out, true
}

func rewriteJSONURLs(v any, apiBase, apiReplacement, uploadsBase, uploadsReplacement string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok && (k == "url" || strings.HasSuffix(k, "_url")) {
				if next, ok := rewriteAPIURL(s, apiBase, apiReplacement, uploadsBase, uploadsReplacement); ok {
					x[k] = next
					changed = true
				}
				continue
			}
			if rewriteJSONURLs(val, apiBase, apiReplacement, uploadsBase, uploadsReplacement) {
				changed = true
			}
		}
	case []any:
		for _, elem := range x {
			if rewriteJSONURLs(elem, apiBase, apiReplacement, uploadsBase, uploadsReplacement) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteAPIURL(s, apiBase, apiReplacement, uploadsBase, uploadsReplacement string) (string, bool) {
	switch {
	case s == apiBase || strings.HasPrefix(s, apiBase+"/"):
		return apiReplacement + strings.TrimPrefix(s, apiBase), true
	case s == uploadsBase || strings.HasPrefix(s, uploadsBase+"/"):
		return uploadsReplacement + strings.TrimPrefix(s, uploadsBase), true
	default:
		return s, false
	}
}

func writeProxyError(w http.ResponseWriter, kind targetKind, code int, msg string) {
	if kind == targetAPI || kind == targetUploads {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
		return
	}
	http.Error(w, msg, code)
}

func isBrowserOriginRequest(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return true
	}
	if r.Header.Get("Origin") != "" {
		return true
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "none" {
		return true
	}
	return false
}

func withoutPort(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	return host
}
