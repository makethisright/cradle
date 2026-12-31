// Command cradle-github is a GitHub API and Git Smart HTTP proxy that handles
// GitHub OAuth on behalf of the user so boxes need no GitHub credentials.
//
// Services with Type=github run it: boxes reach the proxy over HTTP (:80) and
// HTTPS (:443, using a local CA served at /ca.crt), while users authorize the
// service via web OAuth forwarded from the Cradle proxy over -web-socket.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/gatewaydns"
	"github.com/makethisright/cradle/internal/localca"
)

func main() {
	applog.Setup()
	if err := run(os.Args[1:]); err != nil {
		slog.Error("cradle-github failed", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("cradle-github", flag.ContinueOnError)
	httpAddr := fs.String("http", ":80", "address for HTTP box traffic (empty to disable)")
	httpsAddr := fs.String("https", ":443", "address for HTTPS box traffic with local CA (empty to disable)")
	webSocket := fs.String("web-socket", "", "Unix socket path for proxy-forwarded OAuth web UI (empty to disable)")
	stateDir := fs.String("state-dir", os.Getenv("STATE_DIRECTORY"), "persistent directory for the local CA and OAuth token")
	host := fs.String("host", "github.cyac.internal", "primary hostname boxes use to reach this service")
	clientID := fs.String("client-id", "", "GitHub OAuth App or GitHub App client ID")
	clientSecretFile := fs.String("client-secret-file", "", "file holding the GitHub OAuth client secret")
	scopes := fs.String("scopes", "repo read:org", `space- or comma-separated GitHub OAuth scopes ("none" to omit)`)
	githubURL := fs.String("github-url", "https://github.com", "upstream GitHub web/git base URL")
	apiURL := fs.String("api-url", "https://api.github.com", "upstream GitHub API base URL")
	uploadsURL := fs.String("uploads-url", "https://uploads.github.com", "upstream GitHub uploads base URL")
	dnsServer := fs.String("dns", "", "DNS server (IP or host:port); defaults to the default gateway on port 53")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *clientID == "" {
		return errors.New("-client-id is required")
	}
	secret, err := readSecret(*clientSecretFile)
	if err != nil {
		return err
	}
	if *stateDir == "" {
		return errors.New("-state-dir (or STATE_DIRECTORY) is required")
	}
	primaryHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(*host), "."))
	if primaryHost == "" {
		return errors.New("-host is required")
	}
	dnsAddr, err := gatewaydns.ParseServer(*dnsServer)
	if err != nil {
		return err
	}
	tr := gatewaydns.Transport(dnsAddr)
	normalizedScopes := normalizeScopes(*scopes)

	var ca *localca.CA
	var caPEM []byte
	var caFingerprint string
	if *httpsAddr != "" {
		// Store CA per host so changing --host creates a fresh CA instead of failing LoadOrCreate.
		ca, err = localca.LoadOrCreate(filepath.Join(*stateDir, "ca", primaryHost), primaryHost)
		if err != nil {
			return err
		}
		ca.HostPolicy = func(_ context.Context, name string) error {
			name = strings.ToLower(strings.TrimSuffix(name, "."))
			if name == primaryHost || name == "api."+primaryHost || name == "uploads."+primaryHost {
				return nil
			}
			return fmt.Errorf("unknown host %q", name)
		}
		caPEM = ca.PEM()
		caFingerprint = ca.Fingerprint()
		slog.Info("local CA ready", "host", primaryHost, "sha256", caFingerprint)
	}

	store := newTokenStore(*stateDir, *clientID)
	if err := store.Load(); err != nil {
		return err
	}

	oauth := newOAuthServer(oauthConfig{
		ClientID:      *clientID,
		ClientSecret:  secret,
		Scopes:        normalizedScopes,
		Host:          primaryHost,
		GitHubURL:     *githubURL,
		APIURL:        *apiURL,
		CAPEM:         caPEM,
		CAFingerprint: caFingerprint,
		HTTPClient:    &http.Client{Transport: tr, Timeout: 30 * time.Second},
	}, store)

	box, err := newBoxProxy(primaryHost, *githubURL, *apiURL, *uploadsURL, caPEM, func(ctx context.Context) (string, error) {
		return store.AccessToken(ctx, oauth.refreshToken)
	}, tr)
	if err != nil {
		return err
	}
	boxHandler := box.handler()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var servers []*http.Server
	ended := make(chan error, 3)

	if *httpAddr != "" {
		ln, err := net.Listen("tcp", *httpAddr)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: boxHandler, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		go func() { ended <- srv.Serve(ln) }()
		slog.Info("listening for box HTTP", "addr", ln.Addr().String(), "host", primaryHost)
	}

	if *httpsAddr != "" {
		ln, err := net.Listen("tcp", *httpsAddr)
		if err != nil {
			return err
		}
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				if hello.ServerName == "" || ca.HostPolicy(hello.Context(), hello.ServerName) != nil {
					return nil, nil
				}
				return ca.GetCertificate(hello)
			},
		}
		srv := &http.Server{Handler: boxHandler, TLSConfig: tlsCfg, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		go func() { ended <- srv.ServeTLS(ln, "", "") }()
		slog.Info("listening for box HTTPS", "addr", ln.Addr().String(), "host", primaryHost)
	}

	if *webSocket != "" {
		if err := os.MkdirAll(filepath.Dir(*webSocket), 0o700); err != nil {
			return err
		}
		_ = os.Remove(*webSocket)
		ln, err := net.Listen("unix", *webSocket)
		if err != nil {
			return err
		}
		if err := os.Chmod(*webSocket, 0o600); err != nil {
			ln.Close()
			return err
		}
		srv := &http.Server{Handler: oauth.handler(), ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, srv)
		go func() { ended <- srv.Serve(ln) }()
		slog.Info("listening for OAuth web UI", "socket", *webSocket)
	}

	if len(servers) == 0 {
		return errors.New("no listeners enabled")
	}

	select {
	case err := <-ended:
		if ctx.Err() == nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutCtx)
	}
	return nil
}

func readSecret(path string) (string, error) {
	if path == "" {
		return "", errors.New("-client-secret-file is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" || strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("%s: want one non-empty line", path)
	}
	return v, nil
}

func normalizeScopes(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.EqualFold(s, "none") {
		return ""
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	return strings.Join(parts, " ")
}
