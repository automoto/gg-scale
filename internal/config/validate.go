package config

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/automoto/gg-scale/internal/relay"
)

// IsProduction reports whether the deployment environment is production, accepting
// both "production" and the "prod" shorthand, case-insensitively.
func (c *Config) IsProduction() bool {
	return strings.EqualFold(c.Env, "production") || strings.EqualFold(c.Env, "prod")
}

// RelaySecrets returns the ordered relay shared secrets: the active signing
// secret first, then any rotation secret. Empty entries are dropped.
func (c *Config) RelaySecrets() []string {
	return nonEmpty(c.RelaySharedSecret, c.RelaySharedSecretNext)
}

func nonEmpty(vals ...string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// Validate runs cross-field checks that no single var-decl can express.
// Called by Load after every individual setter has run. Returning an
// error blocks startup so a misconfigured production deployment fails
// loud at boot rather than silently weakening its own posture.
//
// All checks here are defence-in-depth: any single failure means the
// operator has explicitly opted into an unsafe configuration, and we
// would rather refuse to run than serve traffic from one. Each check is a
// focused method; the first failure wins.
func (c *Config) Validate() error {
	checks := []func() error{
		c.checkSecretLengths,
		func() error { return checkServerEncKeys(c.ServerEncKey, c.ServerEncKeyPrevious) },
		c.checkDistinctEncKeys,
		func() error { return validateLifecycle(c.LifecycleToken, c.LifecycleReadToken, c.DrainTimeout) },
		c.checkFeatureSwitches,
		c.checkRelay,
		c.checkDBPool,
		c.checkMailProvider,
		c.checkAuthLimits,
		c.checkBilling,
		c.checkSSO,
		c.checkTurnstile,
		c.checkBootstrapTokenOutput,
		c.checkProductionPostureHint,
		c.checkDevBind,
		c.checkAgonesAuth,
		c.checkFleetConnections,
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	c.warnLowDBPool()
	c.warnRequestTimeout()
	c.warnSharedProbeToken()
	c.warnAgonesProjectIsolation()
	c.warnTrustedProxy()
	c.warnFleetConnectionCIDRs()
	return nil
}

// warnTrustedProxy says at start when no forwarded header is read. The rate
// limits then key on the TCP peer address, and behind a reverse proxy every
// client has the address of the proxy. A half-set pair only warns, so that
// a deploy that ran before keeps running.
func (c *Config) warnTrustedProxy() {
	header, cidrs := c.TrustedProxyHeader != "", len(c.TrustedProxyCIDRs) > 0
	var msg string
	switch {
	case header && cidrs:
		return
	case header || cidrs:
		msg = "only one of TRUSTED_PROXY_HEADER and TRUSTED_PROXY_CIDRS is set"
	default:
		msg = "TRUSTED_PROXY_HEADER and TRUSTED_PROXY_CIDRS are not set"
	}
	slog.Warn(msg+"; rate limits use the TCP peer address of each request",
		"hint", "behind a reverse proxy or load balancer, set both settings, or all clients share the limits of the proxy address")
}

// serverWriteTimeout mirrors the http.Server WriteTimeout in
// cmd/ggscale-server/main.go. A request deadline at or above it never fires
// before the connection is force-closed, defeating the fast-fail behavior.
const serverWriteTimeout = 30 * time.Second

// warnRequestTimeout logs a non-fatal hint when the request deadline is not
// comfortably below the server WriteTimeout.
func (c *Config) warnRequestTimeout() {
	if c.HTTPRequestTimeout >= serverWriteTimeout {
		slog.Warn("HTTP_REQUEST_TIMEOUT is not below the server WriteTimeout; the deadline may never fire",
			"value", c.HTTPRequestTimeout, "write_timeout", serverWriteTimeout)
	}
}

// checkSecretLengths rejects shared secrets short enough to brute-force.
func (c *Config) checkSecretLengths() error {
	if c.RelaySharedSecret != "" && len(c.RelaySharedSecret) < 32 {
		return fmt.Errorf("RELAY_SHARED_SECRET must be >= 32 bytes when set (got %d)", len(c.RelaySharedSecret))
	}
	if c.RelaySharedSecretNext != "" && len(c.RelaySharedSecretNext) < 32 {
		return fmt.Errorf("RELAY_SHARED_SECRET_NEXT must be >= 32 bytes when set (got %d)", len(c.RelaySharedSecretNext))
	}
	if c.MetricsAuthToken != "" && len(c.MetricsAuthToken) < 32 {
		return fmt.Errorf("METRICS_AUTH_TOKEN must be >= 32 bytes when set (got %d)", len(c.MetricsAuthToken))
	}
	if c.EntitlementAPIToken != "" && len(c.EntitlementAPIToken) < 32 {
		return fmt.Errorf("ENTITLEMENT_API_TOKEN must be >= 32 bytes when set (got %d)", len(c.EntitlementAPIToken))
	}
	if c.PlatformAdminToken != "" && len(c.PlatformAdminToken) < 32 {
		return fmt.Errorf("PLATFORM_ADMIN_TOKEN must be >= 32 bytes when set (got %d)", len(c.PlatformAdminToken))
	}
	if c.RelayProbeToken != "" && len(c.RelayProbeToken) < 32 {
		return fmt.Errorf("RELAY_PROBE_TOKEN must be >= 32 bytes when set (got %d)", len(c.RelayProbeToken))
	}
	return nil
}

// checkFeatureSwitches refuses configs that wire up a feature whose kill
// switch is off, rather than silently leaving the feature dark.
func (c *Config) checkFeatureSwitches() error {
	if !c.FeatureP2PRelayEnabled && (c.RelayPublicIP != "" || c.RelaySharedSecret != "" || c.RelaySharedSecretNext != "") {
		return fmt.Errorf("RELAY_PUBLIC_IP/RELAY_SHARED_SECRET set while FEATURE_P2P_RELAY_ENABLED is false; enable the feature or clear the relay config")
	}
	if c.RelaySharedSecretNext != "" && c.RelaySharedSecret == "" {
		return fmt.Errorf("RELAY_SHARED_SECRET_NEXT set without RELAY_SHARED_SECRET; the active signing secret must be set")
	}
	if c.FleetBackend == "agones" {
		return fmt.Errorf("FLEET_BACKEND=agones is no longer supported: set FLEET_BACKEND=%s and put the plugin binary ggscale-fleet-agones in FLEET_PLUGIN_DIR (%s), or remove FLEET_BACKEND if you do not use fleets. The official server image has the plugin; `make build-agones-plugin` builds it", AgonesFleetBackend, c.FleetPluginDir)
	}
	if !c.FeatureFleetEnabled && c.FleetBackend != "" {
		return fmt.Errorf("FLEET_BACKEND=%q set while FEATURE_FLEET_ENABLED is false; enable the feature or unset FLEET_BACKEND", c.FleetBackend)
	}
	if c.FeatureFleetEnabled && c.FleetBackend == AgonesFleetBackend && !c.AgonesProjectIsolationSet {
		return fmt.Errorf("AGONES_PROJECT_ISOLATION must be set when FLEET_BACKEND=%s: true needs the ggscale.dev/project label on each Fleet, false keeps the old shared behavior (see .env.example)", AgonesFleetBackend)
	}
	if !c.EntitlementAPIEnabled && c.EntitlementAPIToken != "" {
		return fmt.Errorf("ENTITLEMENT_API_TOKEN set while ENTITLEMENT_API_ENABLED is false; enable the API or clear the token")
	}
	return nil
}

// checkRelay validates the relay settings of a node that issues relay
// credentials. The issuer is built only when the feature is on and a shared
// secret is set (cmd/ggscale-server), so the checks are scoped to that case.
// The relay URLs clients dial come from the relay node registry, not config.
func (c *Config) checkRelay() error {
	if len(c.RelayEmbeddedURLs) > 0 && c.RelayPublicIP == "" {
		return fmt.Errorf("RELAY_EMBEDDED_URLS set without RELAY_PUBLIC_IP; it only applies to the relay embedded in this server")
	}
	if !c.FeatureP2PRelayEnabled || c.RelaySharedSecret == "" {
		return nil
	}
	if c.RelayPublicIP != "" {
		if err := validateRelayPublicIP(c.RelayPublicIP); err != nil {
			return err
		}
	}
	for _, raw := range c.RelayEmbeddedURLs {
		if err := relay.ValidateTURNURI(raw); err != nil {
			return fmt.Errorf("RELAY_EMBEDDED_URLS %q: %w", raw, err)
		}
	}
	for _, raw := range c.RelaySTUNURLs {
		if err := validateSTUNURI(raw); err != nil {
			return fmt.Errorf("RELAY_STUN_URLS %q: %w", raw, err)
		}
	}
	return validatePortRange(c.RelayMinPort, c.RelayMaxPort, c.RelayMaxAllocations)
}

// validateSTUNURI accepts the RFC 7064 stun:/stuns: URI forms. Like turn:,
// STUN URIs are opaque (stun:host:port), so the host lands in Opaque rather
// than Host after url.Parse. stuns: (STUN over TLS) mirrors the turns: form
// the TURN path already accepts.
func validateSTUNURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "stun" && u.Scheme != "stuns" {
		return fmt.Errorf("must use the stun: or stuns: scheme")
	}
	if u.Opaque == "" && u.Host == "" {
		return fmt.Errorf("missing host")
	}
	return nil
}

// checkDBPool enforces the pgx pool sizing invariants.
func (c *Config) checkDBPool() error {
	if c.DBMaxConns < 4 {
		return fmt.Errorf("DB_MAX_CONNS must be >= 4 (got %d); the LISTEN connection holds one slot for the process lifetime", c.DBMaxConns)
	}
	if c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf("DB_MIN_CONNS (%d) cannot exceed DB_MAX_CONNS (%d)", c.DBMinConns, c.DBMaxConns)
	}
	if c.DBReadURL != "" && c.DBReadMaxConns < 4 {
		return fmt.Errorf("DB_READ_MAX_CONNS must be >= 4 when DB_READ_URL is set (got %d)", c.DBReadMaxConns)
	}
	return nil
}

// checkMailProvider validates the selected mail provider name.
func (c *Config) checkMailProvider() error {
	if c.MailSendMaxPerHour < 0 {
		return fmt.Errorf("MAIL_SEND_MAX_PER_HOUR %d: must be a non-negative integer", c.MailSendMaxPerHour)
	}
	switch c.MailProvider {
	case "", "smtp", "noop":
		return nil
	default:
		return fmt.Errorf("MAIL_PROVIDER must be one of smtp|noop (got %q)", c.MailProvider)
	}
}

// checkAuthLimits refuses a negative sign-in limit. 0 turns a limit off.
func (c *Config) checkAuthLimits() error {
	for _, n := range []struct {
		name string
		val  int
	}{
		{"AUTH_CODE_MAIL_IP_MAX_PER_HOUR", c.AuthCodeMailIPMaxPerHour},
		{"AUTH_ANONYMOUS_IP_PER_MINUTE", c.AuthAnonymousIPPerMinute},
		{"AUTH_ANONYMOUS_IP_BURST", c.AuthAnonymousIPBurst},
	} {
		if n.val < 0 {
			return fmt.Errorf("%s %d: must be a non-negative integer", n.name, n.val)
		}
	}
	// The job queue rounds the time to whole seconds and deletes a finished job
	// after 24 hours.
	if d := c.PasswordResetMailInterval; d != 0 && (d < time.Second || d > 24*time.Hour) {
		return fmt.Errorf("PASSWORD_RESET_MAIL_INTERVAL %q: must be 0 or from 1s to 24h", d)
	}
	// A bucket with no burst refuses every request.
	if c.AuthAnonymousIPPerMinute > 0 && c.AuthAnonymousIPBurst == 0 {
		return fmt.Errorf("AUTH_ANONYMOUS_IP_BURST must be 1 or more while AUTH_ANONYMOUS_IP_PER_MINUTE is not 0")
	}
	return nil
}

// checkBilling validates the external-billing link-out settings: both URLs
// must be absolute http(s) URLs when set (https in production), and the
// handoff key — a 32-byte hex HMAC key — only makes sense alongside the
// upgrade URL it signs tokens for.
func (c *Config) checkBilling() error {
	if err := c.checkAbsoluteURL("BILLING_PORTAL_URL", c.BillingPortalURL); err != nil {
		return err
	}
	if err := c.checkAbsoluteURL("BILLING_UPGRADE_URL", c.BillingUpgradeURL); err != nil {
		return err
	}
	if c.BillingHandoffKey != "" && c.BillingUpgradeURL == "" {
		return fmt.Errorf("BILLING_HANDOFF_KEY set while BILLING_UPGRADE_URL is empty; set the upgrade URL or clear the key")
	}
	return checkExactHexKey("BILLING_HANDOFF_KEY", c.BillingHandoffKey, 32)
}

func (c *Config) checkAbsoluteURL(name, value string) error {
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("%s %q: %w", name, value, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s %q: must be an absolute http(s) URL", name, value)
	}
	if c.IsProduction() && u.Scheme != "https" {
		return fmt.Errorf("%s %q: must use HTTPS in production", name, value)
	}
	return nil
}

// checkSSO rejects a half-configured provider app. A provider that is on
// also needs the public origin, because the redirect URL registered at the
// provider must be absolute.
func (c *Config) checkTurnstile() error {
	if (c.TurnstileSiteKey == "") != (c.TurnstileSecretKey == "") {
		return fmt.Errorf("TURNSTILE_SITE_KEY and TURNSTILE_SECRET_KEY must be set together")
	}
	if c.TurnstileSiteKey == "" {
		return nil
	}
	// The check compares the solved token's hostname with this URL's host.
	if c.ControlPanelBaseURL == "" {
		return fmt.Errorf("TURNSTILE_SITE_KEY needs CONTROL_PANEL_BASE_URL (its host must match the widget hostname)")
	}
	return c.checkAbsoluteURL("CONTROL_PANEL_BASE_URL", c.ControlPanelBaseURL)
}

func (c *Config) checkSSO() error {
	apps := []struct{ prefix, clientID, secret string }{
		{"PLAYER_SSO_GOOGLE", c.PlayerSSOGoogleClientID, c.PlayerSSOGoogleClientSecret},
		{"CONTROL_PANEL_SSO_GOOGLE", c.ControlPanelSSOGoogleClientID, c.ControlPanelSSOGoogleClientSecret},
	}
	for _, app := range apps {
		if app.clientID == "" && app.secret == "" {
			continue
		}
		if app.clientID == "" || app.secret == "" {
			return fmt.Errorf("%s_CLIENT_ID and %s_CLIENT_SECRET must be set together", app.prefix, app.prefix)
		}
		if c.ControlPanelBaseURL == "" {
			return fmt.Errorf("CONTROL_PANEL_BASE_URL must be set when %s sign-in is on", app.prefix)
		}
		if err := c.checkAbsoluteURL("CONTROL_PANEL_BASE_URL", c.ControlPanelBaseURL); err != nil {
			return err
		}
	}
	return nil
}

// The outputs of the first-run control panel token.
const (
	BootstrapTokenOutputFile = "file"
	BootstrapTokenOutputLog  = "log"
)

// BootstrapTokenOutput returns where the first-run token goes. With no
// CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT, a token file path selects "file" and
// no path selects "log", in all environments. An unknown value, "log" with a
// path and "file" with no path are errors.
func (c *Config) BootstrapTokenOutput() (string, error) {
	hasFile := c.ControlPanelBootstrapTokenFile != ""
	switch c.ControlPanelBootstrapTokenOutput {
	case "":
		if hasFile {
			return BootstrapTokenOutputFile, nil
		}
		return BootstrapTokenOutputLog, nil
	case BootstrapTokenOutputFile:
		if !hasFile {
			return "", fmt.Errorf("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file needs CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE")
		}
		return BootstrapTokenOutputFile, nil
	case BootstrapTokenOutputLog:
		if hasFile {
			return "", fmt.Errorf("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log cannot have CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE: unset the file path, or set the output to file")
		}
		return BootstrapTokenOutputLog, nil
	}
	return "", fmt.Errorf("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT %q: must be file or log", c.ControlPanelBootstrapTokenOutput)
}

func (c *Config) checkBootstrapTokenOutput() error {
	_, err := c.BootstrapTokenOutput()
	return err
}

// checkProductionPostureHint runs checkProductionPosture and, on failure,
// says how to opt into the dev posture: ENV defaults to production, so a
// first local run without ENV fails here.
func (c *Config) checkProductionPostureHint() error {
	if err := c.checkProductionPosture(); err != nil {
		return fmt.Errorf("%w (ENV defaults to production; for local or staging testing set ENV=dev)", err)
	}
	return nil
}

// checkDevBind refuses a non-production server on a non-loopback address:
// the dev posture skips the production hardening. ALLOW_INSECURE_DEV_BIND
// opts in.
func (c *Config) checkDevBind() error {
	if c.IsProduction() || c.AllowInsecureDevBind || c.HTTPAddr == "" {
		return nil
	}
	if isLoopbackAddr(c.HTTPAddr) {
		return nil
	}
	return fmt.Errorf("ENV=%s is an insecure development posture and HTTP_ADDR %q is not a loopback address; "+
		"bind to 127.0.0.1, set ENV=production, or set ALLOW_INSECURE_DEV_BIND=true for a local container stack",
		c.Env, c.HTTPAddr)
}

// isLoopbackAddr reports whether a listen address binds only the loopback
// interface. An empty host (":8080") binds every interface.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkProductionPosture enforces the hardening required when Env is prod.
// It is a no-op outside production.
func (c *Config) checkProductionPosture() error {
	if !c.IsProduction() {
		return nil
	}
	if c.AppRegion == "" || c.AppRegion == "local" {
		return fmt.Errorf("APP_REGION must be set to an explicit deployment region in production")
	}
	migrateURL := strings.TrimSpace(c.DBMigrateURL)
	if migrateURL == "" {
		return fmt.Errorf("DB_MIGRATE_URL must be set in production")
	}
	if migrateURL == strings.TrimSpace(c.DatabaseURL) {
		return fmt.Errorf("DB_MIGRATE_URL must differ from DATABASE_URL in production")
	}
	if len(c.CORSAllowedOrigins) == 0 {
		return fmt.Errorf("CORS_ALLOWED_ORIGINS must be set in production (no wildcard fallback)")
	}
	for _, o := range c.CORSAllowedOrigins {
		if o == "*" {
			return fmt.Errorf("CORS_ALLOWED_ORIGINS must not contain '*' in production")
		}
	}
	if !c.ControlPanelCookieSecure {
		return fmt.Errorf("CONTROL_PANEL_COOKIE_SECURE must be true in production")
	}
	if c.ControlPanelBaseURL == "" {
		return fmt.Errorf("CONTROL_PANEL_BASE_URL must be set in production")
	}
	if !strings.HasPrefix(c.ControlPanelBaseURL, "https://") {
		return fmt.Errorf("CONTROL_PANEL_BASE_URL must use HTTPS in production (got %q)", c.ControlPanelBaseURL)
	}
	if c.JWTSigningKey == "" {
		return fmt.Errorf("JWT_SIGNING_KEY must be set in production")
	}
	if c.EmailVerifySigningKey == "" {
		return fmt.Errorf("EMAIL_VERIFY_SIGNING_KEY must be set in production")
	}
	if c.ServerEncKey == "" {
		return fmt.Errorf("SERVER_ENC_KEY must be set in production (or SERVER_ENC_KEY_FILE): it seals the server secrets")
	}
	if !c.MetricsAuthDisabled && c.MetricsAuthToken == "" {
		return fmt.Errorf("METRICS_AUTH_TOKEN (or _FILE) must be set in production; set METRICS_AUTH_DISABLED=true to explicitly serve /metrics unauthenticated")
	}
	return nil
}

// AgonesFleetBackend is the FLEET_BACKEND value of the Agones plugin. It
// matches fleet.AgonesBackend.
const AgonesFleetBackend = "plugin:agones"

// checkAgonesAuth validates the Agones/k3s credential combination. The three
// k3s vars are all-or-nothing and mutually exclusive with a kubeconfig.
func (c *Config) checkAgonesAuth() error {
	if c.FleetBackend != AgonesFleetBackend {
		return nil
	}
	anyK3s := c.K3sAPIURL != "" || c.K3sSAToken != "" || c.K3sCACertB64 != ""
	allK3s := c.K3sAPIURL != "" && c.K3sSAToken != "" && c.K3sCACertB64 != ""
	switch {
	case anyK3s && !allK3s:
		return fmt.Errorf("K3S_API_URL, K3S_SA_TOKEN, K3S_CA_CERT_B64 must all be set together (or all unset)")
	case allK3s && c.AgonesKubeconfig != "":
		return fmt.Errorf("AGONES_KUBECONFIG and K3S_* env vars are mutually exclusive; unset one")
	case allK3s && urlHasUserInfo(c.K3sAPIURL):
		// The value is not shown: it holds a user and maybe a password.
		return fmt.Errorf("K3S_API_URL must not hold a user or a password: put the token in K3S_SA_TOKEN")
	case c.IsProduction() && allK3s && !strings.HasPrefix(c.K3sAPIURL, "https://"):
		// The value is not shown: a URL can hold a user and a password.
		return fmt.Errorf("K3S_API_URL must use HTTPS in production")
	}
	return nil
}

// warnLowDBPool logs a non-fatal hint when the pool is small for a deployment
// that also runs the matchmaker (which parks the LISTEN socket on one slot).
//
// Note on the server-side connection budget: the matchmaker LISTEN socket is
// acquired from the pool, so it counts within DB_MAX_CONNS. River's notifier
// is not — riverpgxv5 does Acquire() then Hijack(), removing that connection
// from pgxpool tracking, so actual Postgres connections per process are
// DB_MAX_CONNS + 1 when River is running. Size max_connections accordingly.
// warnSharedProbeToken flags a probe token equal to this server's own
// LIFECYCLE_TOKEN. The probe sends its token to every registered
// lifecycle_url, so that value then reaches every relay host and anyone who
// can register a node, and it can drain the API servers.
func (c *Config) warnSharedProbeToken() {
	if c.RelayProbeToken != "" && c.RelayProbeToken == c.LifecycleToken {
		slog.Warn("RELAY_PROBE_TOKEN equals LIFECYCLE_TOKEN; give relay nodes their own LIFECYCLE_TOKEN",
			"hint", "the probe sends RELAY_PROBE_TOKEN to every registered lifecycle_url, so relay hosts and platform admins would hold a token that drains the API servers")
	}
}

// warnAgonesProjectIsolation flags an Agones fleet backend that runs
// without project isolation. One server has one cluster, so a Game Project
// with the plugin backend grant can then allocate (and delete) the
// GameServers of another Game Project.
func (c *Config) warnAgonesProjectIsolation() {
	if c.FeatureFleetEnabled && c.FleetBackend == AgonesFleetBackend && !c.AgonesProjectIsolation {
		slog.Warn("Agones project isolation is off; do not give fleet_plugin_backend to more than one Game Project on one Agones cluster",
			"hint", "set AGONES_PROJECT_ISOLATION=true and label the GameServer template of each Agones Fleet with ggscale.dev/project=<project id>")
	}
}

func (c *Config) warnLowDBPool() {
	if c.DBMaxConns < 8 && c.FleetBackend != "" {
		slog.Warn("DB_MAX_CONNS is low for an enabled matchmaker", "value", c.DBMaxConns,
			"hint", "the LISTEN socket holds one pool slot; River's hijacked notifier adds one more beyond DB_MAX_CONNS")
	}
}

type durationSetting struct {
	name string
	val  time.Duration
}

// cacheTimes returns the cache time settings.
func (c *Config) cacheTimes() []durationSetting {
	return []durationSetting{
		{"API_KEY_CACHE_TTL", c.APIKeyCacheTTL},
		{"FEATURE_GRANT_CACHE_TTL", c.FeatureGrantCacheTTL},
		{"RBAC_POLICY_RELOAD_INTERVAL", c.RBACPolicyReloadInterval},
		{"RATE_LIMIT_OVERRIDE_CACHE_TTL", c.RateLimitOverrideCacheTTL},
		{"STORAGE_LIMIT_CACHE_TTL", c.StorageLimitCacheTTL},
		{"LEADERBOARD_TOP_CACHE_TTL", c.LeaderboardTopCacheTTL},
		{"CORS_ORIGIN_CACHE_TTL", c.CORSOriginCacheTTL},
	}
}

func isCacheTime(envName string) bool {
	return slices.ContainsFunc((&Config{}).cacheTimes(), func(d durationSetting) bool {
		return d.name == envName
	})
}

// cacheTimeError is the startup error for a cache time that is zero, negative
// or not a duration. It has no value: the name tells the operator what to
// fix, a value put in API_KEY_CACHE_TTL by mistake can be a key, and CodeQL
// reports a value read from a field such as APIKey... as a secret in the
// startup log.
func cacheTimeError(envName string) error {
	return fmt.Errorf("%s: must be a positive duration such as 30s", envName)
}

// checkFields runs the single-field range and enum checks that the hand-written
// setter closures used to perform. It is called only from Load, never from
// Validate: Validate is exercised by tests with sparse configs whose
// zero-valued durations and counts would trip the positivity checks below.
func (c *Config) checkFields() error {
	if err := c.checkSecretConversionBatchSize(); err != nil {
		return err
	}
	if err := c.checkFleetConnectionFields(); err != nil {
		return err
	}
	for _, d := range []struct {
		name string
		val  time.Duration
	}{
		{"FLEET_CONNECTION_CALL_TIMEOUT", c.FleetConnectionCallTimeout},
		{"FLEET_CONNECTION_TEST_TIMEOUT", c.FleetConnectionTestTimeout},
		{"FLEET_CONNECTION_JOB_CALL_TIMEOUT", c.FleetConnectionJobCallTimeout},
		{"FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", c.FleetConnectionResultWriteTimeout},
		{"FLEET_CONNECTION_FAILURE_MEMORY", c.FleetConnectionFailureMemory},
		{"FLEET_CONNECTION_FORGET_TIMEOUT", c.FleetConnectionForgetTimeout},
		{"FLEET_CONNECTION_JOB_BUDGET", c.FleetConnectionJobBudget},
		{"FLEET_CONNECTION_PROBE_AGE", c.FleetConnectionProbeAge},
		{"FLEET_START_TIMEOUT", c.FleetStartTimeout},
		{"FLEET_STALE_START_AGE", c.FleetStaleStartAge},
		{"FLEET_PLUGIN_CLIENT_IDLE_TTL", c.FleetPluginClientIdleTTL},
		{"FLEET_PLUGIN_MANIFEST_TIMEOUT", c.FleetPluginManifestTimeout},
		{"MATCHMAKER_INTERVAL", c.MatchmakerInterval},
		{"MATCHMAKER_CLAIM_TTL", c.MatchmakerClaimTTL},
		{"MATCHMAKER_SWEEP_INTERVAL", c.MatchmakerSweepInterval},
		{"RELAY_CRED_TTL", c.RelayCredTTL},
		{"DB_MAX_CONN_LIFETIME", c.DBMaxConnLifetime},
		{"DB_MAX_CONN_IDLE_TIME", c.DBMaxConnIdleTime},
		{"DB_STATEMENT_TIMEOUT", c.DBStatementTimeout},
		{"HTTP_REQUEST_TIMEOUT", c.HTTPRequestTimeout},
		{"PLAYER_DELETE_GRACE_PERIOD", c.PlayerDeleteGracePeriod},
	} {
		if d.val <= 0 {
			return fmt.Errorf("%s %q: must be a positive duration", d.name, d.val)
		}
	}
	if c.MatchmakerAllocateTimeout >= c.MatchmakerClaimTTL {
		return fmt.Errorf("MATCHMAKER_ALLOCATE_TIMEOUT %q: must be below MATCHMAKER_CLAIM_TTL (%s)", c.MatchmakerAllocateTimeout, c.MatchmakerClaimTTL)
	}
	if c.RelayMaxSession < c.RelayCredTTL {
		return fmt.Errorf("RELAY_MAX_SESSION %q: must be >= RELAY_CRED_TTL (%s)", c.RelayMaxSession, c.RelayCredTTL)
	}

	for _, d := range c.cacheTimes() {
		if d.val <= 0 {
			return cacheTimeError(d.name)
		}
	}

	for _, d := range []struct {
		name string
		val  time.Duration
	}{
		{"MATCHMAKER_RELAX_AFTER", c.MatchmakerRelaxAfter},
		{"MATCHMAKER_REGION_RELAX_AFTER", c.MatchmakerRegionRelaxAfter},
		{"MATCHMAKER_TICKET_TTL", c.MatchmakerTicketTTL},
		{"MATCHMAKER_ALLOCATE_TIMEOUT", c.MatchmakerAllocateTimeout},
		{"MATCHMAKER_FLEET_RETRY_AFTER", c.MatchmakerFleetRetryAfter},
		{"MATCHMAKER_UNCLAIMED_SERVER_TTL", c.MatchmakerUnclaimedServerTTL},
		{"FLEET_ALLOCATION_RETENTION", c.FleetAllocationRetention},
		{"MANAGEMENT_TOKEN_CACHE_TTL", c.ManagementTokenCacheTTL},
		{"REALTIME_CAP_TIMEOUT", c.RealtimeCapTimeout},
		{"PRESENCE_OFFLINE_AFTER", c.PresenceOfflineAfter},
	} {
		if d.val < 0 {
			return fmt.Errorf("%s %q: must be a non-negative duration", d.name, d.val)
		}
	}

	for _, n := range []struct {
		name string
		val  int64
	}{
		{"MATCHMAKER_MAX_ATTEMPTS", int64(c.MatchmakerMaxAttempts)},
		{"MATCHMAKER_WORKER_COUNT", int64(c.MatchmakerWorkerCount)},
		{"DB_MAX_CONNS", int64(c.DBMaxConns)},
		{"TENANT_WRITES_MAX_PARALLEL", int64(c.TenantWritesMaxParallel)},
		{"STORAGE_MAX_VALUE_BYTES", c.StorageMaxValueBytes},
		{"STORAGE_VALUE_CEILING_BYTES", c.StorageValueCeilingBytes},
		{"MANAGEMENT_TOKEN_MAX_EXPIRY_DAYS", int64(c.ManagementTokenMaxExpiryDays)},
		{"MANAGEMENT_TOKEN_RATE_PER_SECOND", int64(c.ManagementTokenRatePerSecond)},
		{"MANAGEMENT_TOKEN_RATE_BURST", int64(c.ManagementTokenRateBurst)},
		{"MANAGEMENT_TOKEN_CACHE_MAX_ENTRIES", int64(c.ManagementTokenCacheMaxEntries)},
		{"MANAGEMENT_MAX_PROJECT_TOKENS", int64(c.ManagementMaxProjectTokens)},
		{"MANAGEMENT_MAX_PROJECT_API_KEYS", int64(c.ManagementMaxProjectAPIKeys)},
		{"CORS_MAX_PROJECT_ORIGINS", int64(c.CORSMaxProjectOrigins)},
		{"LEADERBOARD_MAX_PER_PROJECT", int64(c.LeaderboardMaxPerProject)},
		{"SERVER_LIST_MAX_PER_TENANT", int64(c.ServerListMaxPerTenant)},
		{"FLEET_ALLOCATION_MAX_CAPACITY", int64(c.FleetAllocationMaxCapacity)},
		{"FLEET_MAX_LIVE_ALLOCATIONS_PER_PROJECT", int64(c.FleetMaxLiveAllocationsPerProject)},
		{"FLEET_MAX_CONNECTIONS_PER_PROJECT", int64(c.FleetMaxConnectionsPerProject)},
		{"FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", int64(c.FleetConnectionMaxCallsInFlight)},
		{"FLEET_CONNECTION_TESTS_PER_MINUTE", int64(c.FleetConnectionTestsPerMinute)},
		{"FLEET_CONNECTION_JOB_CONCURRENCY", int64(c.FleetConnectionJobConcurrency)},
		{"FLEET_CONNECTION_PROBES_PER_RUN", int64(c.FleetConnectionProbesPerRun)},
		{"FLEET_CONNECTION_STOPS_PER_RUN", int64(c.FleetConnectionStopsPerRun)},
		{"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", int64(c.FleetConnectionReleaseAfterFailedStops)},
		{"FLEET_RELEASE_CANDIDATES_MAX", int64(c.FleetReleaseCandidatesMax)},
		{"FLEET_PLUGIN_CLIENT_CACHE_SIZE", int64(c.FleetPluginClientCacheSize)},
		{"SECRET_CONVERSION_BATCH_SIZE", int64(c.SecretConversionBatchSize)},
	} {
		// The message has no value: the name tells the operator what to fix,
		// and a value read from a field such as ...APIKeys is reported by
		// CodeQL as a secret in the startup log.
		if n.val <= 0 {
			return fmt.Errorf("%s: must be a positive integer", n.name)
		}
	}

	for _, n := range []struct {
		name string
		val  int64
	}{
		{"REALTIME_MAX_PER_TENANT", c.RealtimeMaxPerTenant},
		{"REALTIME_MAX_PER_PLAYER", c.RealtimeMaxPerPlayer},
		{"GAME_SESSION_MAX_PROPS_BYTES", int64(c.GameSessionMaxPropsBytes)},
		{"GAME_SESSION_MAX_QOS_BYTES", int64(c.GameSessionMaxQoSBytes)},
		{"GAME_SESSION_MAX_OPEN_PER_HOST", int64(c.GameSessionMaxOpenPerHost)},
		{"DB_MIN_CONNS", int64(c.DBMinConns)},
	} {
		if n.val < 0 {
			return fmt.Errorf("%s %d: must be a non-negative integer", n.name, n.val)
		}
	}

	if err := checkPort("RELAY_UDP_PORT", c.RelayUDPPort); err != nil {
		return err
	}
	if c.AppRegion == "" || strings.TrimSpace(c.AppRegion) != c.AppRegion || len(c.AppRegion) > 64 {
		return fmt.Errorf("APP_REGION %q: must be 1..64 characters with no surrounding whitespace", c.AppRegion)
	}

	switch c.SMTPTLS {
	case "off", "starttls", "implicit":
	default:
		return fmt.Errorf("SMTP_TLS %q: must be one of off|starttls|implicit", c.SMTPTLS)
	}

	if err := checkTwoFactorKey(c.TwoFactorEncKey); err != nil {
		return err
	}
	if err := checkEmailVerifySigningKey(c.EmailVerifySigningKey); err != nil {
		return err
	}

	for _, cidr := range c.TrustedProxyCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("TRUSTED_PROXY_CIDRS %q: %w", cidr, err)
		}
	}

	return nil
}

// checkTwoFactorKey accepts an empty key (zero-config auto-generation) or an
// exactly-32-byte hex string; anything else fails startup.
func checkTwoFactorKey(key string) error {
	return checkExactHexKey("TWO_FACTOR_ENC_KEY", key, 32)
}

func checkEmailVerifySigningKey(key string) error {
	return checkExactHexKey("EMAIL_VERIFY_SIGNING_KEY", key, 32)
}

// maxSecretConversionBatchSize keeps each conversion transaction short.
const maxSecretConversionBatchSize = 10000

// checkSecretConversionBatchSize refuses a batch so large that one
// transaction of the startup conversion holds many row locks.
func (c *Config) checkSecretConversionBatchSize() error {
	if c.SecretConversionBatchSize > maxSecretConversionBatchSize {
		return fmt.Errorf("SECRET_CONVERSION_BATCH_SIZE: must be %d or less", maxSecretConversionBatchSize)
	}
	return nil
}

// checkServerEncKeys accepts no root key, or a 32-byte hex root key with an
// optional 32-byte hex previous key. A previous key alone is a mistake: it
// opens rows but nothing seals.
// The error never wraps the decode error, which names a character of the key.
func checkServerEncKeys(key, previous string) error {
	if checkExactHexKey("SERVER_ENC_KEY", key, 32) != nil {
		return fmt.Errorf("SERVER_ENC_KEY: must be 64 hex characters (32 bytes)")
	}
	if checkExactHexKey("SERVER_ENC_KEY_PREVIOUS", previous, 32) != nil {
		return fmt.Errorf("SERVER_ENC_KEY_PREVIOUS: must be 64 hex characters (32 bytes)")
	}
	if key == "" && previous != "" {
		return fmt.Errorf("SERVER_ENC_KEY_PREVIOUS is set but SERVER_ENC_KEY is not")
	}
	return nil
}

// checkDistinctEncKeys refuses a root key that is also the previous root key
// or a legacy key: one key would then open values of two purposes. It
// compares decoded keys, so a change of letter case does not hide a match.
func (c *Config) checkDistinctEncKeys() error {
	type namedKey struct{ name, value string }
	roots := []namedKey{{"SERVER_ENC_KEY", c.ServerEncKey}, {"SERVER_ENC_KEY_PREVIOUS", c.ServerEncKeyPrevious}}
	others := []namedKey{{"TWO_FACTOR_ENC_KEY", c.TwoFactorEncKey}, {"CREDENTIAL_ENC_KEY", c.CredentialEncKey}}
	if sameHexKey(c.ServerEncKey, c.ServerEncKeyPrevious) {
		return fmt.Errorf("SERVER_ENC_KEY_PREVIOUS must differ from SERVER_ENC_KEY")
	}
	for _, root := range roots {
		for _, other := range others {
			if sameHexKey(root.value, other.value) {
				return fmt.Errorf("%s must differ from %s", root.name, other.name)
			}
		}
	}
	return nil
}

// sameHexKey reports whether two set hex values decode to the same bytes.
func sameHexKey(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	rawA, errA := hex.DecodeString(a)
	rawB, errB := hex.DecodeString(b)
	return errA == nil && errB == nil && bytes.Equal(rawA, rawB)
}

func checkExactHexKey(name, key string, wantBytes int) error {
	if key == "" {
		return nil
	}
	raw, err := hex.DecodeString(key)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if len(raw) != wantBytes {
		return fmt.Errorf("%s: need %d bytes of hex, got %d", name, wantBytes, len(raw))
	}
	return nil
}

// urlHasUserInfo reports whether raw is a URL with a user part.
func urlHasUserInfo(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User != nil
}
