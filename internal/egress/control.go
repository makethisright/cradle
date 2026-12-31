package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/portal"
)

// CtrlSocket returns the path to cradle-egress@<tenant>'s control Unix socket
// given its helper socket path (/run/cradle-egress/<tenant>/sock).
func CtrlSocket(helperSocket string) string {
	return filepath.Join(filepath.Dir(helperSocket), "ctrl.sock")
}

// TenantCtrlSocket returns the control Unix socket path for tenant.
func TenantCtrlSocket(tenant string) string {
	return filepath.Join("/run/cradle-egress", tenant, "ctrl.sock")
}

type syncRequest struct {
	Portal string                   `json:"portal"`
	Pairs  []core.PortalAllowedPair `json:"pairs"`
}

// ServeControl serves drain, sync, and metrics endpoints for cradle daemon
// over a Unix socket in the helper's RuntimeDirectory.
func ServeControl(ctx context.Context, sockPath string, h *Helper) error {
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(sockPath, 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /drain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h.Drain(r.URL.Query().Get("ack")))
	})
	mux.HandleFunc("POST /sync", func(w http.ResponseWriter, r *http.Request) {
		var req syncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := h.Sync(req.Portal, req.Pairs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h.Metrics())
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// ErrNotRunning means that the tenant's helper doesn't run, as its router
// doesn't, or is about to start.
var ErrNotRunning = errors.New("the egress helper is not running")

func unixClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true, // each call has its own Transport, so nothing would close idle connections
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				c, err := d.DialContext(ctx, "unix", sockPath)
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
					return nil, ErrNotRunning
				}
				return c, err
			},
		},
	}
}

// Drain fetches buffered rollups and dns_cache deltas from
// cradle-egress@<tenant>. ack is the ID of the last batch that was saved.
func Drain(ctx context.Context, sockPath, ack string) (portal.DrainBatch, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/drain?ack="+url.QueryEscape(ack), nil)
	if err != nil {
		return portal.DrainBatch{}, err
	}
	resp, err := unixClient(sockPath).Do(req)
	if err != nil {
		return portal.DrainBatch{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return portal.DrainBatch{}, fmt.Errorf("drain: status %s", resp.Status)
	}
	var batch portal.DrainBatch
	err = json.NewDecoder(resp.Body).Decode(&batch)
	return batch, err
}

// Sync pushes the active allowed (client_ip, dest_ip) pairs for portalName to
// cradle-egress@<tenant>.
func Sync(ctx context.Context, sockPath, portalName string, pairs []core.PortalAllowedPair) error {
	body, err := json.Marshal(syncRequest{Portal: portalName, Pairs: pairs})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/sync", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := unixClient(sockPath).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("sync %s: %s: %s", portalName, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// ScrapeMetrics fetches low-cardinality portal metrics from cradle-egress@<tenant>.
func ScrapeMetrics(ctx context.Context, sockPath string) (MetricsSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/metrics", nil)
	if err != nil {
		return MetricsSnapshot{}, err
	}
	resp, err := unixClient(sockPath).Do(req)
	if err != nil {
		return MetricsSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return MetricsSnapshot{}, fmt.Errorf("metrics: status %s", resp.Status)
	}
	var snap MetricsSnapshot
	err = json.NewDecoder(resp.Body).Decode(&snap)
	return snap, err
}
