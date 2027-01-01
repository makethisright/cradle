package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	errNotAuthorized = errors.New("cradle-github: not authorized yet; complete GitHub OAuth via the Cradle proxy")
	errTokenExpired  = errors.New("cradle-github: GitHub token expired and cannot be refreshed; re-authorize via the Cradle proxy")
)

const refreshLeadTime = 5 * time.Minute

// Token holds the GitHub OAuth access token and associated metadata persisted
// in the service's state directory.
type Token struct {
	ClientID              string    `json:"client_id,omitempty"`
	AccessToken           string    `json:"access_token"`
	TokenType             string    `json:"token_type,omitempty"`
	Scope                 string    `json:"scope,omitempty"`
	RefreshToken          string    `json:"refresh_token,omitempty"`
	ExpiresAt             time.Time `json:"expires_at,omitzero"`
	RefreshTokenExpiresAt time.Time `json:"refresh_token_expires_at,omitzero"`
	Login                 string    `json:"login,omitempty"`
	UserID                int64     `json:"user_id,omitempty"`
	AuthorizedBy          string    `json:"authorized_by,omitempty"`
	AuthorizedAt          time.Time `json:"authorized_at,omitzero"`
}

// TokenStatus is the non-secret view of a Token safe to render on the web UI.
type TokenStatus struct {
	Connected    bool
	Login        string
	Scope        string
	AuthorizedBy string
	AuthorizedAt time.Time
	ExpiresAt    time.Time
	CanRefresh   bool
}

type tokenStore struct {
	path     string
	clientID string

	mu        sync.RWMutex
	tok       *Token
	gen       uint64 // incremented on every Save or Clear to detect concurrent disconnect/re-auth
	refreshMu sync.Mutex
}

func newTokenStore(stateDir, clientID string) *tokenStore {
	return &tokenStore{path: filepath.Join(stateDir, "token.json"), clientID: clientID}
}

func (s *tokenStore) Load() error {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read token: %w", err)
	}
	if len(b) == 0 {
		slog.Warn("ignoring empty token file; starting disconnected", "path", s.path)
		return nil
	}
	var tok Token
	if err := json.Unmarshal(b, &tok); err != nil {
		// Treat a damaged token file as disconnected so the OAuth web UI stays up
		// and the user can re-authorize without manual filesystem intervention.
		slog.Warn("ignoring corrupt token file; starting disconnected", "path", s.path, "error", err)
		return nil
	}
	if tok.AccessToken == "" {
		return nil
	}
	if s.clientID != "" && tok.ClientID != "" && tok.ClientID != s.clientID {
		slog.Warn("ignoring stored token for different client ID; starting disconnected", "path", s.path)
		return nil
	}
	s.mu.Lock()
	s.tok = &tok
	s.mu.Unlock()
	return nil
}

func (s *tokenStore) Save(tok Token) error {
	if tok.AccessToken == "" {
		return errors.New("cannot save empty access token")
	}
	if tok.ClientID == "" {
		tok.ClientID = s.clientID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeLocked(tok); err != nil {
		return err
	}
	cp := tok
	s.tok = &cp
	s.gen++
	return nil
}

func (s *tokenStore) writeLocked(tok Token) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "token-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (s *tokenStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tok = nil
	s.gen++
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *tokenStore) Status() TokenStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.tok == nil || s.tok.AccessToken == "" {
		return TokenStatus{}
	}
	return TokenStatus{
		Connected:    true,
		Login:        s.tok.Login,
		Scope:        s.tok.Scope,
		AuthorizedBy: s.tok.AuthorizedBy,
		AuthorizedAt: s.tok.AuthorizedAt,
		ExpiresAt:    s.tok.ExpiresAt,
		CanRefresh:   s.tok.RefreshToken != "",
	}
}

// AccessToken returns a valid GitHub access token, refreshing it if it is
// expiring soon and a refresh token is available.
func (s *tokenStore) AccessToken(ctx context.Context, refresh func(context.Context, string) (Token, error)) (string, error) {
	s.mu.RLock()
	tok := s.tok
	s.mu.RUnlock()
	if tok == nil || tok.AccessToken == "" {
		return "", errNotAuthorized
	}
	if !needsRefresh(tok, time.Now()) {
		return tok.AccessToken, nil
	}

	// Serialize refreshes so concurrent requests do not rotate the refresh token twice.
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	s.mu.RLock()
	tok = s.tok
	gen := s.gen
	s.mu.RUnlock()
	if tok == nil || tok.AccessToken == "" {
		return "", errNotAuthorized
	}
	now := time.Now()
	if !needsRefresh(tok, now) {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" || refresh == nil {
		if now.After(tok.ExpiresAt) {
			return "", errTokenExpired
		}
		return tok.AccessToken, nil
	}
	if !tok.RefreshTokenExpiresAt.IsZero() && now.After(tok.RefreshTokenExpiresAt) {
		return "", errTokenExpired
	}
	// Detach from caller cancellation so a box disconnecting mid-refresh cannot
	// lose a rotated single-use GitHub App refresh token.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	next, err := refresh(refreshCtx, tok.RefreshToken)
	if err != nil {
		if now.Before(tok.ExpiresAt) {
			return tok.AccessToken, nil
		}
		return "", fmt.Errorf("refresh GitHub token: %w", err)
	}
	if next.ClientID == "" {
		next.ClientID = tok.ClientID
	}
	if next.Login == "" {
		next.Login = tok.Login
	}
	if next.UserID == 0 {
		next.UserID = tok.UserID
	}
	if next.AuthorizedBy == "" {
		next.AuthorizedBy = tok.AuthorizedBy
	}
	if next.AuthorizedAt.IsZero() {
		next.AuthorizedAt = tok.AuthorizedAt
	}
	if next.RefreshToken == "" {
		next.RefreshToken = tok.RefreshToken
		next.RefreshTokenExpiresAt = tok.RefreshTokenExpiresAt
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		// Token was cleared (disconnected) or replaced by a new OAuth login while refreshing.
		if s.tok == nil || s.tok.AccessToken == "" {
			return "", errNotAuthorized
		}
		return s.tok.AccessToken, nil
	}
	// Commit in memory before writing to disk so a transient disk error does not
	// lose a rotated single-use GitHub App refresh token.
	cp := next
	s.tok = &cp
	s.gen++
	if err := s.writeLocked(next); err != nil {
		slog.Error("failed to persist refreshed GitHub token; keeping in memory", "error", err)
	}
	return next.AccessToken, nil
}

func needsRefresh(tok *Token, now time.Time) bool {
	return !tok.ExpiresAt.IsZero() && !now.Add(refreshLeadTime).Before(tok.ExpiresAt)
}
