// Command ggscale-server is the ggscale control-plane HTTP server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/billing"
	"github.com/automoto/gg-scale/internal/cache/instrument"
	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/entitlement"
	"github.com/automoto/gg-scale/internal/fleet"
	fleetbuild "github.com/automoto/gg-scale/internal/fleet/build"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	"github.com/automoto/gg-scale/internal/gamesession"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/lifecycle"
	"github.com/automoto/gg-scale/internal/mailer"
	_ "github.com/automoto/gg-scale/internal/mailer/noop"
	_ "github.com/automoto/gg-scale/internal/mailer/smtp"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/middleware"
	migraterunner "github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/netguard"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/relay"
	"github.com/automoto/gg-scale/internal/relaymeter"
	"github.com/automoto/gg-scale/internal/relaynode"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/serverlist"
	"github.com/automoto/gg-scale/internal/sso"
	"github.com/automoto/gg-scale/internal/storagelimit"
	"github.com/automoto/gg-scale/internal/tenant"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/verifycode"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := runMigrateCommand(os.Args[2:]); err != nil {
				slog.Error("migrate command failed", "error", err)
				os.Exit(1)
			}
			return
		case "relay":
			if err := runRelayCommand(); err != nil {
				slog.Error("relay command failed", "error", err)
				os.Exit(1)
			}
			return
		case "turn-check":
			if err := runTurnCheck(context.Background(), os.Args[2:], os.Getenv, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
	}
	if err := run(); err != nil {
		slog.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

// migrateCmd is a parsed `ggscale-server migrate ...` invocation.
type migrateCmd struct {
	action  string // "version" | "force"
	version int    // target version for "force"
}

// parseMigrateArgs validates the arguments after `migrate`. It is pure so the
// argument handling can be unit-tested without a database.
func parseMigrateArgs(args []string) (migrateCmd, error) {
	if len(args) == 0 {
		return migrateCmd{}, errors.New("usage: ggscale-server migrate <version|force <n>>")
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			return migrateCmd{}, errors.New("usage: ggscale-server migrate version")
		}
		return migrateCmd{action: "version"}, nil
	case "force":
		if len(args) != 2 {
			return migrateCmd{}, errors.New("usage: ggscale-server migrate force <version>")
		}
		v, err := strconv.Atoi(args[1])
		if err != nil {
			return migrateCmd{}, fmt.Errorf("migrate force: invalid version %q", args[1])
		}
		if v < 0 {
			return migrateCmd{}, fmt.Errorf("migrate force: version must be >= 0, got %d", v)
		}
		return migrateCmd{action: "force", version: v}, nil
	default:
		return migrateCmd{}, fmt.Errorf("unknown migrate subcommand %q", args[0])
	}
}

// runMigrateCommand implements the `migrate` maintenance subcommands so an
// operator can inspect and repair migration state without booting the server.
// `version` reports the current version and dirty flag; `force <n>` clears a
// dirty flag by pinning the version to the last good migration (see
// migrate.Runner.Force).
func runMigrateCommand(args []string) error {
	cmd, err := parseMigrateArgs(args)
	if err != nil {
		return err
	}
	cfg, err := config.LoadMigrate()
	if err != nil {
		return err
	}
	slog.SetDefault(newLogger(cfg.LogLevel))

	mr, err := migraterunner.New(migrationURL(cfg), cfg.MigrationsDir)
	if err != nil {
		return fmt.Errorf("migrate init: %w", err)
	}
	defer func() { _ = mr.Close() }()

	switch cmd.action {
	case "version":
		v, dirty, err := mr.Version()
		if err != nil {
			return fmt.Errorf("migrate version: %w", err)
		}
		fmt.Printf("version=%d dirty=%t\n", v, dirty)
		return nil
	case "force":
		if err := mr.Force(cmd.version); err != nil {
			return fmt.Errorf("migrate force %d: %w", cmd.version, err)
		}
		slog.Info("migration version forced", "version", cmd.version)
		return nil
	default:
		return fmt.Errorf("unknown migrate action %q", cmd.action)
	}
}

// relayDrainNotice is the realtime message that tells clients to move off a
// draining relay before moveBy.
func relayDrainNotice(n relaynode.Node, moveBy time.Time) (realtime.Message, error) {
	payload, err := json.Marshal(struct {
		TURNURLs []string `json:"turn_urls"`
		MoveBy   string   `json:"move_by"`
	}{n.TURNURLs, moveBy.UTC().Format(time.RFC3339)})
	if err != nil {
		return realtime.Message{}, err
	}
	return realtime.Message{Type: "relay.draining", Payload: payload}, nil
}

// relayDrainBroadcaster sends the relay.draining notice to every connected
// player.
type relayDrainBroadcaster struct {
	hub    *realtime.Hub
	logger *slog.Logger
}

func (b relayDrainBroadcaster) RelayDraining(ctx context.Context, n relaynode.Node, moveBy time.Time) {
	msg, err := relayDrainNotice(n, moveBy)
	if err == nil {
		err = b.hub.Broadcast(ctx, msg)
	}
	if err != nil {
		b.logger.WarnContext(ctx, "relay.draining notice not sent", "node_id", n.ID, "err", err)
	}
}

// embeddedRelayNode is the relay running inside the API server, advertised
// with no region. It advertises urls (RELAY_EMBEDDED_URLS) when set, and
// otherwise its UDP listener at the public IP.
func embeddedRelayNode(urls []string, publicIP string, udpPort int) *relaynode.Node {
	if len(urls) > 0 {
		return &relaynode.Node{TURNURLs: urls}
	}
	return &relaynode.Node{
		TURNURLs: []string{"turn:" + net.JoinHostPort(publicIP, strconv.Itoa(udpPort)) + "?transport=udp"},
	}
}

// registerRelayServerMetrics exposes the relay Server's live-allocation gauge
// and the rejected-allocation / auth-failure / peer-filter counters on reg.
// These are the signals the ops runbook alerts on (port-range exhaustion,
// credential probing, attempts to relay into private space, bandwidth abuse).
func registerRelayServerMetrics(reg prometheus.Registerer, srv *relay.Server) {
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ggscale_relay_active_allocations",
		Help: "Currently live TURN relay allocations on this node.",
	}, func() float64 { return float64(srv.ActiveAllocations()) }))
	for reason, rejected := range map[string]func() int64{
		"node_cap":   srv.RejectedAllocations,
		"player_cap": srv.PlayerCapRejected,
		"tenant_cap": srv.TenantCapRejected,
	} {
		reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name:        "ggscale_relay_allocations_rejected_total",
			Help:        "TURN relay allocations refused by the node, player, or tenant allocation cap.",
			ConstLabels: prometheus.Labels{"reason": reason},
		}, func() float64 { return float64(rejected()) }))
	}
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "ggscale_relay_auth_failures_total",
		Help: "Rejected TURN auth attempts (bad/expired/unknown credentials or wrong realm).",
	}, func() float64 { return float64(srv.AuthFailures()) }))
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "ggscale_relay_alloc_throttled_total",
		Help: "Authenticated TURN ops refused by the per-player allocation rate limit.",
	}, func() float64 { return float64(srv.AllocThrottled()) }))
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "ggscale_relay_peer_rejected_total",
		Help: "CreatePermission/ChannelBind attempts refused because the peer address is private.",
	}, func() float64 { return float64(srv.PeerRejected()) }))
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "ggscale_relay_bandwidth_dropped_packets_total",
		Help: "Relayed packets dropped by the per-allocation bandwidth limit, both directions.",
	}, func() float64 { return float64(srv.BandwidthDropped()) }))
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)
	quota.SetLeaderboardsPerProject(int64(cfg.LeaderboardMaxPerProject))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// appCtx scopes the long-lived background loops. It outlives the signal so
	// sockets keep working during the SIGTERM drain wait, and is cancelled once
	// the HTTP server has shut down, which releases the hub's LISTEN connection
	// before the pool closes.
	appCtx, cancelApp := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelApp()

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := observability.NewMetrics(registry)
	observability.RegisterBuildInfo(registry, release, buildCommit())

	// Apply forward-only SQL migrations before anything else touches the DB.
	// Runner returns ErrNoChange internally as a no-op so this is safe on
	// every restart. Migrations need elevated rights (DDL, CREATE ROLE, RLS);
	// DB_MIGRATE_URL supplies them so DATABASE_URL can stay least-privilege.
	mr, err := migraterunner.New(migrationURL(cfg), cfg.MigrationsDir)
	if err != nil {
		return fmt.Errorf("migrate init: %w", err)
	}
	if err := mr.Up(); err != nil {
		_ = mr.Close()
		return fmt.Errorf("migrate up: %w", err)
	}
	if err := raiseFleetConnectionsFloor(cfg, mr.RaiseFloor); err != nil {
		_ = mr.Close()
		return fmt.Errorf("migrate: %w", err)
	}
	_ = mr.Close()
	logger.Info("migrations applied", "dir", cfg.MigrationsDir)

	// One tracer instance is shared by every pool: the query-duration
	// histogram registers once, so a read pool cannot double-register it.
	dbTracer := observability.NewPgxTracer(registry)
	pool, err := newDBPool(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBMinConns, cfg, dbTracer)
	if err != nil {
		return err
	}
	defer pool.Close()
	// This runs before pool.Close, which waits for the LISTEN connections.
	defer cancelApp()
	if err := db.AssertAppRole(ctx, pool, cfg.IsProduction()); err != nil {
		return err
	}

	// Cacheable reads and request token buckets are deliberately process-local.
	// Managed production currently runs one web process per service region, so
	// the API-key bucket is the regional bucket. Horizontal web scaling requires
	// a distributed API limiter (or an explicitly divided per-process quota)
	// before the published regional API envelope remains exact.
	store := instrument.New(memory.New(), registry)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = store.Close(shutdownCtx)
	}()

	m, err := mailer.New(cfg.MailProvider, cfg.SMTPAddr, cfg.SMTPUser, cfg.SMTPPassword, cfg.MailFrom, cfg.SMTPTLS)
	if err != nil {
		return fmt.Errorf("mailer: %w", err)
	}
	// One wrap covers every surface: the same Mailer instance fans out to the
	// api, control panel, and player-site handlers.
	m = mailer.Metered(mailer.Capped(m, cfg.MailSendMaxPerHour), metrics)

	appPool := db.NewPoolWithTimeout(pool, cfg.DBStatementTimeout)
	observability.RegisterPoolStats(registry, "primary", appPool.Stat)
	// The first data write of the start, after the migrations: the key check
	// row of server_secrets, then the seal of each plain row. A host whose
	// SERVER_ENC_KEY does not open the database stops here, before it writes
	// any other row.
	secrets, err := openServerSecrets(ctx, appPool, cfg)
	if err != nil {
		return err
	}
	tenantCap := ratelimit.NewPostgresConnectionCap(appPool, cfg.AppRegion, registry, cfg.RealtimeCapTimeout)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if closeErr := tenantCap.Close(shutdownCtx); closeErr != nil {
			logger.Warn("realtime connection-cap shutdown failed", "error", closeErr)
		}
	}()

	// Read pool: a distinct replica when DB_READ_URL is set, otherwise an alias
	// of the primary so every host runs identical code (only replica-adjacent
	// hosts set the var). Staleness-tolerant reads route here; see httpapi.
	readPool := appPool
	if cfg.DBReadURL != "" {
		readPgxPool, rerr := newDBPool(ctx, cfg.DBReadURL, cfg.DBReadMaxConns, cfg.DBMinConns, cfg, dbTracer)
		if rerr != nil {
			return rerr
		}
		defer readPgxPool.Close()
		if rerr := db.AssertAppRole(ctx, readPgxPool, cfg.IsProduction()); rerr != nil {
			return rerr
		}
		readPool = db.NewReadPoolWithTimeout(readPgxPool, cfg.DBStatementTimeout)
		observability.RegisterPoolStats(registry, "read", readPool.Stat)
		slog.Info("read replica pool enabled", "max_conns", cfg.DBReadMaxConns)
	}
	// The ciphers of the row data (TOTP secrets, Steam keys, fleet config
	// values). With no SERVER_ENC_KEY: TWO_FACTOR_ENC_KEY and
	// CREDENTIAL_ENC_KEY, or keys generated into the database, so 2FA works
	// with zero configuration. With SERVER_ENC_KEY: the data key, and each
	// row in an older format is converted to it here, before the server
	// takes requests. Rows that do not convert stop the start, unless
	// SECRET_CONVERSION_SKIP_UNREADABLE is set.
	tfCipher, credCipher, err := secretconvert.Load(ctx, appPool, secrets, secretconvert.Settings{
		TwoFactorEncKey:  cfg.TwoFactorEncKey,
		CredentialEncKey: cfg.CredentialEncKey,
		BatchSize:        cfg.SecretConversionBatchSize,
		SkipUnreadable:   cfg.SecretConversionSkipUnreadable,
	}, logger)
	if err != nil {
		return err
	}
	emailVerifySigningKey, err := verifycode.LoadSigningKey(ctx, secrets, cfg.EmailVerifySigningKey)
	if err != nil {
		return err
	}
	var controlPanelCSRFKey []byte
	if cfg.ControlPanelEnabled {
		controlPanelCSRFKey, err = controlpanel.LoadCSRFKey(ctx, secrets)
		if err != nil {
			return err
		}
	}
	// Same zero-config pattern for the player-JWT key: JWT_SIGNING_KEY wins,
	// otherwise the auto-generated database key keeps sessions valid across
	// restarts and instances.
	signer, err := auth.Load(ctx, secrets, cfg.JWTSigningKey)
	if err != nil {
		return err
	}
	authorizer, err := rbac.NewAuthorizerWithOptions(appPool, rbac.Options{
		PolicyReloadInterval: cfg.RBACPolicyReloadInterval,
		FeatureGrantCacheTTL: cfg.FeatureGrantCacheTTL,
	})
	if err != nil {
		return fmt.Errorf("rbac: %w", err)
	}
	defer authorizer.Close()
	// Internal entitlement API: dormant unless explicitly enabled. The bearer
	// token is auto-generated into server_secrets on first boot unless
	// ENTITLEMENT_API_TOKEN pins one.
	var entitlementToken string
	if cfg.EntitlementAPIEnabled {
		entitlementToken, err = entitlement.LoadToken(ctx, secrets, cfg.EntitlementAPIToken)
		if err != nil {
			return err
		}
	}
	// Billing upgrade handoff key: only loaded (and, if absent, generated)
	// when the upgrade link-out is configured.
	var billingHandoffKey []byte
	if cfg.BillingUpgradeURL != "" {
		billingHandoffKey, err = billing.LoadHandoffKey(ctx, secrets, cfg.BillingHandoffKey)
		if err != nil {
			return err
		}
	}

	var controlPanelBootstrap *controlpanel.Bootstrap
	if cfg.ControlPanelEnabled {
		tokenOutput, err := cfg.BootstrapTokenOutput()
		if err != nil {
			return err
		}
		controlPanelBootstrap, err = loadBootstrapWithin(ctx, cfg.DBStatementTimeout, func(stepCtx context.Context) (*controlpanel.Bootstrap, error) {
			return controlpanel.LoadBootstrap(stepCtx, appPool, tokenOutput, cfg.ControlPanelBootstrapTokenFile, logger, os.Stderr)
		})
		if err != nil {
			return err
		}
	}

	fleetMgr, fleetCloser, err := buildFleet(cfg, appPool, credCipher, authorizer, logger)
	if err != nil {
		return err
	}
	if fleetCloser != nil {
		defer func() { _ = fleetCloser.Close() }()
	}
	pluginInfo := pluginInfoFromCloser(appCtx, fleetMgr, fleetCloser)

	// The relay carries realtime messages to players whose socket is on
	// another server host.
	hub := realtime.NewHub().WithRelay(appPool)
	go hub.RunRelay(appCtx)

	// Relay credentials list the registered relay nodes the probe job last
	// saw active, plus the relay embedded here, if any.
	relayNodes := relaynode.NewStore(appPool)
	registry.MustRegister(relaynode.NewCollector(relayNodes.List))
	var relayIssuer *relay.Issuer
	var relaySelector httpapi.RelayNodeSelector
	if !cfg.FeatureP2PRelayEnabled {
		logger.Warn("p2p relay disabled: FEATURE_P2P_RELAY_ENABLED=false")
	}
	if cfg.FeatureP2PRelayEnabled && cfg.RelaySharedSecret != "" {
		relayIssuer = relay.NewIssuerWithSecrets(cfg.RelaySecrets(), cfg.RelayRealm, cfg.RelayCredTTL).WithMaxSession(cfg.RelayMaxSession)
		relayIssuer.SetSTUNURLs(cfg.RelaySTUNURLs)
		relayIssuer.SetTenantCapInCredentials(cfg.RelayCredTenantCap)
		var embedded *relaynode.Node
		if cfg.RelayPublicIP != "" {
			relayServer, rerr := relay.NewServer(relay.ServerConfig{
				PublicIP:             cfg.RelayPublicIP,
				BindAddr:             cfg.RelayBindAddr,
				BindPort:             cfg.RelayUDPPort,
				RelayMinPort:         cfg.RelayMinPort,
				RelayMaxPort:         cfg.RelayMaxPort,
				MaxAllocations:       cfg.RelayMaxAllocations,
				PlayerAllocPerMinute: cfg.RelayPlayerAllocPerMinute,
				PlayerAllocBurst:     cfg.RelayPlayerAllocBurst,
				AllowPrivatePeers:    cfg.RelayAllowPrivatePeers,
				Logger:               logger,
				Issuer:               relayIssuer,

				MaxAllocationsPerPlayer: cfg.RelayMaxAllocationsPerPlayer,
				MaxAllocationsPerTenant: cfg.RelayMaxAllocationsPerTenant,
				AllocationMaxBPS:        cfg.RelayAllocationMaxBPS,
				MaxPermissions:          cfg.RelayMaxPermissions,
			})
			if rerr != nil {
				return fmt.Errorf("relay: %w", rerr)
			}
			defer func() { _ = relayServer.Close() }()
			registerRelayServerMetrics(registry, relayServer)
			logger.Info("relay server listening", "addr", cfg.RelayBindAddr, "port", cfg.RelayUDPPort, "public_ip", cfg.RelayPublicIP)
			embedded = embeddedRelayNode(cfg.RelayEmbeddedURLs, cfg.RelayPublicIP, cfg.RelayUDPPort)
		}
		relaySelector = relaynode.NewSelector(relayNodes.Eligible, embedded)
	}

	// The server browser is part of the dedicated-servers feature: with the
	// kill switch off the list stays nil and its /v1/fleets/* routes unmount.
	// Game servers report every 5s, so 15s allows two lost heartbeats.
	var serverList *serverlist.Store
	if cfg.FeatureFleetEnabled {
		serverList = serverlist.New(db.NewPool(pool), 15*time.Second, cfg.ServerListMaxPerTenant)
	}

	// Background jobs (River). Expired game-session/invite cleanup runs as a
	// leader-elected periodic job, so it fires once across the fleet rather
	// than once per instance. River failures are non-fatal — jobs are
	// best-effort and the server must boot without them (forgot-password
	// delivery then falls back to in-process goroutines).
	resetDeps := jobs.PasswordResetDeps{
		Pool:     appPool,
		Mailer:   m,
		MailFrom: cfg.MailFrom,
		BaseURL:  cfg.ControlPanelBaseURL,
	}
	// River stops only through its graceful Stop in stopRiver, so its context
	// never cancels.
	relayMonitor := relaynode.NewMonitor(relayNodes, relaynode.NewProber(cfg.RelayProbeToken, relaynode.DefaultProbeTimeout), logger).
		WithDrainNotifier(relayDrainBroadcaster{hub: hub, logger: logger})
	riverClient, stopRiver := startRiverJobs(context.WithoutCancel(ctx), pool, appPool, fleetMgr, fleetConnectionJobs(cfg, fleetMgr, authorizer), cfg, m, cfg.MailFrom, resetDeps, cfg.PlayerDeleteGracePeriod, relayMonitor, logger)
	if stopRiver != nil {
		defer stopRiver()
	}
	if riverClient == nil {
		// Relay credentials list only probed nodes, so the probe must run
		// even without River. Each API server then probes on its own.
		logger.Warn("river unavailable: probing relay nodes in-process")
		go relayMonitor.Run(appCtx, relaynode.ProbeInterval)
	}
	// enqueuePasswordReset inserts the durable delivery job; nil when River
	// is unavailable so the HTTP layer can fall back.
	var enqueuePasswordReset func(ctx context.Context, surface, email string) error
	if riverClient != nil {
		enqueuePasswordReset = func(ctx context.Context, surface, email string) error {
			_, err := riverClient.Insert(ctx, jobs.PasswordResetEmailArgs{Surface: surface, Email: email},
				jobs.PasswordResetInsertOpts(cfg.PasswordResetMailInterval))
			return err
		}
	}

	mmQueue := matchmaker.NewPGQueue(appPool).WithFailureRecorder(metrics).
		WithMaxUnclaimedFleetAllocations(cfg.MatchmakerMaxUnclaimedFleetAllocs).
		WithMaxFleetAllocationsPerHour(cfg.MatchmakerMaxFleetAllocsPerPlayerHour).
		WithPartyEvents(hub)
	workerDone := make(chan struct{})
	workerCtx, cancelWorker := context.WithCancel(appCtx)
	defer cancelWorker()
	// The matchmaker worker always runs: match-only tickets need no fleet.
	// Without a fleet backend the allocator stays nil and fleet buckets
	// stay in the queue.
	var mmAlloc matchmaker.Allocator
	if fleetMgr != nil {
		mmAlloc = fleetMgr
	} else {
		logger.Warn("matchmaker fleet allocation disabled: no fleet backend configured")
	}
	gameSessions := gamesession.NewService(appPool).
		WithMaxPropsBytes(cfg.GameSessionMaxPropsBytes).
		WithMaxQoSBytes(cfg.GameSessionMaxQoSBytes).
		WithMaxOpenPerHost(cfg.GameSessionMaxOpenPerHost)
	worker := matchmaker.NewWorker(mmQueue, mmAlloc, hub, matchmaker.WorkerConfig{
		RelaxAfter:            cfg.MatchmakerRelaxAfter,
		RegionRelaxAfter:      cfg.MatchmakerRegionRelaxAfter,
		Interval:              cfg.MatchmakerInterval,
		ClaimTTL:              cfg.MatchmakerClaimTTL,
		AllocateTimeout:       cfg.MatchmakerAllocateTimeout,
		MaxAttempts:           cfg.MatchmakerMaxAttempts,
		FleetRetryAfter:       cfg.MatchmakerFleetRetryAfter,
		WorkerCount:           cfg.MatchmakerWorkerCount,
		SweepInterval:         cfg.MatchmakerSweepInterval,
		MatchCounter:          matchCounter{metrics},
		ShortCommitCounter:    shortCommitCounter{metrics},
		CapacityReturnCounter: capacityReturnCounter{metrics},
		Sessions:              gamesession.NewMatchAdapter(gameSessions),
		QueryRejectCounter:    queryRejectCounter{metrics},
		TimeToMatch:           timeToMatchObserver{metrics},
		QueueGauge:            queueGauge{metrics},
		Logger:                logger,
	})
	go func() {
		defer close(workerDone)
		worker.Run(workerCtx)
	}()

	// Lifecycle contract: draining refuses new realtime upgrades and a drain
	// waits on open sockets plus in-flight HTTP requests.
	apiWork := httpapi.NewAPIWork()
	realtimeDrain := apiWork.Realtime
	lc := lifecycle.New(lifecycle.Config{
		Role:      "api",
		Commit:    buildCommit(),
		Token:     cfg.LifecycleToken,
		ReadToken: cfg.LifecycleReadToken,
		Work:      apiWork,
		Details:   apiWork.Details,
	})
	if err := lc.Register(registry); err != nil {
		return fmt.Errorf("lifecycle metrics: %w", err)
	}

	rateLimitOverrides := ratelimit.NewCachedOverrideStore(
		ratelimit.NewDBOverrideStore(appPool), cfg.RateLimitOverrideCacheTTL)

	keyCache := tenant.NewKeyCache(tenant.NewSQLLookup(pool), cfg.APIKeyCacheTTL, tenant.APIKeyCacheMaxEntries)
	epochCache := httpapi.NewSessionEpochCache(appPool, cfg.SessionEpochCacheTTL, registry)
	cacheListener := cacheinvalidation.New(appPool, keyCache, rateLimitOverrides, epochCache, registry)
	go cacheListener.Run(appCtx)

	router := httpapi.NewRouter(httpapi.Deps{
		Version:                  "v1",
		Commit:                   buildCommit(),
		Release:                  release,
		RequestTimeout:           cfg.HTTPRequestTimeout,
		Pool:                     appPool,
		ReadPool:                 readPool,
		Lookup:                   keyCache.Lookup,
		APIKeyCache:              keyCache,
		Limiter:                  ratelimit.NewCacheLimiter(store),
		RateLimitOverrides:       rateLimitOverrides,
		TenantWritesMaxParallel:  min(cfg.TenantWritesMaxParallel, cfg.DBMaxConns/2),
		StorageMaxValueBytes:     cfg.StorageMaxValueBytes,
		StorageValueCeilingBytes: cfg.StorageValueCeilingBytes,
		DeleteGracePeriod:        cfg.PlayerDeleteGracePeriod,
		StorageLimits:            storagelimit.NewCachedStore(storagelimit.NewStore(appPool), cfg.StorageLimitCacheTTL),
		ProxyTrust:               ratelimit.NewProxyTrust(cfg.TrustedProxyHeader, cfg.TrustedProxyCIDRs),
		Signer:                   signer,
		SessionEpochValidator:    epochCache,
		Mailer:                   m,
		MailFrom:                 cfg.MailFrom,
		EnqueuePasswordReset:     enqueuePasswordReset,
		Turnstile:                turnstile.New(cfg.TurnstileSiteKey, cfg.TurnstileSecretKey, urlHostname(cfg.ControlPanelBaseURL)),
		TwoFactor:                tfCipher,
		CredentialCipher:         credCipher,
		EmailVerifySigningKey:    emailVerifySigningKey,
		ControlPanelCSRFKey:      controlPanelCSRFKey,
		Cache:                    store,
		Registry:                 registry,
		Metrics:                  metrics,
		RBAC:                     authorizer,
		Fleet:                    fleetMgr,
		Hub:                      hub,
		RealtimeMaxPerTenant:     cfg.RealtimeMaxPerTenant,
		RealtimeMaxPerPlayer:     cfg.RealtimeMaxPerPlayer,
		PresenceOfflineAfter:     cfg.PresenceOfflineAfter,
		TenantConnectionCap:      tenantCap,
		Matchmaker:               mmQueue,
		MatchmakerTicketTTL:      cfg.MatchmakerTicketTTL,
		PartyEnqueueEnabled:      cfg.PartyEnqueueEnabled,
		PlayerSignupDisabled:     cfg.PlayerSignupDisabled,
		CodeMailIPMaxPerHour:     cfg.AuthCodeMailIPMaxPerHour,
		AnonymousIPLimits: ratelimit.Limits{
			RatePerSecond: float64(cfg.AuthAnonymousIPPerMinute) / 60,
			Burst:         float64(cfg.AuthAnonymousIPBurst),
		},
		PartyCodeLimits: party.CodeLimits{
			IPFailures:     cfg.PartyCodeIPMaxFailures,
			PlayerFailures: cfg.PartyCodePlayerMaxFailures,
			Cooldown:       cfg.PartyCodeCooldown,
		},
		GameSessions: gameSessions,
		ServerList:   serverList,
		RelayIssuer:  relayIssuer,
		RelayNodes:   relaySelector,
		RelayRegion:  cfg.AppRegion,
		RelayMeter:   relaymeter.New(appPool, m, cfg.MailFrom),
		ControlPanel: controlpanel.Config{
			Mount:                      cfg.ControlPanelEnabled,
			CookieSecure:               cfg.ControlPanelCookieSecure,
			BaseURL:                    cfg.ControlPanelBaseURL,
			MailFrom:                   cfg.MailFrom,
			TrustedProxyHeader:         cfg.TrustedProxyHeader,
			TrustedProxyCIDRs:          cfg.TrustedProxyCIDRs,
			FleetEnabled:               cfg.FeatureFleetEnabled,
			FleetProjectPlugins:        cfg.FleetProjectPlugins,
			RelayEnabled:               cfg.FeatureP2PRelayEnabled,
			StorageMaxValueBytes:       cfg.StorageMaxValueBytes,
			StorageValueCeilingBytes:   cfg.StorageValueCeilingBytes,
			DeleteGracePeriod:          cfg.PlayerDeleteGracePeriod,
			BillingPortalURL:           cfg.BillingPortalURL,
			BillingUpgradeURL:          cfg.BillingUpgradeURL,
			EnforceNewTenantQuotas:     cfg.QuotasEnforceNewTenants,
			ManagementAPIEnabled:       cfg.FeatureManagementAPIEnabled,
			ManagementMaxExpiryDays:    cfg.ManagementTokenMaxExpiryDays,
			ManagementMaxProjectTokens: cfg.ManagementMaxProjectTokens,
			CORSMaxProjectOrigins:      cfg.CORSMaxProjectOrigins,
			CORSOriginCacheTTL:         cfg.CORSOriginCacheTTL,
			SSOProviders: ssoProviders(cfg.ControlPanelBaseURL, "/v1/control-panel/sso",
				cfg.ControlPanelSSOGoogleClientID, cfg.ControlPanelSSOGoogleClientSecret),
			// Redacted read-only snapshot for the server settings page.
			// Secrets are reduced to booleans here so raw values never
			// cross into the control panel package.
			ServerSettings: controlpanel.ServerSettingsSnapshot{
				Env:                               cfg.Env,
				LogLevel:                          cfg.LogLevel,
				HTTPAddr:                          cfg.HTTPAddr,
				PlayersEnabled:                    cfg.PlayersEnabled,
				FeatureFleetEnabled:               cfg.FeatureFleetEnabled,
				FeatureP2PRelayEnabled:            cfg.FeatureP2PRelayEnabled,
				FeatureManagementAPIEnabled:       cfg.FeatureManagementAPIEnabled,
				ManagementTokenMaxExpiryDays:      cfg.ManagementTokenMaxExpiryDays,
				ManagementTokenRatePerSecond:      cfg.ManagementTokenRatePerSecond,
				ManagementTokenRateBurst:          cfg.ManagementTokenRateBurst,
				ManagementTokenCacheTTL:           cfg.ManagementTokenCacheTTL,
				ManagementTokenCacheMaxEntries:    cfg.ManagementTokenCacheMaxEntries,
				ManagementMaxProjectTokens:        cfg.ManagementMaxProjectTokens,
				ManagementMaxProjectAPIKeys:       cfg.ManagementMaxProjectAPIKeys,
				CORSAllowedOrigins:                cfg.CORSAllowedOrigins,
				CORSMaxProjectOrigins:             cfg.CORSMaxProjectOrigins,
				LeaderboardMaxPerProject:          cfg.LeaderboardMaxPerProject,
				FleetBackend:                      cfg.FleetBackend,
				FleetAllocationMaxCapacity:        cfg.FleetAllocationMaxCapacity,
				FleetMaxLiveAllocationsPerProject: cfg.FleetMaxLiveAllocationsPerProject,
				AgonesProjectIsolation:            cfg.AgonesProjectIsolation,
				FleetRegion:                       cfg.FleetRegion,
			},
		},
		Players: players.Config{
			Mount:             cfg.PlayersEnabled,
			CookieSecure:      cfg.ControlPanelCookieSecure,
			BaseURL:           cfg.ControlPanelBaseURL,
			DeleteGracePeriod: cfg.PlayerDeleteGracePeriod,
			SignupDisabled:    cfg.PlayerSignupDisabled,
			SSOProviders: ssoProviders(cfg.ControlPanelBaseURL, "/v1/players/account/sso",
				cfg.PlayerSSOGoogleClientID, cfg.PlayerSSOGoogleClientSecret),
		},
		ControlPanelBootstrap:           controlPanelBootstrap,
		ControlPanelPluginInfo:          pluginInfo,
		FleetOperatorRelease:            operatorRelease(cfg, appPool, fleetMgr),
		CORSAllowedOrigins:              cfg.CORSAllowedOrigins,
		MetricsAuthToken:                cfg.MetricsAuthToken,
		EntitlementAPIToken:             entitlementToken,
		PlatformAdminToken:              cfg.PlatformAdminToken,
		RelayNodeAdmin:                  relayNodes,
		RelayMoveChecker:                relayNodes,
		ManagementAPIEnabled:            cfg.FeatureManagementAPIEnabled,
		ManagementTokenRatePerSecond:    float64(cfg.ManagementTokenRatePerSecond),
		ManagementTokenBurst:            float64(cfg.ManagementTokenRateBurst),
		ManagementTokenCacheTTL:         cfg.ManagementTokenCacheTTL,
		ManagementTokenCacheMaxEntries:  cfg.ManagementTokenCacheMaxEntries,
		ManagementAuthFailuresPerMinute: float64(cfg.ManagementAuthFailuresPerMinute),
		ManagementAuthFailureBurst:      float64(cfg.ManagementAuthFailureBurst),
		ManagementMaxProjectAPIKeys:     int64(cfg.ManagementMaxProjectAPIKeys),
		CORSMaxProjectOrigins:           cfg.CORSMaxProjectOrigins,
		CORSOriginCacheTTL:              cfg.CORSOriginCacheTTL,
		LeaderboardTopCacheTTL:          cfg.LeaderboardTopCacheTTL,
		BillingHandoffKey:               billingHandoffKey,
		Lifecycle:                       lc,
		RealtimeDrain:                   realtimeDrain,
	})

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           apiWork.Inflight.Middleware(router),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1048576,
	}

	ln, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("http listen %s: %w", cfg.HTTPAddr, err)
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("starting ggscale-server", "addr", cfg.HTTPAddr, "env", cfg.Env, "commit", buildCommit())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	lc.MarkReady()

	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received")
	case err := <-errCh:
		return err
	}
	// Restore default signal handling: a second SIGTERM or SIGINT kills the
	// process at once and skips the rest of shutdown.
	stop()

	// Stop taking River jobs while the drain runs, so this server runs no
	// new jobs once it leaves the pool.
	riverStopped := make(chan struct{})
	go func() {
		defer close(riverStopped)
		if stopRiver != nil {
			stopRiver()
		}
	}()
	drainRealtime(lc, apiWork, cfg.DrainTimeout)
	<-riverStopped

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	cancelWorker()
	cancelApp()
	select {
	case <-workerDone:
	case <-time.After(30 * time.Second):
		slog.Warn("matchmaker worker did not drain in 30s; forcing shutdown")
	}
	return shutdownErr
}

// drainRealtime is the API server's SIGTERM drain: refuse new realtime
// upgrades, wait for open sockets and in-flight requests to finish or the
// drain timeout to elapse, then close the remaining sockets with 1001 Going
// Away so clients reconnect elsewhere before http.Server.Shutdown runs.
func drainRealtime(lc *lifecycle.Controller, work httpapi.APIWork, timeout time.Duration) {
	slog.Info("draining", "drain_timeout", timeout.String(), "active_work", work.ActiveWork())
	if remaining := lc.Shutdown(timeout); remaining > 0 {
		slog.Warn("drain timeout elapsed; closing remaining realtime sockets",
			"remaining_work", remaining, "realtime_connections", work.Realtime.Count())
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	work.Realtime.CloseAll(closeCtx)
}

// matchCounter adapts *observability.Metrics to matchmaker.Counter so the
// matchmaker package needn't import the metrics layer.
type matchCounter struct{ m *observability.Metrics }

func (c matchCounter) Inc() { c.m.MatchmakerMatch() }

type shortCommitCounter struct{ m *observability.Metrics }

func (c shortCommitCounter) Inc() { c.m.MatchmakerShortCommit() }

type capacityReturnCounter struct{ m *observability.Metrics }

func (c capacityReturnCounter) Inc() { c.m.MatchmakerCapacityReturn() }

type queryRejectCounter struct{ m *observability.Metrics }

func (c queryRejectCounter) Inc() { c.m.MatchmakerQueryReject() }

// timeToMatchObserver adapts *observability.Metrics to matchmaker.Observer for
// the queued→matched latency histogram.
type timeToMatchObserver struct{ m *observability.Metrics }

func (o timeToMatchObserver) Observe(v float64) { o.m.MatchmakerTimeToMatch(v) }

// queueGauge adapts *observability.Metrics to matchmaker.QueueGaugeSink,
// translating the sampled buckets into gauge series.
type queueGauge struct{ m *observability.Metrics }

func (g queueGauge) SetQueueStats(stats []matchmaker.BucketStat) {
	samples := make([]observability.MatchmakerBucketSample, len(stats))
	for i, s := range stats {
		samples[i] = observability.MatchmakerBucketSample{
			Mode:             s.Mode,
			Region:           s.Region,
			Depth:            float64(s.Depth),
			OldestAgeSeconds: s.OldestAgeSeconds,
		}
	}
	g.m.SetMatchmakerQueueStats(samples)
}

// riverPeriodicJobs maps the schedule in jobs.PeriodicRegistrations onto
// River's periodic-job type.
// matchReleaser returns nil, and not an interface that holds a nil manager,
// when fleets are off. The cleanup job then keeps the server rows.
func matchReleaser(m *fleet.Manager) jobs.MatchmakerAllocationReleaser {
	if m == nil {
		return nil
	}
	return m
}

func riverPeriodicJobs() []*river.PeriodicJob {
	regs := jobs.PeriodicRegistrations()
	periodic := make([]*river.PeriodicJob, 0, len(regs))
	for _, r := range regs {
		args, opts := r.Args, r.InsertOpts()
		periodic = append(periodic, river.NewPeriodicJob(
			river.PeriodicInterval(r.Interval),
			func() (river.JobArgs, *river.InsertOpts) { return args, opts },
			&river.PeriodicJobOpts{RunOnStart: true},
		))
	}
	return periodic
}

// startRiverJobs boots the River client and its periodic maintenance jobs,
// then returns the client (for on-demand inserts) and a stop function; both
// nil if River couldn't start. River runs under the app DB role via the
// pool's SET ROLE; its tables are granted in migration 0055. Failures are
// logged and swallowed so a River problem never blocks boot.
func startRiverJobs(ctx context.Context, pool *pgxpool.Pool, appPool *db.Pool, fleetMgr *fleet.Manager, fleetConns jobs.FleetConnectionOptions, cfg *config.Config, m mailer.Mailer, mailFrom string, resetDeps jobs.PasswordResetDeps, deleteGrace time.Duration, relayProber jobs.RelayNodeProber, logger *slog.Logger) (*river.Client[pgx.Tx], func()) {
	workers := river.NewWorkers()
	river.AddWorker(workers, jobs.NewGameSessionGCWorker(appPool))
	river.AddWorker(workers, jobs.NewTrustedDeviceGCWorker(appPool))
	river.AddWorker(workers, jobs.NewRealtimeTicketGCWorker(appPool))
	river.AddWorker(workers, jobs.NewConnectionGrantGCWorker(appPool))
	river.AddWorker(workers, jobs.NewMatchmakerGCWorker(appPool, matchReleaser(fleetMgr), cfg.FleetAllocationRetention))
	river.AddWorker(workers, jobs.NewFleetCleanupWorker(appPool, fleetMgr, cfg.MatchmakerUnclaimedServerTTL, fleetConns))
	river.AddWorker(workers, jobs.NewStorageWarnWorker(appPool, m, mailFrom))
	river.AddWorker(workers, jobs.NewPasswordResetEmailWorker(resetDeps))
	river.AddWorker(workers, jobs.NewPasswordResetGCWorker(appPool))
	river.AddWorker(workers, jobs.NewSignInGCWorker(appPool))
	river.AddWorker(workers, jobs.NewTenantSignupExpiryWorker(appPool))
	river.AddWorker(workers, jobs.NewLeaderboardPeriodResetWorker(appPool))
	river.AddWorker(workers, jobs.NewPlayerDeletePurgeWorker(appPool, deleteGrace))
	river.AddWorker(workers, jobs.NewRelayNodeProbeWorker(relayProber))

	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Logger:  logger,
		Workers: workers,
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 2},
			// The relay probe gets its own worker so slow jobs on the
			// default queue cannot delay it past the eligibility window.
			jobs.RelayNodeProbeQueue: {MaxWorkers: 1},
			jobs.FleetCleanupQueue:   {MaxWorkers: 1},
		},
		PeriodicJobs: riverPeriodicJobs(),
		// Below stopRiver's 10 s limit: River cancels jobs still running
		// after 8 s and sets them to retry at once. Without it, a job cut
		// off at exit stays "running" until the 1 h rescuer.
		SoftStopTimeout: 8 * time.Second,
		// A job of a server that stopped without a clean exit stays "running"
		// and keeps the next run of its kind out until River rescues it. The
		// default is 1 h; no job here runs longer than River's limit of 1 min.
		RescueStuckJobsAfter: 5 * time.Minute,
	})
	if err != nil {
		logger.Error("river: client init failed; background jobs disabled", "error", err)
		return nil, nil
	}
	if err := client.Start(ctx); err != nil {
		logger.Error("river: start failed; background jobs disabled", "error", err)
		return nil, nil
	}
	logger.Info("river started", "periodic_job", jobs.GameSessionGCKind)
	return client, func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Stop(stopCtx); err != nil {
			logger.Warn("river: graceful stop failed", "error", err)
		}
	}
}

// raiseFleetConnectionsFloor raises the release floor when the fleet
// connections are on (the same switch as the control panel), before this
// server can write a fleet on a project connection. While they are off, an
// earlier release still starts, so a rollback stays possible.
func raiseFleetConnectionsFloor(cfg *config.Config, raise func(version uint) error) error {
	if !cfg.FeatureFleetEnabled || len(cfg.FleetProjectPlugins) == 0 {
		return nil
	}
	return raise(migraterunner.FleetConnectionsFloor)
}

func migrationURL(cfg *config.Config) string {
	if cfg.DBMigrateURL != "" {
		return cfg.DBMigrateURL
	}
	return cfg.DatabaseURL
}

// newDBPool builds a pgxpool with the shared app settings: the given size, the
// common lifetime/idle trims, the query tracer, and the ggscale_app role hook.
// Used for both the primary and the optional read pool.
func newDBPool(ctx context.Context, url string, maxConns, minConns int, cfg *config.Config, tracer *observability.PgxTracer) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	poolCfg.ConnConfig.Tracer = tracer
	poolCfg.MaxConns = int32(maxConns) //nolint:gosec // operator config, validated >= 4 by config.Validate
	poolCfg.MinConns = int32(minConns) //nolint:gosec // operator config, validated >= 0
	poolCfg.MaxConnLifetime = cfg.DBMaxConnLifetime
	poolCfg.MaxConnIdleTime = cfg.DBMaxConnIdleTime
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, "SET ROLE ggscale_app"); err != nil {
			return fmt.Errorf("set app db role: %w", err)
		}
		return nil
	}
	return pgxpool.NewWithConfig(ctx, poolCfg)
}

// buildFleet wires the configured fleet backend. Returns (nil, nil, nil) when
// the operator hasn't configured one yet — the server still boots and the
// matchmaker (M6) will surface a "not implemented" error to callers. Real
// startup failures (invalid backend name, cluster unreachable, plugin binary
// missing, …) return a non-nil error and abort startup.
//
// Each backend is a plugin, so the io.Closer is non-nil; the caller defers
// Close() so the subprocess is reaped on shutdown.
func buildFleet(cfg *config.Config, pool *db.Pool, cipher *secretseal.Cipher, grants fleetGrants, logger *slog.Logger) (*fleet.Manager, io.Closer, error) {
	if !cfg.FeatureFleetEnabled {
		logger.Warn("fleet disabled: FEATURE_FLEET_ENABLED=false; fleet tickets stay queued")
		return nil, nil, nil
	}
	if cfg.FleetBackend == "" && len(cfg.FleetProjectPlugins) == 0 {
		logger.Warn("fleet disabled: FLEET_BACKEND unset; fleet tickets stay queued until a backend and a fleet are configured")
		return nil, nil, nil
	}
	if grants == nil {
		return nil, nil, errors.New("fleet: no grant reader: every grant check of a start would be refused")
	}

	backends, err := fleetbuild.NewBackends(fleetbuild.Config{
		Backend:                cfg.FleetBackend,
		Region:                 cfg.FleetRegion,
		PluginDir:              cfg.FleetPluginDir,
		AgonesNS:               cfg.AgonesNamespace,
		AgonesKubecfg:          cfg.AgonesKubeconfig,
		AgonesProjectIsolation: cfg.AgonesProjectIsolation,
		K3sAPIURL:              cfg.K3sAPIURL,
		K3sSAToken:             cfg.K3sSAToken,
		K3sCACertB64:           cfg.K3sCACertB64,
		ProjectPlugins:         cfg.FleetProjectPlugins,
		AllowedCIDRs:           fleetAllowedCIDRs(cfg),
		AllowedPorts:           cfg.FleetConnectionAllowedPortList(),
		ClientCacheSize:        cfg.FleetPluginClientCacheSize,
		ClientIdleTTL:          cfg.FleetPluginClientIdleTTL,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("fleet: %w", err)
	}

	store, fleets, opts := fleetParts(cfg, pool, cipher, grants)
	if len(backends.Project) > 0 {
		conns, err := fleet.NewConnectionStore(pool, cipher)
		if err != nil {
			return nil, nil, errors.Join(fmt.Errorf("fleet: %w", err), backends.Close())
		}
		opts.ProjectBackends = backends.Project
		opts.Connections = conns
		opts.ConnectionAdmin = fleet.NewConnectionAdmin(conns, fleet.ConnectionAdminOptions{
			Plugins:        backends.Project,
			Grants:         grants,
			MaxPerProject:  cfg.FleetMaxConnectionsPerProject,
			TestTimeout:    cfg.FleetConnectionTestTimeout,
			TestsPerMinute: cfg.FleetConnectionTestsPerMinute,
			Policy:         fleetConnectionPolicy(cfg),
		})
	}
	return fleet.NewManager(store, fleets, backends.Default, opts), backends, nil
}

// fleetConnectionPolicy is the address rule of the project connections.
func fleetConnectionPolicy(cfg *config.Config) netguard.Policy {
	return netguard.Policy{Allowed: cfg.FleetConnectionAllowedPrefixes(), Ports: cfg.FleetConnectionAllowedPortList()}
}

// fleetGrants reads the feature grants of the fleet: cached for the first
// read of a start, and in the transaction for the reads under a lock.
type fleetGrants interface {
	fleet.GrantReader
	fleet.TxGrantReader
}

// fleetParts builds the stores and the manager options of the fleet. Each
// part that reads a grant gets grants: the backend grant of each start, the
// connection grant read again under the project lock, and the grants of a
// fleet write.
func fleetParts(cfg *config.Config, pool *db.Pool, cipher *secretseal.Cipher, grants fleetGrants) (*fleet.PostgresStore, *fleet.PostgresFleetStore, fleet.ManagerOptions) {
	store := fleet.NewPostgresStore(pool)
	store.Grants = grants
	opts := fleet.ManagerOptions{
		Grants:                     grants,
		Retries:                    3,
		MaxCapacity:                cfg.FleetAllocationMaxCapacity,
		MaxLiveAllocations:         cfg.FleetMaxLiveAllocationsPerProject,
		ConnectionCallTimeout:      cfg.FleetConnectionCallTimeout,
		MaxConnectionCallsInFlight: cfg.FleetConnectionMaxCallsInFlight,
		StartTimeout:               cfg.FleetStartTimeout,
	}
	fleets := fleet.NewPostgresFleetStore(pool, cipher)
	fleets.AgonesProjectIsolation = cfg.AgonesProjectIsolation
	fleets.Grants = grants
	return store, fleets, opts
}

// fleetConnectionJobs are the settings of the connection work of the fleet
// cleanup job.
func fleetConnectionJobs(cfg *config.Config, fleetMgr *fleet.Manager, grants fleetGrants) jobs.FleetConnectionOptions {
	o := jobs.FleetConnectionOptions{
		Grants:        grants,
		Budget:        cfg.FleetConnectionJobBudget,
		StopsPerRun:   cfg.FleetConnectionStopsPerRun,
		ProbesPerRun:  cfg.FleetConnectionProbesPerRun,
		Workers:       cfg.FleetConnectionJobConcurrency,
		CallTimeout:   cfg.FleetConnectionJobCallTimeout,
		ProbeAge:      cfg.FleetConnectionProbeAge,
		FailureMemory: cfg.FleetConnectionFailureMemory,
	}
	if fleetMgr != nil {
		o.Connections = fleetMgr.ConnectionAdmin()
	}
	return o
}

// operatorRelease is the release of a server that no backend of this server
// can stop, for the platform admin page, or nil with no fleet manager.
func operatorRelease(cfg *config.Config, pool *db.Pool, fleetMgr *fleet.Manager) *fleet.OperatorRelease {
	if fleetMgr == nil {
		return nil
	}
	return fleet.NewOperatorRelease(pool, fleetMgr, operatorReleaseOptions(cfg))
}

// operatorReleaseOptions are the limits of the operator release:
// FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS and FLEET_RELEASE_CANDIDATES_MAX.
func operatorReleaseOptions(cfg *config.Config) fleet.OperatorReleaseOptions {
	return fleet.OperatorReleaseOptions{
		ReleaseAfterFailedStops: cfg.FleetConnectionReleaseAfterFailedStops,
		CandidatesMax:           cfg.FleetReleaseCandidatesMax,
	}
}

// fleetAllowedCIDRs is the address allow-list that the host sends in each
// connection: the parsed, masked prefixes of FLEET_CONNECTION_ALLOWED_CIDRS.
func fleetAllowedCIDRs(cfg *config.Config) []string {
	var out []string
	for _, p := range cfg.FleetConnectionAllowedPrefixes() {
		out = append(out, p.String())
	}
	return out
}

// pluginState is the part of a plugin supervisor that the admin plugin page
// shows.
type pluginState interface {
	Pid() int
	RestartCount() int
	TotalRestartCount() int
	Manifest() *fleetplugin.Manifest
	ProtocolVersion() int
}

// supervisorSnapshot is the page state of a plugin. The protocol version is
// the version that the handshake chose, not the one in the manifest file.
func supervisorSnapshot(sup pluginState) *controlpanel.PluginSnapshot {
	snap := &controlpanel.PluginSnapshot{
		Pid:               sup.Pid(),
		RestartCount:      sup.RestartCount(),
		TotalRestartCount: sup.TotalRestartCount(),
		ProtocolVersion:   sup.ProtocolVersion(),
	}
	if mf := sup.Manifest(); mf != nil {
		snap.Name = mf.Name
		snap.Version = mf.Version
	}
	return snap
}

// pluginInfoFromCloser returns a snapshot closure for the control panel's
// admin/plugins page when the platform default backend is a plugin
// supervisor. Returns nil when no platform default runs, in which case the
// page renders "no fleet backend configured".
func pluginInfoFromCloser(ctx context.Context, mgr *fleet.Manager, closer io.Closer) func() *controlpanel.PluginSnapshot {
	backends, ok := closer.(*fleetbuild.Backends)
	if !ok {
		return nil
	}
	sup, ok := backends.Default.(*fleetplugin.Supervisor)
	if !ok {
		return nil
	}
	return func() *controlpanel.PluginSnapshot {
		snap := supervisorSnapshot(sup)
		if mgr != nil && mgr.DefaultBackend() != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err := mgr.DefaultBackend().HealthCheck(probeCtx, nil); err != nil {
				snap.HealthErr = err.Error()
			}
		}
		return snap
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	base := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})
	return slog.New(middleware.NewContextHandler(base))
}

// ssoProviders builds the sign-in providers of one surface. A provider with
// no client ID is off. The callback URL is fixed: it is the URL registered
// on the provider app.
func ssoProviders(baseURL, ssoPath, googleClientID, googleClientSecret string) map[string]sso.Provider {
	providers := map[string]sso.Provider{}
	callback := func(name string) string {
		return strings.TrimRight(baseURL, "/") + ssoPath + "/" + name + "/callback"
	}
	if googleClientID != "" {
		providers["google"] = sso.Google(googleClientID, googleClientSecret, callback("google"))
	}
	return providers
}

// urlHostname returns the host of an absolute URL, or "" when it has none.
// Config validation already rejects a bad CONTROL_PANEL_BASE_URL when it is needed.
func urlHostname(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// openServerSecrets builds the root key from SERVER_ENC_KEY and opens the
// server_secrets store. With no key (outside production only) the store
// stays plain and the start writes nothing to it.
func openServerSecrets(ctx context.Context, pool *db.Pool, cfg *config.Config) (*secretseal.Store, error) {
	root, err := secretseal.RootKeyring(cfg.ServerEncKey, cfg.ServerEncKeyPrevious)
	if err != nil {
		return nil, err
	}
	secrets, err := secretseal.OpenStore(ctx, pool, root)
	if err != nil {
		return nil, err
	}
	if secrets.Sealed() {
		slog.Info("server secrets: sealed under SERVER_ENC_KEY")
	} else {
		slog.Warn("server secrets: SERVER_ENC_KEY is not set; server_secrets rows stay plain in the database")
	}
	return secrets, nil
}
