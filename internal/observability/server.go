package observability

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"time"
)

type StatusProvider func() map[string]any

// HealthServer exposes a strictly loopback-only HTTP server (/healthz, /status)
// for lightweight local monitoring without opening any LAN port.
type HealthServer struct {
	addr   string
	server *http.Server
}

func StartHealthServer(addr string, isHealthy func() bool, provider StatusProvider) (*HealthServer, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, errors.New("observability: health_addr must bind to loopback (127.0.0.1 / localhost)")
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	startedAt := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ok := isHealthy != nil && isHealthy()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             ok,
			"uptime_seconds": int64(time.Since(startedAt).Seconds()),
		})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		payload := map[string]any{
			"uptime_seconds": int64(time.Since(startedAt).Seconds()),
			"goroutines":     runtime.NumGoroutine(),
			"heap_alloc_mb":  float64(mem.HeapAlloc) / (1024 * 1024),
			"sys_mb":         float64(mem.Sys) / (1024 * 1024),
		}
		if provider != nil {
			for k, v := range provider() {
				payload[k] = v
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(payload)
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("health server stopped", "addr", addr, "err", err)
		}
	}()
	return &HealthServer{addr: ln.Addr().String(), server: srv}, nil
}

func (h *HealthServer) Addr() string {
	if h == nil {
		return ""
	}
	return h.addr
}

func (h *HealthServer) Close() {
	if h == nil || h.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = h.server.Shutdown(ctx)
}
