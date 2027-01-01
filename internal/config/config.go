// Package config loads runtime configuration from environment variables.
// All declared vars must also appear in .env.example; the drift test in
// config_test.go enforces this contract.
//
// The Config struct is the single declaration point: each field carries an
// `env:"NAME"` tag (plus `envDefault:"..."` where a default applies) parsed by
// github.com/caarlos0/env. The `envFile:"true"` tag opts a secret field into
// the <NAME>_FILE convention handled in load.go. Cross-field invariants live in
// validate.go.
package config

import "time"

// Config holds runtime configuration loaded from the environment.
type Config struct {
	HTTPAddr string `env:"HTTP_ADDR" envDefault:":8080"`
	// AllowInsecureDevBind lets a non-production server listen on a
	// non-loopback address, as a container dev stack must.
	AllowInsecureDevBind bool `env:"ALLOW_INSECURE_DEV_BIND" envDefault:"false"`
	// AppRegion separates regional realtime connection-cap grants. All app
	// instances in one load-balancer pool use the same value; different regions
	// must use different values.
	AppRegion string `env:"APP_REGION" envDefault:"local"`

	// HTTPRequestTimeout bounds how long a non-streaming request may run before
	// the middleware cancels its context and returns 503 + Retry-After. It must
	// stay below the server WriteTimeout so a saturated pool fails fast instead
	// of queuing acquires until the connection is force-closed. WebSocket and
	// other hijacked paths are exempt (they manage their own deadlines).
	HTTPRequestTimeout time.Duration `env:"HTTP_REQUEST_TIMEOUT" envDefault:"15s"`

	// MetricsAuthToken, when set, gates the /metrics endpoint behind a bearer
	// token (Authorization: Bearer <token>); empty leaves /metrics open.
	// Supports the _FILE convention. config.Validate requires it in production
	// unless MetricsAuthDisabled is set.
	MetricsAuthToken string `env:"METRICS_AUTH_TOKEN" envFile:"true"`
	// MetricsAuthDisabled explicitly serves /metrics unauthenticated in
	// production; without it, an empty MetricsAuthToken refuses to boot.
	MetricsAuthDisabled bool `env:"METRICS_AUTH_DISABLED" envDefault:"false"`

	// LifecycleToken and DrainTimeout are the process lifecycle settings
	// shared with RelayConfig; see internal/lifecycle.
	LifecycleToken     string        `env:"LIFECYCLE_TOKEN" envFile:"true"`
	LifecycleReadToken string        `env:"LIFECYCLE_READ_TOKEN" envFile:"true"`
	DrainTimeout       time.Duration `env:"DRAIN_TIMEOUT" envDefault:"30s"`

	// FeatureFleetEnabled is the startup kill switch for dedicated game-server
	// fleets. Defaults false: no fleet manager is built and every fleet entry
	// point refuses regardless of FleetBackend. Must be true for FleetBackend
	// to take effect.
	FeatureFleetEnabled bool `env:"FEATURE_FLEET_ENABLED" envDefault:"false"`
	// FeatureP2PRelayEnabled is the startup kill switch for the TURN/P2P relay.
	// Defaults false: no relay issuer or UDP listener is built and relay entry
	// points refuse regardless of RelaySharedSecret.
	FeatureP2PRelayEnabled bool `env:"FEATURE_P2P_RELAY_ENABLED" envDefault:"false"`
	// FeatureManagementAPIEnabled mounts POST /mcp and the dashboard
	// management token page. Defaults false.
	FeatureManagementAPIEnabled bool `env:"FEATURE_MANAGEMENT_API_ENABLED" envDefault:"false"`
	// ManagementTokenMaxExpiryDays is the longest lifetime a person can give
	// a management token. Default 365.
	ManagementTokenMaxExpiryDays int `env:"MANAGEMENT_TOKEN_MAX_EXPIRY_DAYS" envDefault:"365"`
	// ManagementTokenRatePerSecond / ManagementTokenRateBurst set the
	// per-token request bucket. Process-local, so with N app hosts the
	// effective limit can be N times the value. Defaults 5 / 20.
	ManagementTokenRatePerSecond int `env:"MANAGEMENT_TOKEN_RATE_PER_SECOND" envDefault:"5"`
	ManagementTokenRateBurst     int `env:"MANAGEMENT_TOKEN_RATE_BURST" envDefault:"20"`
	// ManagementTokenCacheTTL is how long each app instance keeps a
	// successful token check. A revoked token, or a disabled tenant or
	// creator, takes effect at once on the instance that served the write
	// and within this time on the others. 0 turns the cache off. Default 2s.
	ManagementTokenCacheTTL time.Duration `env:"MANAGEMENT_TOKEN_CACHE_TTL" envDefault:"2s"`
	// ManagementTokenCacheMaxEntries is the most token checks each app
	// instance keeps. When the cache is full, the entry that ends first is
	// removed. Default 10000.
	ManagementTokenCacheMaxEntries int `env:"MANAGEMENT_TOKEN_CACHE_MAX_ENTRIES" envDefault:"10000"`
	// ManagementAuthFailuresPerMinute / ManagementAuthFailureBurst set the
	// per-IP bucket that only failed token authentications use; valid tokens
	// never use it. Defaults 10 / 10.
	ManagementAuthFailuresPerMinute int `env:"MANAGEMENT_AUTH_FAILURES_PER_MINUTE" envDefault:"10"`
	ManagementAuthFailureBurst      int `env:"MANAGEMENT_AUTH_FAILURE_BURST" envDefault:"10"`
	// ManagementMaxProjectTokens caps active (not revoked, not expired)
	// management tokens for each project. Default 20.
	ManagementMaxProjectTokens int `env:"MANAGEMENT_MAX_PROJECT_TOKENS" envDefault:"20"`
	// ManagementMaxProjectAPIKeys refuses the create_api_key and
	// create_secret_api_key tools when the project already has this many
	// active keys (all keys, not only agent-made ones). The dashboard is not
	// limited by it. Default 20.
	ManagementMaxProjectAPIKeys int `env:"MANAGEMENT_MAX_PROJECT_API_KEYS" envDefault:"20"`
	// LeaderboardMaxPerProject caps live leaderboards in each Game Project,
	// for the dashboard and the management API. It applies also when the
	// tenant does not enforce quotas. A platform admin can override it for a
	// tenant (quota axis "leaderboards"). Default 1000.
	LeaderboardMaxPerProject int `env:"LEADERBOARD_MAX_PER_PROJECT" envDefault:"1000"`

	// Cache times. Each app instance has its own caches and PostgreSQL is
	// the source of truth. Committed API-key, override, and epoch writes
	// invalidate every host through LISTEN/NOTIFY. TTLs remain the fallback
	// when that stream is unavailable. SQL run by hand against the database
	// does not notify, so other hosts keep stale entries until API_KEY_CACHE_TTL,
	// RATE_LIMIT_OVERRIDE_CACHE_TTL, or SESSION_EPOCH_CACHE_TTL ends.
	// SessionEpochCacheTTL also accepts 0.
	//
	// APIKeyCacheTTL is how long an API key lookup is kept. It bounds how
	// long a revoked key, a disabled tenant, or a changed scope, tier or
	// connection limit stays in use on the other instances. Default 30s.
	APIKeyCacheTTL time.Duration `env:"API_KEY_CACHE_TTL" envDefault:"30s"`
	// FeatureGrantCacheTTL is how long a feature grant decision is kept.
	// Default 5s.
	FeatureGrantCacheTTL time.Duration `env:"FEATURE_GRANT_CACHE_TTL" envDefault:"5s"`
	// RBACPolicyReloadInterval is how often each instance reloads the role
	// policy. It bounds how long a role change (for example a removed team
	// member) takes to reach the other instances. Default 10s.
	RBACPolicyReloadInterval time.Duration `env:"RBAC_POLICY_RELOAD_INTERVAL" envDefault:"10s"`
	// RateLimitOverrideCacheTTL is how long a rate limit override is kept while
	// cache invalidation is healthy. A listener outage flushes entries and falls
	// back to 5s. Default 60s.
	RateLimitOverrideCacheTTL time.Duration `env:"RATE_LIMIT_OVERRIDE_CACHE_TTL" envDefault:"60s"`
	// SessionEpochCacheTTL is how long player-authenticated HTTP and WebSocket
	// handshakes reuse a session-epoch check. 0 disables caching. Entries are
	// bypassed whenever cross-host invalidation is unavailable. Default 30s.
	SessionEpochCacheTTL time.Duration `env:"SESSION_EPOCH_CACHE_TTL" envDefault:"30s"`
	// StorageLimitCacheTTL is how long a storage value size limit is kept.
	// Default 5s.
	StorageLimitCacheTTL time.Duration `env:"STORAGE_LIMIT_CACHE_TTL" envDefault:"5s"`
	// LeaderboardTopCacheTTL is how long the default top-10 reply of a
	// leaderboard is kept. A score submit drops it on the instance that
	// served the submit. Default 10s.
	LeaderboardTopCacheTTL time.Duration `env:"LEADERBOARD_TOP_CACHE_TTL" envDefault:"10s"`
	// CORSOriginCacheTTL is how long each instance keeps the browser origins
	// of all Game Projects. A saved origin list takes this long to apply.
	// Default 30s.
	CORSOriginCacheTTL time.Duration `env:"CORS_ORIGIN_CACHE_TTL" envDefault:"30s"`

	// FleetBackend selects the fleet plugin: plugin:<name>, for example
	// plugin:agones. Empty by default so fleets stay off until an operator
	// opts in; only consulted when FeatureFleetEnabled is true.
	FleetBackend string `env:"FLEET_BACKEND"`
	// FleetRegion is the region label persisted on every allocation and used
	// by Agones GameServerSelector / region-aware backends. Default "local".
	FleetRegion string `env:"FLEET_REGION" envDefault:"local"`
	// FleetPluginDir is the directory scanned for ggscale-fleet-* plugin
	// binaries. Default "/etc/ggscale/plugins". Only consulted when
	// FleetBackend starts with "plugin:".
	FleetPluginDir string `env:"FLEET_PLUGIN_DIR" envDefault:"/etc/ggscale/plugins"`
	// FleetAllocationMaxCapacity is the largest capacity that one manual
	// allocation (dashboard or management token) may ask for.
	FleetAllocationMaxCapacity int `env:"FLEET_ALLOCATION_MAX_CAPACITY" envDefault:"100"`
	// FleetMaxLiveAllocationsPerProject is the largest number of live
	// allocations a project may have when a new one starts, by hand or for a
	// match. A match above it waits in the queue.
	FleetMaxLiveAllocationsPerProject int `env:"FLEET_MAX_LIVE_ALLOCATIONS_PER_PROJECT" envDefault:"100"`
	// ServerListMaxPerTenant is the largest number of live game servers that
	// one tenant can have in the server list. One more gets 429.
	ServerListMaxPerTenant int `env:"SERVER_LIST_MAX_PER_TENANT" envDefault:"1000"`
	// FleetAllocationRetention is how long the row of an ended game server
	// stays. 0 keeps it.
	FleetAllocationRetention time.Duration `env:"FLEET_ALLOCATION_RETENTION" envDefault:"720h"`
	// FleetStartTimeout limits the backend calls of one game server start,
	// its tries included. At most 30m, and with two minutes for the cleanup
	// after a start it must stay below FLEET_STALE_START_AGE.
	FleetStartTimeout time.Duration `env:"FLEET_START_TIMEOUT" envDefault:"5m"`
	// FleetStaleStartAge is the age of a pending row after which no live host
	// still runs its start, so a stop may release the row. The cleanup job
	// adds five minutes for clock difference between a host and the
	// database. At most 2h.
	FleetStaleStartAge time.Duration `env:"FLEET_STALE_START_AGE" envDefault:"10m"`

	// Fleet backend connections of each project. A project with the
	// fleet_connections grant can use its own backend connection of one of
	// these plugins instead of the platform default (FLEET_BACKEND). Empty
	// (the default) turns the feature off. Needs FEATURE_FLEET_ENABLED and
	// SERVER_ENC_KEY: the credentials are sealed under the data key.
	FleetProjectPlugins []string `env:"FLEET_PROJECT_PLUGINS"`
	// GRPCBinaryLogFilter is read only to refuse it: grpc-go writes each
	// message of a gRPC channel to a file when it is set, so with project
	// plugins it would write the credentials of each connection to disk.
	GRPCBinaryLogFilter string `env:"GRPC_BINARY_LOG_FILTER"`
	// FleetConnectionAllowedCIDRs are private networks that a project
	// connection may reach. A connection reaches only public addresses
	// without it; link-local and cloud metadata addresses are refused
	// always. The list holds for every tenant with the grant, so it can open
	// the network of the platform to them.
	FleetConnectionAllowedCIDRs []string `env:"FLEET_CONNECTION_ALLOWED_CIDRS"`
	// FleetConnectionAllowedPorts are the ports that a connection address
	// may name, checked at save time and at each connect, so a connection
	// test cannot probe other ports.
	FleetConnectionAllowedPorts []string `env:"FLEET_CONNECTION_ALLOWED_PORTS" envDefault:"443,6443"`
	// FleetMaxConnectionsPerProject is the largest number of live
	// connections of one project.
	FleetMaxConnectionsPerProject int `env:"FLEET_MAX_CONNECTIONS_PER_PROJECT" envDefault:"5"`
	// FleetConnectionMaxCallsInFlight is the largest number of plugin calls
	// on one connection at the same time, on each host. A start above it
	// fails at once, as for a full fleet.
	FleetConnectionMaxCallsInFlight int `env:"FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT" envDefault:"2"`
	// FleetConnectionCallTimeout limits one plugin call on a connection.
	FleetConnectionCallTimeout time.Duration `env:"FLEET_CONNECTION_CALL_TIMEOUT" envDefault:"30s"`
	// FleetConnectionTestTimeout limits one test of a connection.
	FleetConnectionTestTimeout time.Duration `env:"FLEET_CONNECTION_TEST_TIMEOUT" envDefault:"15s"`
	// FleetConnectionForgetTimeout limits the call that tells a plugin to
	// drop its client of a connection after a change or a delete.
	FleetConnectionForgetTimeout time.Duration `env:"FLEET_CONNECTION_FORGET_TIMEOUT" envDefault:"5s"`
	// FleetConnectionTestsPerMinute is the number of connection tests that
	// one project may run each minute, on each host.
	FleetConnectionTestsPerMinute int `env:"FLEET_CONNECTION_TESTS_PER_MINUTE" envDefault:"6"`
	// FleetConnectionJobCallTimeout limits each plugin call of the fleet
	// cleanup job on a connection: a stop, a state or list call, and a health
	// probe. The work of the job on one row (at most three plugin calls and
	// the wait for a call slot) gets three of it. At most one third of
	// FLEET_CONNECTION_JOB_BUDGET.
	FleetConnectionJobCallTimeout time.Duration `env:"FLEET_CONNECTION_JOB_CALL_TIMEOUT" envDefault:"5s"`
	// FleetConnectionJobConcurrency is the number of connections that the
	// fleet cleanup job works on at the same time; one tenant gets at most
	// half of them while another tenant waits.
	FleetConnectionJobConcurrency int `env:"FLEET_CONNECTION_JOB_CONCURRENCY" envDefault:"8"`
	// FleetConnectionResultWriteTimeout limits each write of a result of the
	// fleet cleanup job after a plugin call (a failed stop, the health, the
	// turn of the connection), which also runs when the part of the run has
	// just ended. At most 5s.
	FleetConnectionResultWriteTimeout time.Duration `env:"FLEET_CONNECTION_RESULT_WRITE_TIMEOUT" envDefault:"2s"`
	// FleetConnectionFailureMemory is how long a connection whose job call
	// failed comes after the connections that did not fail, in each run on
	// every host. At most 24h.
	FleetConnectionFailureMemory time.Duration `env:"FLEET_CONNECTION_FAILURE_MEMORY" envDefault:"1h"`
	// FleetConnectionProbesPerRun is the largest number of health probes in
	// one run of the fleet cleanup job.
	FleetConnectionProbesPerRun int `env:"FLEET_CONNECTION_PROBES_PER_RUN" envDefault:"20"`
	// FleetConnectionStopsPerRun is the largest number of job calls of all
	// connections together in one run of the fleet cleanup job, once for the
	// stops after a grant removal and once for the reconcile. One call is the
	// work on one row, or one list of the servers of a connection.
	FleetConnectionStopsPerRun int `env:"FLEET_CONNECTION_STOPS_PER_RUN" envDefault:"20"`
	// FleetConnectionJobBudget is the time for all connection work in one run
	// of the fleet cleanup job. At most 45s: the job stops after one minute.
	FleetConnectionJobBudget time.Duration `env:"FLEET_CONNECTION_JOB_BUDGET" envDefault:"30s"`
	// FleetConnectionProbeAge is the age of the stored health of a connection
	// after which the fleet cleanup job probes it again. At most 24h.
	FleetConnectionProbeAge time.Duration `env:"FLEET_CONNECTION_PROBE_AGE" envDefault:"5m"`
	// FleetConnectionReleaseAfterFailedStops is the number of failed job
	// stops of a row after which a platform admin may release it, when one
	// more stop at the release fails too. At most 1000.
	FleetConnectionReleaseAfterFailedStops int `env:"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS" envDefault:"10"`
	// FleetReleaseCandidatesMax is the largest number of rows in the platform
	// admin view of the operator release. At most 10000.
	FleetReleaseCandidatesMax int `env:"FLEET_RELEASE_CANDIDATES_MAX" envDefault:"1000"`
	// FleetPluginClientCacheSize is the largest number of connection clients
	// that a plugin keeps. The server passes it to the plugin as
	// GGSCALE_PLUGIN_CLIENT_CACHE_SIZE.
	FleetPluginClientCacheSize int `env:"FLEET_PLUGIN_CLIENT_CACHE_SIZE" envDefault:"256"`
	// FleetPluginClientIdleTTL is how long a plugin keeps a connection client
	// that no call used. The server passes it to the plugin as
	// GGSCALE_PLUGIN_CLIENT_IDLE_TTL.
	FleetPluginClientIdleTTL time.Duration `env:"FLEET_PLUGIN_CLIENT_IDLE_TTL" envDefault:"10m"`
	// FleetPluginManifestTimeout is the time limit of the field list call
	// after a plugin starts. At most 1m.
	FleetPluginManifestTimeout time.Duration `env:"FLEET_PLUGIN_MANIFEST_TIMEOUT" envDefault:"10s"`

	// Agones plugin host-wide tunables. The server passes them, and the K3S_*
	// values below, to the plugin (FLEET_BACKEND=plugin:agones) in its
	// environment. Per-template values (fleet name, selector labels) live on
	// the fleet template, not in env vars.
	AgonesNamespace  string `env:"AGONES_NAMESPACE" envDefault:"default"`
	AgonesKubeconfig string `env:"AGONES_KUBECONFIG"`
	// AgonesProjectIsolation pins every Agones allocation to
	// AGONES_NAMESPACE and to GameServers labeled
	// ggscale.dev/project=<project id>. On by default: without it one Game
	// Project can allocate and delete another project's GameServers. A
	// cluster that only one Game Project uses may turn it off to skip the
	// labels.
	AgonesProjectIsolation bool `env:"AGONES_PROJECT_ISOLATION" envDefault:"true"`
	// AgonesProjectIsolationSet is true when the environment gives
	// AGONES_PROJECT_ISOLATION a value. An Agones backend needs it: the
	// default changed from off to on, and on stops fleets with no label.
	AgonesProjectIsolationSet bool

	// k3s API auth via ServiceAccount + bearer token, for deployments where
	// ggscale-server runs outside the cluster (e.g. as a Dokku app on a
	// separate host) and can't use in-cluster config or ship a kubeconfig
	// file. When all three are set, they take precedence over
	// AgonesKubeconfig. K3sCACertB64 is base64-encoded PEM.
	K3sAPIURL    string `env:"K3S_API_URL"`
	K3sSAToken   string `env:"K3S_SA_TOKEN" envFile:"true"`
	K3sCACertB64 string `env:"K3S_CA_CERT_B64" envFile:"true"`

	// RealtimeMaxPerTenant overrides the per-tenant /v1/ws connection cap with
	// a fixed hard limit (no burst). 0 (default) uses the tenant's tier-class
	// envelope from ConnectionCapForClass; set a value only to pin a single
	// fixed cap for all tenants (self-host escape hatch).
	RealtimeMaxPerTenant int64 `env:"REALTIME_MAX_PER_TENANT" envDefault:"0"`
	// RealtimeMaxPerPlayer caps concurrent /v1/ws connections from a
	// single player so one misbehaving player can't drain the per-tenant
	// budget. 0 disables. Default 4.
	RealtimeMaxPerPlayer int64 `env:"REALTIME_MAX_PER_PLAYER" envDefault:"4"`
	// PresenceOfflineAfter is how long after the last live connection of a
	// player closed its friends see it as offline. A shorter time shows a
	// player as offline during a normal reconnect.
	PresenceOfflineAfter time.Duration `env:"PRESENCE_OFFLINE_AFTER" envDefault:"90s"`
	// RealtimeCapTimeout limits one database call of the per-tenant connection
	// cap. A call needs about five round trips to the primary database. After
	// an error, only a few emergency connections of the tenant are admitted.
	RealtimeCapTimeout time.Duration `env:"REALTIME_CAP_TIMEOUT" envDefault:"2s"`

	// MatchmakerRelaxAfter is how long the oldest member of a below-max
	// group waits before the group commits at a smaller (still valid)
	// size. Default 30s.
	MatchmakerRelaxAfter time.Duration `env:"MATCHMAKER_RELAX_AFTER" envDefault:"30s"`
	// MatchmakerRegionRelaxAfter is how long a bucket's oldest
	// widen-eligible ticket waits before cross-region grouping unlocks.
	// 0 disables widening. Default 60s.
	MatchmakerRegionRelaxAfter time.Duration `env:"MATCHMAKER_REGION_RELAX_AFTER" envDefault:"60s"`
	// MatchmakerInterval is the fallback scan cadence for the worker.
	// The hot path is Postgres LISTEN/NOTIFY, which wakes the worker in
	// milliseconds; this ticker only catches tickets queued during a
	// listener reconnect gap. Default 5s.
	MatchmakerInterval time.Duration `env:"MATCHMAKER_INTERVAL" envDefault:"5s"`
	// MatchmakerClaimTTL bounds how long a worker holds a claim before the
	// sweeper reclaims it. Should be larger than the slowest expected
	// Allocate latency. Default 60s.
	MatchmakerClaimTTL time.Duration `env:"MATCHMAKER_CLAIM_TTL" envDefault:"60s"`
	// MatchmakerAllocateTimeout ends a game server start that hangs. It must
	// be below MATCHMAKER_CLAIM_TTL. 0 (default) means three quarters of it.
	MatchmakerAllocateTimeout time.Duration `env:"MATCHMAKER_ALLOCATE_TIMEOUT" envDefault:"0s"`
	// MatchmakerFleetRetryAfter is how long each server waits after a game
	// server start failed, or the fleet was full, before it tries that fleet
	// again. 0 is no wait.
	MatchmakerFleetRetryAfter time.Duration `env:"MATCHMAKER_FLEET_RETRY_AFTER" envDefault:"10s"`
	// MatchmakerUnclaimedServerTTL is how long a match server runs when no
	// player of the match asks for its address. 0 keeps it for the life of the
	// match (24 hours).
	MatchmakerUnclaimedServerTTL time.Duration `env:"MATCHMAKER_UNCLAIMED_SERVER_TTL" envDefault:"5m"`
	// MatchmakerMaxAttempts is how many allocate-failed releases a ticket
	// survives before flipping to 'failed'. Default 3.
	MatchmakerMaxAttempts int `env:"MATCHMAKER_MAX_ATTEMPTS" envDefault:"3"`
	// MatchmakerMaxUnclaimedFleetAllocs caps the concurrent unclaimed fleet
	// allocations one player may hold, bounding the enqueue -> matched ->
	// abandon hoarding loop. 0 disables the cap. Default 3.
	MatchmakerMaxUnclaimedFleetAllocs int `env:"MATCHMAKER_MAX_UNCLAIMED_FLEET_ALLOCS" envDefault:"3"`
	// MatchmakerMaxFleetAllocsPerPlayerHour caps the dedicated servers one
	// player may start through the matchmaker in a rolling hour, claimed or
	// not. 0 disables the cap. Default 20.
	MatchmakerMaxFleetAllocsPerPlayerHour int `env:"MATCHMAKER_MAX_FLEET_ALLOCS_PER_PLAYER_HOUR" envDefault:"20"`
	// MatchmakerWorkerCount is the size of each of the two bucket-processing
	// pools: one for queues that start a game server, one for the others.
	// Default 4. Higher lets more slow server starts run at the same time. One
	// tenant uses at most all but one worker of a pool.
	MatchmakerWorkerCount int `env:"MATCHMAKER_WORKER_COUNT" envDefault:"4"`
	// MatchmakerSweepInterval is how often the cleanup goroutine releases
	// claims whose lease has expired. Default 60s.
	MatchmakerSweepInterval time.Duration `env:"MATCHMAKER_SWEEP_INTERVAL" envDefault:"60s"`
	// PartyEnqueueEnabled lets party leaders queue and rematch. Set it to
	// false to stop new party queue entries; other party operations keep
	// working. Default true.
	PartyEnqueueEnabled bool `env:"PARTY_ENQUEUE_ENABLED" envDefault:"true"`
	// PartyCodeIPMaxFailures is how many wrong party codes one source IP
	// may send per project within PartyCodeCooldown. Default 100.
	PartyCodeIPMaxFailures int `env:"PARTY_CODE_IP_MAX_FAILURES" envDefault:"100"`
	// PartyCodePlayerMaxFailures is how many wrong party codes one player
	// may send within PartyCodeCooldown. Default 10.
	PartyCodePlayerMaxFailures int `env:"PARTY_CODE_PLAYER_MAX_FAILURES" envDefault:"10"`
	// PartyCodeCooldown is both the failure window and the block length
	// for party-code redemption. Default 15m.
	PartyCodeCooldown time.Duration `env:"PARTY_CODE_COOLDOWN" envDefault:"15m"`
	// MatchmakerTicketTTL is how long a queued ticket lives before the
	// sweeper fails it. 0 disables expiry. Default 10m.
	MatchmakerTicketTTL time.Duration `env:"MATCHMAKER_TICKET_TTL" envDefault:"10m"`
	// GameSessionMaxPropsBytes is the largest props that a game session can
	// store, in bytes. 0 means no limit. Default 16384.
	GameSessionMaxPropsBytes int `env:"GAME_SESSION_MAX_PROPS_BYTES" envDefault:"16384"`
	// GameSessionMaxQoSBytes is the largest qos that a game session peer can
	// store with a heartbeat, in bytes. 0 means no limit. Default 4096.
	GameSessionMaxQoSBytes int `env:"GAME_SESSION_MAX_QOS_BYTES" envDefault:"4096"`
	// GameSessionMaxOpenPerHost is the largest number of open game sessions
	// that one player can create in a project. Sessions of the matchmaker do
	// not count. 0 is no limit.
	GameSessionMaxOpenPerHost int `env:"GAME_SESSION_MAX_OPEN_PER_HOST" envDefault:"10"`

	// TURN relay tunables. The relay is disabled unless RelayPublicIP and
	// RelaySharedSecret are both set.
	RelayPublicIP     string        `env:"RELAY_PUBLIC_IP"`
	RelayBindAddr     string        `env:"RELAY_BIND_ADDR" envDefault:"0.0.0.0"`
	RelayUDPPort      int           `env:"RELAY_UDP_PORT" envDefault:"3478"`
	RelayRealm        string        `env:"RELAY_REALM" envDefault:"ggscale"`
	RelaySharedSecret string        `env:"RELAY_SHARED_SECRET" envFile:"true"`
	RelayCredTTL      time.Duration `env:"RELAY_CRED_TTL" envDefault:"5m"`
	// RelayMaxSession is how long after its credential expires a session on
	// the embedded relay can still refresh. Must be >= RelayCredTTL.
	RelayMaxSession time.Duration `env:"RELAY_MAX_SESSION" envDefault:"24h"`
	// RelaySharedSecretNext is an additional secret accepted (but not used to
	// sign) during a rotation. Configure it alongside RelaySharedSecret on every
	// issuer and relay node, promote it to RELAY_SHARED_SECRET, then clear it
	// after at least RelayMaxSession, because long sessions refresh with
	// credentials signed by the old secret for that long.
	RelaySharedSecretNext string `env:"RELAY_SHARED_SECRET_NEXT" envFile:"true"`
	// RelayMinPort/RelayMaxPort bound the UDP ports the relay allocates for
	// relayed media, so the firewall can open only that range instead of the
	// whole ephemeral range. Both must be set together; the width caps
	// concurrent relay allocations. 0/0 (default) uses the OS ephemeral range.
	RelayMinPort int `env:"RELAY_MIN_PORT" envDefault:"0"`
	RelayMaxPort int `env:"RELAY_MAX_PORT" envDefault:"0"`
	// RelayMaxAllocations caps concurrently-live relay allocations node-wide so
	// a single credential can't exhaust the port range. 0 = unlimited.
	RelayMaxAllocations int `env:"RELAY_MAX_ALLOCATIONS" envDefault:"4000"`
	// RelayPlayerAllocPerMinute/RelayPlayerAllocBurst throttle authenticated
	// allocations per player so one credential can't monopolise the pool. 0 = off.
	RelayPlayerAllocPerMinute int `env:"RELAY_PLAYER_ALLOC_PER_MIN" envDefault:"6"`
	RelayPlayerAllocBurst     int `env:"RELAY_PLAYER_ALLOC_BURST" envDefault:"20"`
	// Per-player and per-tenant live-allocation caps and the per-allocation
	// bandwidth cap (bits per second, each direction) for the embedded relay.
	// 0 = unlimited. See RelayConfig.
	RelayMaxAllocationsPerPlayer int   `env:"RELAY_MAX_ALLOCATIONS_PER_PLAYER" envDefault:"32"`
	RelayMaxAllocationsPerTenant int   `env:"RELAY_MAX_ALLOCATIONS_PER_TENANT" envDefault:"2000"`
	RelayAllocationMaxBPS        int64 `env:"RELAY_ALLOCATION_MAX_BPS" envDefault:"2000000"`
	// RelayMaxPermissions caps the peer addresses that one allocation of the
	// embedded relay can have a permission for. 0 = unlimited.
	RelayMaxPermissions int `env:"RELAY_MAX_PERMISSIONS_PER_ALLOCATION" envDefault:"256"`
	// RelayCredTenantCap puts the tenant's plan allocation cap into issued
	// credentials. Relays older than this field reject such credentials, so
	// turn it on only after every relay node runs a release that accepts it.
	RelayCredTenantCap bool `env:"RELAY_CRED_TENANT_CAP" envDefault:"false"`
	// RelayAllowPrivatePeers lets the embedded relay proxy to loopback/RFC1918/
	// link-local/ULA peers. Default false (refuse private peers); enable only
	// for a trusted self-host relay bridging private peers.
	RelayAllowPrivatePeers bool `env:"RELAY_ALLOW_PRIVATE_PEERS" envDefault:"false"`
	// RelayProbeToken is sent as "Authorization: Bearer <token>" when the
	// relay node probe reads a registered node's GET /lifecycle. It must
	// match the relay nodes' LIFECYCLE_TOKEN. Empty sends no header.
	RelayProbeToken string `env:"RELAY_PROBE_TOKEN" envFile:"true"`
	// RelayEmbeddedURLs overrides the TURN URIs advertised for the relay
	// embedded through RELAY_PUBLIC_IP, for example when its UDP port is
	// published on another host port or behind a hostname. Empty advertises
	// turn:<RELAY_PUBLIC_IP>:<RELAY_UDP_PORT>?transport=udp.
	RelayEmbeddedURLs []string `env:"RELAY_EMBEDDED_URLS"`
	RelaySTUNURLs     []string `env:"RELAY_STUN_URLS"`

	DatabaseURL string `env:"DATABASE_URL,required" envFile:"true"`
	// DBMigrateURL is an elevated DSN used only to apply schema
	// migrations at startup (DDL, CREATE ROLE, FORCE RLS, CREATE POLICY).
	// It is required in production; outside production, empty falls back to
	// DATABASE_URL for zero-config self-hosting. Setting it lets DATABASE_URL
	// be a least-privilege login role (member of ggscale_app, no superuser/DDL)
	// while migrations run as the owner. Supports the _FILE convention.
	DBMigrateURL string `env:"DB_MIGRATE_URL" envFile:"true"`
	LogLevel     string `env:"LOG_LEVEL" envDefault:"info"`
	// Env selects the security posture. A deployment that does not set it
	// gets the production checks; local and staging stacks set ENV=dev.
	Env           string `env:"ENV" envDefault:"production"`
	JWTSigningKey string `env:"JWT_SIGNING_KEY" envFile:"true"`
	// EmailVerifySigningKey is the independent 32-byte HMAC key shared by
	// player and control-panel verification cookies. It is required in
	// production; elsewhere an empty value is generated into server_secrets.
	EmailVerifySigningKey string `env:"EMAIL_VERIFY_SIGNING_KEY" envFile:"true"`
	// TwoFactorEncKey is an optional 32-byte hex AES key that encrypts TOTP
	// secrets at rest and derives the 2FA pending-cookie HMAC key. When empty
	// the server auto-generates and persists a key (zero-config self-host); set
	// this to pin key material explicitly. Changing or removing it after users
	// have enrolled locks those logins out (fail closed) until the prior key is
	// restored as a decrypt fallback.
	TwoFactorEncKey string `env:"TWO_FACTOR_ENC_KEY" envFile:"true"`
	// CredentialEncKey is an optional 32-byte hex AES key that encrypts stored
	// provider credentials (the Steam Web API key and plugin fleet config
	// values) at rest. When empty
	// the server auto-generates and persists a key (zero-config self-host);
	// set this to keep key material out of database backups. A removed key
	// falls back to treating stored values as opaque, so restore the prior
	// key as a decrypt fallback before rotating.
	CredentialEncKey string `env:"CREDENTIAL_ENC_KEY" envFile:"true"`
	// ServerEncKey is the 32-byte hex root key that seals the server_secrets
	// rows. Required in production. Outside production it is optional; with
	// no key the rows stay plain (zero-config self-host). Keep it apart from
	// database backups: a lost key loses the sealed secrets.
	ServerEncKey string `env:"SERVER_ENC_KEY" envFile:"true"`
	// ServerEncKeyPrevious is the root key before a rotation. It only opens
	// sealed rows and never seals.
	ServerEncKeyPrevious string `env:"SERVER_ENC_KEY_PREVIOUS" envFile:"true"`
	// SecretConversionBatchSize is the number of rows that the startup
	// conversion to the data key reads and writes in one transaction.
	SecretConversionBatchSize int `env:"SECRET_CONVERSION_BATCH_SIZE" envDefault:"500"`
	// SecretConversionSkipUnreadable lets a start continue when rows of the
	// row data do not convert (no key opens them). They stay as they are and
	// unusable, and each start logs them. It never skips a server_secrets
	// row.
	SecretConversionSkipUnreadable bool `env:"SECRET_CONVERSION_SKIP_UNREADABLE" envDefault:"false"`
	// MigrationsDir is the directory ggscale-server reads SQL migrations
	// from on startup. Default `/migrations` matches the Dockerfile COPY.
	// In local dev (compose, go run) override with the repo-relative path.
	MigrationsDir string `env:"MIGRATIONS_DIR" envDefault:"/migrations"`

	// ControlPanelDisabled is the raw CONTROL_PANEL_DISABLED switch;
	// ControlPanelEnabled is its negation, derived in Load.
	ControlPanelDisabled bool `env:"CONTROL_PANEL_DISABLED" envDefault:"false"`
	// ControlPanelEnabled controls whether /v1/control-panel is mounted.
	ControlPanelEnabled bool `env:"-"`
	// ControlPanelBootstrapTokenOutput selects where the first-run token goes:
	// "file" or "log". Empty means "file" when a token file path is set, and
	// "log" when it is not. Use BootstrapTokenOutput to read the result.
	ControlPanelBootstrapTokenOutput string `env:"CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT"`
	// ControlPanelBootstrapTokenFile is the file for the first-run token when
	// the output is "file".
	ControlPanelBootstrapTokenFile string `env:"CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE"`
	// ControlPanelCookieSecure sets the Secure flag on the control panel session cookie.
	ControlPanelCookieSecure bool `env:"CONTROL_PANEL_COOKIE_SECURE" envDefault:"false"`
	// ControlPanelBaseURL is the externally-visible origin prefixed onto magic
	// links emitted in control panel invite emails. Empty means relative paths
	// (fine for local dev; bad for production). Its origin is also a trusted
	// origin for the cross-origin check on the dashboard and player pages.
	ControlPanelBaseURL string `env:"CONTROL_PANEL_BASE_URL"`
	// PlayersEnabled mounts /v1/players for player-facing signup/verify/login.
	PlayersEnabled bool `env:"PLAYERS_ENABLED" envDefault:"true"`
	// PlayerSignupDisabled stops new player accounts from email signup
	// (SDK and player site) and from a first single sign-on. Login,
	// anonymous players, custom tokens and invites keep working.
	PlayerSignupDisabled bool `env:"PLAYER_SIGNUP_DISABLED" envDefault:"false"`
	// PlayerDeleteGracePeriod is how long a requested per-project player
	// deletion stays cancellable before the purge sweep hard-deletes the data.
	// The sweep uses the current value, so shortening it also applies to
	// deletions that are already pending.
	PlayerDeleteGracePeriod time.Duration `env:"PLAYER_DELETE_GRACE_PERIOD" envDefault:"720h"`
	// AuthCodeMailIPMaxPerHour limits, for each source address, the game API
	// requests that can mail a code: signup, email link, password reset
	// request, verify resend and an email change in a profile, for all games
	// together. A request with a secret key does not count. 0 is no limit.
	AuthCodeMailIPMaxPerHour int `env:"AUTH_CODE_MAIL_IP_MAX_PER_HOUR" envDefault:"60"`
	// PasswordResetMailInterval is the time in which one address gets at most
	// one forgot-password mail from the control panel and one from the player
	// site. 0 is no limit. The job queue keeps the count, so a server with no
	// job queue has no limit.
	PasswordResetMailInterval time.Duration `env:"PASSWORD_RESET_MAIL_INTERVAL" envDefault:"15m"`
	// AuthAnonymousIPPerMinute / AuthAnonymousIPBurst limit anonymous sign-in
	// for each tenant and source address, on top of the limit of the other
	// token routes. A request with a secret key does not count. A rate of 0
	// is no limit.
	AuthAnonymousIPPerMinute int `env:"AUTH_ANONYMOUS_IP_PER_MINUTE" envDefault:"120"`
	AuthAnonymousIPBurst     int `env:"AUTH_ANONYMOUS_IP_BURST" envDefault:"50"`

	// Single sign-on. Each surface has its own OAuth app for each provider.
	// An empty client ID turns the provider off for that surface and its
	// button does not render. The redirect URLs to register on the app are
	// {CONTROL_PANEL_BASE_URL}/v1/players/account/sso/google/callback and
	// {CONTROL_PANEL_BASE_URL}/v1/control-panel/sso/google/callback. The
	// secrets support the _FILE convention.
	PlayerSSOGoogleClientID           string `env:"PLAYER_SSO_GOOGLE_CLIENT_ID"`
	PlayerSSOGoogleClientSecret       string `env:"PLAYER_SSO_GOOGLE_CLIENT_SECRET" envFile:"true"`
	ControlPanelSSOGoogleClientID     string `env:"CONTROL_PANEL_SSO_GOOGLE_CLIENT_ID"`
	ControlPanelSSOGoogleClientSecret string `env:"CONTROL_PANEL_SSO_GOOGLE_CLIENT_SECRET" envFile:"true"`

	// Cloudflare Turnstile on the public forms that mail a typed address
	// (player signup and forgot-password, control panel request-access and
	// forgot-password) and on both login forms. Both empty turns the check
	// off. The secret supports the _FILE convention.
	TurnstileSiteKey   string `env:"TURNSTILE_SITE_KEY"`
	TurnstileSecretKey string `env:"TURNSTILE_SECRET_KEY" envFile:"true"`

	// BillingPortalURL, when set, renders an "Upgrade / Manage billing" link on
	// the tenant settings page pointing at an external billing portal (e.g. a
	// Stripe-hosted Checkout / Customer Portal entry). Empty (default) renders
	// nothing — the self-host zero-config posture. Must be an absolute
	// http(s) URL when set.
	BillingPortalURL string `env:"BILLING_PORTAL_URL"`
	// BillingUpgradeURL, when set, renders an "Upgrade" link on the tenant
	// settings page pointing at the billing service's /start page, carrying a
	// short-lived signed handoff token (?t=...) that identifies the tenant.
	// Empty (default) renders nothing. Absolute http(s) URL (https in
	// production).
	BillingUpgradeURL string `env:"BILLING_UPGRADE_URL"`
	// BillingHandoffKey pins the 32-byte hex HMAC key signing upgrade handoff
	// tokens; the billing service must hold the same key to verify them.
	// Empty auto-generates one into server_secrets on first boot. Supports
	// the _FILE convention. Only consulted when BillingUpgradeURL is set.
	BillingHandoffKey string `env:"BILLING_HANDOFF_KEY" envFile:"true"`

	// EntitlementAPIEnabled mounts /internal/entitlements/{tenantID}, the
	// bearer-token API an external billing service uses to apply tier +
	// feature entitlements declaratively. Default false: the surface does not
	// exist on a self-host deployment. Deploys that enable it must
	// bind/firewall it to a private network.
	EntitlementAPIEnabled bool `env:"ENTITLEMENT_API_ENABLED" envDefault:"false"`
	// PlatformAdminToken, when set (>= 32 bytes), mounts the platform-admin
	// API (/v1/admin/*) behind "Authorization: Bearer <token>". Empty leaves
	// those routes unmounted.
	PlatformAdminToken string `env:"PLATFORM_ADMIN_TOKEN" envFile:"true"`

	// EntitlementAPIToken pins the entitlement API bearer token (>= 32 chars).
	// Empty auto-generates one into server_secrets on first boot (zero-config
	// pattern shared with TWO_FACTOR_ENC_KEY). Supports the _FILE convention.
	EntitlementAPIToken string `env:"ENTITLEMENT_API_TOKEN" envFile:"true"`

	// CORSAllowedOrigins is the comma-separated list of origins permitted by
	// the API router. Empty in dev allows "*"; in production an empty list
	// is rejected by Validate.
	CORSAllowedOrigins []string `env:"CORS_ALLOWED_ORIGINS"`
	// CORSMaxProjectOrigins caps the browser origins a Game Project can list
	// in its own allowed-origins setting. Default 20.
	CORSMaxProjectOrigins int `env:"CORS_MAX_PROJECT_ORIGINS" envDefault:"20"`

	// DBMaxConns / DBMinConns size the pgx pool. Defaults: 25 / 2. The
	// LISTEN connection holds one slot for the process lifetime, so
	// effective request concurrency is DBMaxConns - 1 - matchmaker workers.
	DBMaxConns        int           `env:"DB_MAX_CONNS" envDefault:"25"`
	DBMinConns        int           `env:"DB_MIN_CONNS" envDefault:"2"`
	DBMaxConnLifetime time.Duration `env:"DB_MAX_CONN_LIFETIME" envDefault:"1h"`
	// DBMaxConnIdleTime returns idle connections after this long. A traffic
	// spike grows the pool to DBMaxConns; without an idle cap those
	// connections are held until DBMaxConnLifetime (1h). Trimming them frees
	// pool slots on the shared write master within minutes of the spike.
	DBMaxConnIdleTime time.Duration `env:"DB_MAX_CONN_IDLE_TIME" envDefault:"10m"`
	// DBStatementTimeout bounds runaway queries. Set via SET LOCAL in Q().
	DBStatementTimeout time.Duration `env:"DB_STATEMENT_TIMEOUT" envDefault:"30s"`

	// DBReadURL, when set, points at a read replica for staleness-tolerant
	// reads (leaderboard/friends/presence/storage GETs). Empty means the read
	// pool aliases the primary, so every host runs identical code and only the
	// hosts near a replica (e.g. west) set this. Supports the _FILE convention.
	DBReadURL string `env:"DB_READ_URL" envFile:"true"`
	// DBReadMaxConns sizes the read pool. Only consulted when DBReadURL is set.
	DBReadMaxConns int `env:"DB_READ_MAX_CONNS" envDefault:"25"`

	// TenantWritesMaxParallel is how many writes that lock the row of one
	// tenant a server runs at the same time: saves, sign-ups, new projects,
	// accepted invites and changes of the team or the tenant. More of them wait
	// without a database connection. The server uses at most half of
	// DB_MAX_CONNS.
	TenantWritesMaxParallel int `env:"TENANT_WRITES_MAX_PARALLEL" envDefault:"8"`

	// StorageMaxValueBytes is the platform default cap on a single storage
	// object's value. Per-tenant / per-project overrides (storage_limits) may
	// raise or lower it; the effective limit is resolved per write.
	StorageMaxValueBytes int64 `env:"STORAGE_MAX_VALUE_BYTES" envDefault:"1048576"`
	// StorageValueCeilingBytes is the highest value size that a tenant
	// override may allow. A platform default above it raises it.
	StorageValueCeilingBytes int64 `env:"STORAGE_VALUE_CEILING_BYTES" envDefault:"16777216"`

	// QuotasEnforceNewTenants makes tenant provisioning (control-panel create
	// and signup-request acceptance) set enforce_quotas=true on the new tenant.
	// Default false keeps zero-config self-host uncapped; the managed prod
	// deploy sets it so all new tenants are enforced. Existing tenants are
	// unaffected — flip them with a one-time UPDATE (operator runbook).
	QuotasEnforceNewTenants bool `env:"QUOTAS_ENFORCE_NEW_TENANTS" envDefault:"false"`

	// SMTPTLS selects how the mailer establishes TLS: "off", "starttls"
	// (default; hard-fails if the server doesn't advertise it), or
	// "implicit" (TLS from connect, typically port 465).
	SMTPTLS string `env:"SMTP_TLS" envDefault:"starttls"`

	// TrustedProxyHeader names a request header (e.g. "CF-Connecting-IP")
	// to honor when RemoteAddr is in a trusted-proxy network. Empty
	// disables forwarded-IP trust.
	TrustedProxyHeader string `env:"TRUSTED_PROXY_HEADER"`
	// TrustedProxyCIDRs is the allowlist of TCP peer networks permitted to
	// supply TrustedProxyHeader.
	TrustedProxyCIDRs []string `env:"TRUSTED_PROXY_CIDRS"`

	// Mail provider and connection settings.
	// MailProvider selects the registered provider: "smtp" (default) or "noop".
	// External providers register via mailer.Register in their init().
	MailProvider string `env:"MAIL_PROVIDER" envDefault:"smtp"`
	// SMTPAddr is the SMTP server address (host:port). Default "localhost:1025"
	// matches Mailpit in the dev compose stack.
	SMTPAddr string `env:"SMTP_ADDR" envDefault:"localhost:1025"`
	// SMTPUser is the SMTP username. Leave empty for unauthenticated relays
	// (e.g. Mailpit in dev).
	SMTPUser string `env:"SMTP_USER"`
	// SMTPPassword is the SMTP password. Unused when SMTPUser is empty.
	SMTPPassword string `env:"SMTP_PASSWORD"`
	// MailFrom is the From address on outbound mail. Default "noreply@ggscale.dev".
	MailFrom string `env:"MAIL_FROM" envDefault:"noreply@ggscale.dev"`
	// MailSendMaxPerHour caps outgoing mail per API process; 0 is no cap.
	// A send over the cap fails like an SMTP error; each caller keeps its own
	// answer for that (see .env.example).
	MailSendMaxPerHour int `env:"MAIL_SEND_MAX_PER_HOUR" envDefault:"0"`
}
