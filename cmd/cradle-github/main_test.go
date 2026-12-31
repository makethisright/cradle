package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/localca"
)

func TestTokenStorePersistenceAndRefresh(t *testing.T) {
	dir := t.TempDir()
	s := newTokenStore(dir, "cid-1")
	if err := s.Load(); err != nil {
		t.Fatalf("empty load: %v", err)
	}
	if _, err := s.AccessToken(t.Context(), nil); err != errNotAuthorized {
		t.Fatalf("unauthorized: got %v, want errNotAuthorized", err)
	}

	// Corrupt or empty token.json is ignored as disconnected so OAuth UI stays reachable.
	if err := os.WriteFile(filepath.Join(dir, "token.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err != nil {
		t.Fatalf("corrupt load should not fail: %v", err)
	}
	if s.Status().Connected {
		t.Fatal("corrupt token should be disconnected")
	}

	// Save an expiring token with a refresh token, reload from disk.
	initial := Token{
		AccessToken:  "ghu_old",
		RefreshToken: "ghr_1",
		ExpiresAt:    time.Now().Add(2 * time.Minute),
		Login:        "octocat",
		UserID:       42,
		AuthorizedBy: "token:1",
		AuthorizedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := s.Save(initial); err != nil {
		t.Fatalf("save: %v", err)
	}

	// A store configured with a different ClientID ignores the previous service's token.
	other := newTokenStore(dir, "cid-other")
	if err := other.Load(); err != nil {
		t.Fatalf("other client load: %v", err)
	}
	if other.Status().Connected {
		t.Fatal("token from another client ID should be ignored")
	}

	s2 := newTokenStore(dir, "cid-1")
	if err := s2.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if st := s2.Status(); !st.Connected || st.Login != "octocat" || !st.CanRefresh {
		t.Fatalf("reloaded status = %+v", st)
	}

	// Concurrent callers trigger only one refresh.
	var calls atomic.Int32
	refresh := func(_ context.Context, rt string) (Token, error) {
		if rt != "ghr_1" {
			t.Errorf("unexpected refresh token %q", rt)
		}
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return Token{
			AccessToken:  "ghu_new",
			RefreshToken: "ghr_2",
			ExpiresAt:    time.Now().Add(8 * time.Hour),
		}, nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			tok, err := s2.AccessToken(t.Context(), refresh)
			if err != nil || tok != "ghu_new" {
				t.Errorf("AccessToken = %q, %v", tok, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("refresh called %d times, want 1", calls.Load())
	}
	if st := s2.Status(); st.Login != "octocat" || st.AuthorizedBy != "token:1" {
		t.Errorf("refresh dropped metadata: %+v", st)
	}

	// Clear during an in-flight refresh must not be overwritten by the finished refresh.
	if err := s2.Save(Token{
		AccessToken:  "ghu_expiring",
		RefreshToken: "ghr_race",
		ExpiresAt:    time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var refreshErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, refreshErr = s2.AccessToken(t.Context(), func(context.Context, string) (Token, error) {
			close(started)
			<-release
			return Token{AccessToken: "ghu_stale_refresh", ExpiresAt: time.Now().Add(time.Hour)}, nil
		})
	}()
	<-started
	if err := s2.Clear(); err != nil {
		t.Fatalf("clear during refresh: %v", err)
	}
	close(release)
	<-done
	if refreshErr != errNotAuthorized {
		t.Errorf("refresh after clear: got %v, want errNotAuthorized", refreshErr)
	}
	if s2.Status().Connected {
		t.Error("store reconnected after concurrent Clear")
	}

	// Disk write failure during refresh still keeps the rotated token in memory.
	roDir := t.TempDir()
	s3 := newTokenStore(roDir, "cid-1")
	if err := s3.Save(Token{
		AccessToken:  "ghu_old_disk",
		RefreshToken: "ghr_disk",
		ExpiresAt:    time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
	tok, err := s3.AccessToken(t.Context(), func(context.Context, string) (Token, error) {
		return Token{AccessToken: "ghu_rotated_mem", RefreshToken: "ghr_disk_2", ExpiresAt: time.Now().Add(time.Hour)}, nil
	})
	if err != nil || tok != "ghu_rotated_mem" {
		t.Fatalf("refresh with read-only dir: got %q, %v", tok, err)
	}
	// Subsequent read still gets the rotated token from memory.
	tok2, err := s3.AccessToken(t.Context(), nil)
	if err != nil || tok2 != "ghu_rotated_mem" {
		t.Fatalf("follow-up read after disk failure: got %q, %v", tok2, err)
	}
}

func TestOAuthWebFlow(t *testing.T) {
	// Fake GitHub OAuth + API servers.
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login/oauth/access_token" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.FormValue("client_id") != "cid-1" || r.FormValue("client_secret") != "csec-1" {
			http.Error(w, "bad client creds", http.StatusUnauthorized)
			return
		}
		if r.FormValue("code") != "good-code" {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
			return
		}
		if got, want := r.FormValue("redirect_uri"), "https://boxes.example.com/__cradle/services/github/callback"; got != want {
			t.Errorf("redirect_uri = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "gho_secret_token",
			"token_type":   "bearer",
			"scope":        "repo,read:org",
		})
	}))
	defer ghSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer gho_secret_token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"login": "alice", "id": 101})
	}))
	defer apiSrv.Close()

	store := newTokenStore(t.TempDir(), "cid-1")
	oauth := newOAuthServer(oauthConfig{
		ClientID:      "cid-1",
		ClientSecret:  "csec-1",
		Scopes:        "repo read:org",
		Host:          "github.cyac.internal",
		GitHubURL:     ghSrv.URL,
		APIURL:        apiSrv.URL,
		CAPEM:         []byte("FAKE-CA-PEM"),
		CAFingerprint: "deadbeef",
	}, store)
	h := oauth.handler()

	addHeaders := func(r *http.Request, user string) {
		r.Header.Set("X-Cradle-User", user)
		r.Header.Set("X-Cradle-Service", "github")
		r.Header.Set("X-Cradle-Base-URL", "https://boxes.example.com/__cradle/services/github")
	}

	// 1. Status page shows disconnected + callback URL + setup instructions + CSP allowing GitHub form redirect.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Not connected") ||
		!strings.Contains(rec.Body.String(), "https://boxes.example.com/__cradle/services/github/callback") {
		t.Fatalf("status page: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+ghSrv.URL) {
		t.Errorf("CSP missing GitHub form-action origin: %q", csp)
	}

	// 2. POST /start redirects to GitHub authorize with state cookie.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/start", nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("start code=%d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	if state == "" || loc.Query().Get("client_id") != "cid-1" || loc.Query().Get("scope") != "repo read:org" {
		t.Fatalf("unexpected authorize URL: %s", loc)
	}
	var stateCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == oauthStateCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil || stateCookie.Value != state || !stateCookie.HttpOnly || !stateCookie.Secure || stateCookie.Path != "/" {
		t.Fatalf("bad state cookie: %+v", stateCookie)
	}

	// 3. Callback with wrong cookie or wrong Cradle user is rejected with 400 (not 403, which proxy/pages intercepts).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/callback?code=good-code&state="+state, nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing cookie: got %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/callback?code=good-code&state="+state, nil)
	addHeaders(req, "token:2")
	req.AddCookie(stateCookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("wrong user: got %d, want 400", rec.Code)
	}

	// Crafted ?error= callback without valid state must not show spoofed error or clear state cookie.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/callback?error=spoofed_error&state=wrong", nil)
	addHeaders(req, "token:1")
	req.AddCookie(stateCookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "spoofed_error") {
		t.Errorf("spoofed error callback: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == oauthStateCookie && c.MaxAge < 0 {
			t.Error("invalid state callback cleared in-flight state cookie")
		}
	}

	// Start fresh flow and complete callback successfully.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/start", nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	stateCookie = rec.Result().Cookies()[0]

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/callback?code=good-code&state="+state, nil)
	addHeaders(req, "token:1")
	req.AddCookie(stateCookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/__cradle/services/github/" {
		t.Fatalf("callback: code=%d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	// Token is stored, and status page displays @alice without leaking the token.
	tok, err := store.AccessToken(t.Context(), nil)
	if err != nil || tok != "gho_secret_token" {
		t.Fatalf("stored token = %q, %v", tok, err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/", nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "@alice") || strings.Contains(rec.Body.String(), "gho_secret_token") {
		t.Errorf("connected page bad content: %s", rec.Body.String())
	}

	// Replaying the same state fails.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/callback?code=good-code&state="+state, nil)
	addHeaders(req, "token:1")
	req.AddCookie(stateCookie)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("replayed state: got %d, want 400", rec.Code)
	}

	// CA endpoint works.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/ca.crt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "FAKE-CA-PEM" {
		t.Errorf("ca.crt: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Disconnect clears the token.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/disconnect", nil)
	addHeaders(req, "token:1")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disconnect code=%d", rec.Code)
	}
	if store.Status().Connected {
		t.Error("still connected after disconnect")
	}
}

func TestBoxProxyHTTPAndHTTPS(t *testing.T) {
	const host = "github.cyac.internal"
	const secretTok = "gho_real_oauth_token"

	var apiSrvURL, uploadsSrvURL, gitSrvURL string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secretTok {
			http.Error(w, "wrong auth: "+got, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != "" {
			http.Error(w, "leaked box header", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/meta":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `{"verifiable_password_authentication":false,"id":9007199254740993}`)
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Link", `<`+apiSrvURL+`/user/repos?page=2>; rel="next"`)
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", "123")
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"login":      "octocat",
				"url":        apiSrvURL + "/users/octocat",
				"upload_url": uploadsSrvURL + "/repos/o/r/releases/1/assets{?name,label}",
				"body":       "See " + apiSrvURL + "/users/octocat for details",
			})
		case "/repos/o/r/contents/raw.txt":
			w.Header().Set("Content-Type", "application/vnd.github.raw+json; charset=utf-8")
			_, _ = io.WriteString(w, "raw="+apiSrvURL+"/users/octocat")
		case "/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"viewer":{"login":"octocat"}}}`)
		case "/repos/o/r/branches/feat/bar":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"escaped": r.URL.EscapedPath()})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()
	apiSrvURL = apiSrv.URL

	uploadsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secretTok {
			http.Error(w, "wrong upload auth", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path, "query": r.URL.RawQuery, "body": string(body)})
	}))
	defer uploadsSrv.Close()
	uploadsSrvURL = uploadsSrv.URL

	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secretTok))
	gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old/repo.git/info/refs" {
			http.Redirect(w, r, gitSrvURL+"/new/repo.git/info/refs?service=git-upload-pack", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/revoked/repo.git/info/refs" {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "bad creds", http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("Authorization"); got != wantBasic {
			http.Error(w, "wrong git auth: "+got, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	}))
	defer gitSrv.Close()
	gitSrvURL = gitSrv.URL

	ca, err := localca.LoadOrCreate(filepath.Join(t.TempDir(), "ca"), host)
	if err != nil {
		t.Fatal(err)
	}
	ca.HostPolicy = func(_ context.Context, name string) error {
		if name == host || strings.HasSuffix(name, "."+host) {
			return nil
		}
		return io.EOF
	}

	authorized := false
	bp, err := newBoxProxy(host, gitSrv.URL, apiSrv.URL, uploadsSrv.URL, ca.PEM(), func(context.Context) (string, error) {
		if !authorized {
			return "", errNotAuthorized
		}
		return secretTok, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	httpSrv := httptest.NewServer(bp.handler())
	defer httpSrv.Close()

	// Start an HTTPS server using the local CA.
	httpsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpsSrv := &http.Server{
		Handler: bp.handler(),
		TLSConfig: &tls.Config{
			GetCertificate: ca.GetCertificate,
		},
	}
	go httpsSrv.ServeTLS(httpsLn, "", "")
	defer httpsSrv.Close()

	// 1. /ca.crt works over HTTP even before OAuth authorization.
	resp, err := http.Get(httpSrv.URL + "/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	caBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(caBytes) != string(ca.PEM()) {
		t.Fatalf("/ca.crt failed: %d", resp.StatusCode)
	}

	// 2. Unauthorized API call returns 503 JSON.
	resp, err = http.Get(httpSrv.URL + "/api/v3/user")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unauthorized API: got %d, want 503", resp.StatusCode)
	}

	// Authorize!
	authorized = true

	// Build an HTTPS client that trusts the fetched CA and dials our local HTTPS listener for *.github.cyac.internal.
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caBytes) {
		t.Fatal("failed to parse CA PEM")
	}
	tlsClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, httpsLn.Addr().String())
			},
		},
	}

	// 3. HTTPS REST /api/v3/user: ignores box auth, strips cookies/X-Forwarded-*, rewrites Link & JSON URLs.
	req, _ := http.NewRequest("GET", "https://"+host+"/api/v3/user", nil)
	req.Header.Set("Authorization", "Bearer box_dummy_token")
	req.Header.Set("Cookie", "session=box")
	req.Header.Set("X-Forwarded-For", "10.44.0.3")
	resp, err = tlsClient.Do(req)
	if err != nil {
		t.Fatalf("HTTPS /api/v3/user: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if got, want := resp.Header.Get("Link"), `<https://`+host+`/api/v3/user/repos?page=2>; rel="next"`; got != want {
		t.Errorf("Link = %q, want %q", got, want)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin not stripped: %q", got)
	}
	var userResp map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&userResp); err != nil {
		t.Fatal(err)
	}
	if userResp["url"] != "https://"+host+"/api/v3/users/octocat" {
		t.Errorf("rewritten url = %q", userResp["url"])
	}
	if userResp["upload_url"] != "https://"+host+"/api/uploads/repos/o/r/releases/1/assets{?name,label}" {
		t.Errorf("rewritten upload_url = %q", userResp["upload_url"])
	}
	// Non-URL user content fields (e.g. "body") must not be rewritten.
	if wantBody := "See " + apiSrvURL + "/users/octocat for details"; userResp["body"] != wantBody {
		t.Errorf("body was rewritten: got %q, want %q", userResp["body"], wantBody)
	}

	// 3b. /api/v3/meta injects installed_version for gh CLI feature detection and preserves 64-bit ints.
	resp, err = tlsClient.Get("https://" + host + "/api/v3/meta")
	if err != nil {
		t.Fatalf("/api/v3/meta: %v", err)
	}
	metaRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(metaRaw), `"installed_version":"`+enterpriseVersion+`"`) || !strings.Contains(string(metaRaw), `9007199254740993`) {
		t.Errorf("/api/v3/meta: status=%d body=%s", resp.StatusCode, metaRaw)
	}

	// 3c. application/vnd.github.raw+json file contents must not be rewritten.
	resp, err = tlsClient.Get("https://" + host + "/api/v3/repos/o/r/contents/raw.txt")
	if err != nil {
		t.Fatalf("raw content: %v", err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(rawBody) != "raw="+apiSrvURL+"/users/octocat" {
		t.Errorf("raw+json was altered: got %q", rawBody)
	}

	// 3d. HEAD /api/v3/user preserves upstream Content-Length.
	headReq, _ := http.NewRequest(http.MethodHead, "https://"+host+"/api/v3/user", nil)
	resp, err = tlsClient.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD /api/v3/user: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Length") != "123" {
		t.Errorf("HEAD /api/v3/user: status=%d Content-Length=%q, want 123", resp.StatusCode, resp.Header.Get("Content-Length"))
	}

	// 4. URL-encoded slash in REST path is preserved.
	resp, err = tlsClient.Get("https://" + host + "/api/v3/repos/o/r/branches/feat%2Fbar")
	if err != nil {
		t.Fatal(err)
	}
	var branchResp map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&branchResp)
	resp.Body.Close()
	if branchResp["escaped"] != "/repos/o/r/branches/feat%2Fbar" {
		t.Errorf("escaped path = %q", branchResp["escaped"])
	}

	// 5. GraphQL /api/graphql.
	resp, err = tlsClient.Post("https://"+host+"/api/graphql", "application/json", strings.NewReader(`{"query":"{viewer{login}}"}`))
	if err != nil {
		t.Fatal(err)
	}
	gqlBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(gqlBody), "octocat") {
		t.Errorf("graphql: %d %s", resp.StatusCode, gqlBody)
	}

	// 6. Uploads /api/uploads.
	resp, err = tlsClient.Post("https://"+host+"/api/uploads/repos/o/r/releases/1/assets?name=a.tgz", "application/octet-stream", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	var upResp map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&upResp)
	resp.Body.Close()
	if upResp["path"] != "/repos/o/r/releases/1/assets" || upResp["query"] != "name=a.tgz" || upResp["body"] != "payload" {
		t.Errorf("uploads: %+v", upResp)
	}

	// 7. Subdomain routing: api.<host> over HTTPS (covered by name-constrained local CA!).
	resp, err = tlsClient.Get("https://api." + host + "/user")
	if err != nil {
		t.Fatalf("api subdomain: %v", err)
	}
	var subResp map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&subResp)
	resp.Body.Close()
	if subResp["url"] != "https://api."+host+"/users/octocat" || subResp["upload_url"] != "https://uploads."+host+"/repos/o/r/releases/1/assets{?name,label}" {
		t.Errorf("api subdomain rewrite: %+v", subResp)
	}

	// 8. Git Smart HTTP over both HTTPS and plain HTTP.
	resp, err = tlsClient.Get("https://" + host + "/octocat/hello.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	gitBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gitBody) != "GET /octocat/hello.git/info/refs?service=git-upload-pack " {
		t.Errorf("git info/refs: %d %q", resp.StatusCode, gitBody)
	}

	resp, err = http.Post(httpSrv.URL+"/octocat/hello.git/git-receive-pack", "application/x-git-receive-pack-request", strings.NewReader("packdata"))
	if err != nil {
		t.Fatal(err)
	}
	gitBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gitBody) != "POST /octocat/hello.git/git-receive-pack packdata" {
		t.Errorf("git receive-pack over HTTP: %d %q", resp.StatusCode, gitBody)
	}

	// 9. Git repo rename redirect is rewritten to the proxy host.
	resp, err = tlsClient.Get("https://" + host + "/old/repo.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "https://"+host+"/new/repo.git/info/refs?service=git-upload-pack" {
		t.Errorf("git redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 10. Git 401 is converted to 403 without WWW-Authenticate so git never calls askpass.
	resp, err = tlsClient.Get("https://" + host + "/revoked/repo.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	revokedBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("WWW-Authenticate") != "" || !strings.Contains(string(revokedBody), "re-authorize") {
		t.Errorf("git 401->403: status=%d www-auth=%q body=%q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"), revokedBody)
	}

	// 10b. Browser cross-origin requests and CORS preflights are refused with 403.
	for _, tc := range []struct {
		name   string
		method string
		hdr    string
		val    string
	}{
		{"origin header", "POST", "Origin", "https://evil.example"},
		{"cross-site sec-fetch", "POST", "Sec-Fetch-Site", "cross-site"},
		{"options preflight", "OPTIONS", "", ""},
	} {
		r, _ := http.NewRequest(tc.method, "https://"+host+"/api/graphql", strings.NewReader(`{"query":"{viewer{login}}"}`))
		if tc.hdr != "" {
			r.Header.Set(tc.hdr, tc.val)
		}
		resp, err = tlsClient.Do(r)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", tc.name, resp.StatusCode)
		}
	}

	// 11. Unsupported & unsafe paths are rejected with 404.
	for _, bad := range []string{
		"/settings/tokens",
		"/octocat/hello.git/info/refs?service=evil",
		"/octocat/hello.git/HEAD",
		"/api/v3/../login",
	} {
		resp, err = tlsClient.Get("https://" + host + bad)
		if err != nil {
			t.Fatalf("%s: %v", bad, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", bad, resp.StatusCode)
		}
	}
}

func TestParseDNSAndDefaultGateway(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", "", false},
		{"10.44.255.0", "10.44.255.0:53", false},
		{"10.44.255.0:5353", "10.44.255.0:5353", false},
		{"not-an-ip", "", true},
		{":53", "", true},
	} {
		got, err := parseDNS(tc.in)
		if tc.bad && err == nil {
			t.Errorf("parseDNS(%q): expected error, got %q", tc.in, got)
		}
		if !tc.bad && (err != nil || got != tc.want) {
			t.Errorf("parseDNS(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}

	route := filepath.Join(t.TempDir(), "route")
	// 10.44.255.0 in little-endian hex is 00FF2C0A; 10.44.255.2 is 02FF2C0A.
	content := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"router\t00000000\t02FF2C0A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"router\t00000000\t00FF2C0A\t0003\t0\t0\t10\t00000000\t0\t0\t0\n"
	if err := os.WriteFile(route, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gw, err := defaultGateway(route)
	if err != nil {
		t.Fatalf("defaultGateway: %v", err)
	}
	if !gw.Is4() {
		t.Fatalf("unexpected gateway %v", gw)
	}
}
