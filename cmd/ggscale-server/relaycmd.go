package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/lifecycle"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/relay"
)

// runRelayCommand runs the standalone TURN relay process (`ggscale-server
// relay`): only the pion listener, no database / HTTP API / matchmaker. It is
// the process deployed on a dedicated relay VM. The credential issuer is built
// solely so the TURN AuthHandler can verify incoming usernames — this node
// never mints credentials for clients (the app hosts do).
func runRelayCommand() error {
	rc, err := config.LoadRelay()
	if err != nil {
		return err
	}
	logger := newLogger(rc.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	issuer := relay.NewIssuerWithSecrets(rc.Secrets(), rc.Realm, rc.CredTTL).WithMaxSession(rc.MaxSession)
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP:             rc.PublicIP,
		BindAddr:             rc.BindAddr,
		BindPort:             rc.UDPPort,
		TCPPort:              rc.TCPPort,
		TLSPort:              rc.TLSPort,
		TLSCertFile:          rc.TLSCertFile,
		TLSKeyFile:           rc.TLSKeyFile,
		RelayMinPort:         rc.MinPort,
		RelayMaxPort:         rc.MaxPort,
		MaxAllocations:       rc.MaxAllocations,
		PlayerAllocPerMinute: rc.PlayerAllocPerMinute,
		PlayerAllocBurst:     rc.PlayerAllocBurst,
		AllowPrivatePeers:    rc.AllowPrivatePeers,
		Logger:               logger,
		Issuer:               issuer,

		MaxAllocationsPerPlayer: rc.MaxAllocationsPerPlayer,
		MaxAllocationsPerTenant: rc.MaxAllocationsPerTenant,
		AllocationMaxBPS:        rc.AllocationMaxBPS,
		MaxPermissions:          rc.MaxPermissions,
		StreamAuthTimeout:       rc.StreamAuthTimeout,
		StreamIdleTimeout:       rc.StreamIdleTimeout,
		StreamWriteTimeout:      rc.StreamWriteTimeout,
		MaxStreamsPerIP:         rc.MaxStreamsPerIP,
	})
	if err != nil {
		return fmt.Errorf("relay: %w", err)
	}
	defer func() { _ = srv.Close() }()
	logger.Info("standalone relay listening",
		"public_ip", rc.PublicIP, "bind", rc.BindAddr, "udp_port", rc.UDPPort,
		"tcp_port", rc.TCPPort, "tls_port", rc.TLSPort, "realm", rc.Realm,
		"relay_min_port", rc.MinPort, "relay_max_port", rc.MaxPort,
		"max_allocations", rc.MaxAllocations,
		"max_allocations_per_player", rc.MaxAllocationsPerPlayer,
		"max_allocations_per_tenant", rc.MaxAllocationsPerTenant,
		"allocation_max_bps", rc.AllocationMaxBPS)

	lc := newRelayLifecycle(rc, srv)
	stopHealth, err := startRelayHealth(rc, srv, lc, logger)
	if err != nil {
		return err
	}
	if stopHealth != nil {
		defer stopHealth()
	}
	lc.MarkReady()

	<-ctx.Done()
	// Restore default signal handling: a second SIGTERM or SIGINT kills the
	// process at once and skips the rest of shutdown.
	stop()
	logger.Info("relay draining", "drain_timeout", rc.DrainTimeout.String(), "active_allocations", srv.ActiveAllocations())
	remaining := lc.Shutdown(rc.DrainTimeout)
	logger.Info("relay shutting down", "remaining_allocations", remaining)
	return nil
}

// newRelayLifecycle builds the relay node's lifecycle controller: draining
// refuses new TURN allocations, and the work a drain waits on is the live
// allocations.
func newRelayLifecycle(rc *config.RelayConfig, srv *relay.Server) *lifecycle.Controller {
	return lifecycle.New(lifecycle.Config{
		Role:      "relay",
		Commit:    buildCommit(),
		Token:     rc.LifecycleToken,
		ReadToken: rc.LifecycleReadToken,
		Work:      srv,
		Details: func() map[string]any {
			return map[string]any{
				"active_allocations": srv.ActiveAllocations(),
				"public_ip":          srv.PublicIP(),
				"transports":         srv.Transports(),
			}
		},
	})
}

// startRelayHealth serves /healthz, /metrics and the lifecycle routes for the
// monitoring host and deploy tooling to reach the relay node over the tailnet.
// Returns (nil, nil) when no address is configured, and a non-nil error if the
// listener can't bind — so a bad or in-use RELAY_HEALTH_ADDR fails the process
// fast rather than silently leaving the scrape target down.
func startRelayHealth(rc *config.RelayConfig, srv *relay.Server, lc *lifecycle.Controller, logger *slog.Logger) (func(), error) {
	if rc.HealthAddr == "" {
		return nil, nil
	}
	mux, err := relayHealthMux(rc, srv, lc)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", rc.HealthAddr)
	if err != nil {
		return nil, fmt.Errorf("relay health server: bind %s: %w", rc.HealthAddr, err)
	}
	srvHTTP := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if serr := srvHTTP.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			logger.Error("relay health server", "error", serr)
		}
	}()
	logger.Info("relay health server listening", "addr", rc.HealthAddr)
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srvHTTP.Shutdown(shutdownCtx)
	}, nil
}

// relayHealthMux builds the relay health listener's routes: /healthz
// (liveness, open), /metrics (behind rc.MetricsToken when set), and the
// shared lifecycle routes.
func relayHealthMux(rc *config.RelayConfig, srv *relay.Server, lc *lifecycle.Controller) (*http.ServeMux, error) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	up := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ggscale_relay_up",
		Help: "1 while the standalone relay process is serving.",
	})
	up.Set(1)
	reg.MustRegister(up)
	registerRelayServerMetrics(reg, srv)
	observability.RegisterBuildInfo(reg, release, buildCommit())
	if err := lc.Register(reg); err != nil {
		return nil, fmt.Errorf("relay lifecycle metrics: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("/metrics", lifecycle.RequireBearer(rc.MetricsToken, promhttp.HandlerFor(reg, promhttp.HandlerOpts{})))
	lc.Mount(mux)
	return mux, nil
}
