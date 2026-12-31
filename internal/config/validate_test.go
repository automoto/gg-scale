package config_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

func baseProd() *config.Config {
	return &config.Config{
		Env:                            "production",
		AppRegion:                      "us-east",
		DatabaseURL:                    "postgres://ggscale_app_login@db/ggscale",
		DBMigrateURL:                   "postgres://ggscale_owner@db/ggscale",
		DBMaxConns:                     10,
		DBMinConns:                     2,
		DBMaxConnLifetime:              time.Hour,
		CORSAllowedOrigins:             []string{"https://app.example.com"},
		ControlPanelEnabled:            true,
		ControlPanelBootstrapTokenFile: "/run/secrets/ggscale-bootstrap",
		ControlPanelCookieSecure:       true,
		ControlPanelBaseURL:            "https://control-panel.example.com",
		JWTSigningKey:                  "1234567890abcdef1234567890abcdef",
		EmailVerifySigningKey:          "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		ServerEncKey:                   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		MetricsAuthToken:               "1234567890abcdef1234567890abcdef",
		FleetBackend:                   "plugin:agones",
		FeatureFleetEnabled:            true,
		AgonesProjectIsolationSet:      true,
	}
}

func TestValidateRequiresExplicitRegionInProduction(t *testing.T) {
	c := baseProd()
	c.AppRegion = "local"

	err := c.Validate()

	assert.ErrorContains(t, err, "APP_REGION")
}

func TestValidateAcceptsCleanProdConfig(t *testing.T) {
	require.NoError(t, baseProd().Validate())
}

func TestValidateRequiresSeparateDatabaseCredentialsInProd(t *testing.T) {
	tests := []struct {
		name           string
		migrateURL     string
		wantErrMessage string
	}{
		{
			name:           "missing migration URL",
			wantErrMessage: "DB_MIGRATE_URL must be set in production",
		},
		{
			name:           "migration URL matches runtime URL",
			migrateURL:     "postgres://ggscale_app_login@db/ggscale",
			wantErrMessage: "DB_MIGRATE_URL must differ from DATABASE_URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := baseProd()
			c.DBMigrateURL = tt.migrateURL

			err := c.Validate()

			assert.ErrorContains(t, err, tt.wantErrMessage)
		})
	}
}

func TestValidateRejectsShortRelaySecret(t *testing.T) {
	c := baseProd()
	c.RelaySharedSecret = "short"
	err := c.Validate()
	assert.ErrorContains(t, err, "RELAY_SHARED_SECRET")
}

func TestValidateRejectsNegativeMailSendCeiling(t *testing.T) {
	c := baseProd()
	c.MailSendMaxPerHour = -1
	err := c.Validate()
	assert.ErrorContains(t, err, "MAIL_SEND_MAX_PER_HOUR")
}

func TestValidate_should_refuse_a_negative_code_mail_limit_in_production(t *testing.T) {
	c := baseProd()
	c.AuthCodeMailIPMaxPerHour = -1

	err := c.Validate()

	assert.ErrorContains(t, err, "AUTH_CODE_MAIL_IP_MAX_PER_HOUR")
}

func TestValidateRequiresBothTurnstileKeys(t *testing.T) {
	c := baseProd()
	c.TurnstileSiteKey = "site"
	err := c.Validate()
	assert.ErrorContains(t, err, "TURNSTILE_SITE_KEY and TURNSTILE_SECRET_KEY")
}

func TestValidateRequiresBaseURLForTurnstile(t *testing.T) {
	c := baseProd()
	c.TurnstileSiteKey, c.TurnstileSecretKey, c.ControlPanelBaseURL = "site", "secret", ""
	err := c.Validate()
	assert.ErrorContains(t, err, "TURNSTILE_SITE_KEY needs CONTROL_PANEL_BASE_URL")
}

func TestValidateRequiresCORSInProd(t *testing.T) {
	c := baseProd()
	c.CORSAllowedOrigins = nil
	err := c.Validate()
	assert.ErrorContains(t, err, "CORS_ALLOWED_ORIGINS")
}

func TestValidateRejectsWildcardCORSInProd(t *testing.T) {
	c := baseProd()
	c.CORSAllowedOrigins = []string{"*"}
	err := c.Validate()
	assert.ErrorContains(t, err, "must not contain '*'")
}

func TestValidateRequiresSecureCookieInProd(t *testing.T) {
	c := baseProd()
	c.ControlPanelCookieSecure = false
	err := c.Validate()
	assert.ErrorContains(t, err, "CONTROL_PANEL_COOKIE_SECURE")
}

func TestValidateRequiresHTTPSControlPanelBaseURLInProd(t *testing.T) {
	c := baseProd()
	c.ControlPanelBaseURL = "http://control-panel.example.com"
	err := c.Validate()
	assert.ErrorContains(t, err, "HTTPS")
}

func TestValidateRequiresJWTKeyInProd(t *testing.T) {
	c := baseProd()
	c.JWTSigningKey = ""
	err := c.Validate()
	assert.ErrorContains(t, err, "JWT_SIGNING_KEY")
}

func TestValidateRequiresEmailVerifySigningKeyInProd(t *testing.T) {
	c := baseProd()
	c.EmailVerifySigningKey = ""

	err := c.Validate()

	assert.ErrorContains(t, err, "EMAIL_VERIFY_SIGNING_KEY")
}

func TestBootstrapTokenOutput_should_follow_the_value_and_the_file_path(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		value   string
		file    string
		want    string
		wantErr string
	}{
		{name: "not set with a file path is file", env: "dev", file: "/run/t", want: config.BootstrapTokenOutputFile},
		{name: "not set with no file path is log", env: "dev", want: config.BootstrapTokenOutputLog},
		{name: "not set with no file path is log in production", env: "production", want: config.BootstrapTokenOutputLog},
		{name: "not set with a file path is file in production", env: "production", file: "/run/t", want: config.BootstrapTokenOutputFile},
		{name: "file with a file path is file", env: "production", value: "file", file: "/run/t", want: config.BootstrapTokenOutputFile},
		{name: "log with no file path is log", env: "production", value: "log", want: config.BootstrapTokenOutputLog},
		{name: "file with no file path stops", env: "dev", value: "file", wantErr: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file needs CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE"},
		{name: "file with no file path stops in production", env: "production", value: "file", wantErr: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file needs CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE"},
		{name: "log with a file path stops", env: "dev", value: "log", file: "/run/t", wantErr: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log cannot have CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE"},
		{name: "log with a file path stops in production", env: "production", value: "log", file: "/run/t", wantErr: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log cannot have CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE"},
		{name: "an unknown value stops", env: "dev", value: "stderr", wantErr: `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT "stderr": must be file or log`},
		{name: "an unknown value stops in production", env: "production", value: "File", file: "/run/t", wantErr: `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT "File": must be file or log`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := baseProd()
			c.Env = tc.env
			c.ControlPanelBootstrapTokenOutput = tc.value
			c.ControlPanelBootstrapTokenFile = tc.file

			err := c.Validate()
			got, _ := c.BootstrapTokenOutput()

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestValidateRequiresMetricsTokenInProd(t *testing.T) {
	c := baseProd()
	c.MetricsAuthToken = ""
	err := c.Validate()
	assert.ErrorContains(t, err, "METRICS_AUTH_TOKEN")
}

func TestValidateAcceptsDisabledMetricsAuthInProd(t *testing.T) {
	c := baseProd()
	c.MetricsAuthToken = ""
	c.MetricsAuthDisabled = true
	require.NoError(t, c.Validate())
}

func TestValidateRejectsShortMetricsToken(t *testing.T) {
	c := baseProd()
	c.MetricsAuthToken = "short"
	err := c.Validate()
	assert.ErrorContains(t, err, "METRICS_AUTH_TOKEN must be >= 32 bytes")
}

func TestValidateRequiresPoolMinimum(t *testing.T) {
	c := baseProd()
	c.DBMaxConns = 2
	err := c.Validate()
	assert.ErrorContains(t, err, "DB_MAX_CONNS")
}

func TestValidateRejectsUnknownMailProvider(t *testing.T) {
	c := baseProd()
	c.MailProvider = "mystery"
	err := c.Validate()
	assert.ErrorContains(t, err, "MAIL_PROVIDER")
}

func TestValidateRejectsRelayConfiguredWhileFeatureOff(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = false
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	err := c.Validate()
	assert.ErrorContains(t, err, "FEATURE_P2P_RELAY_ENABLED")
}

func TestValidateAcceptsRelayConfiguredWithFeatureOn(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	assert.NoError(t, c.Validate())
}

func TestValidate_should_accept_relay_issuer_without_relay_urls(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)

	err := c.Validate()

	assert.NoError(t, err)
}

func TestValidate_should_accept_embedded_relay_urls(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelayEmbeddedURLs = []string{"turn:relay.example.com:3479?transport=udp"}

	err := c.Validate()

	assert.NoError(t, err)
}

func TestValidate_should_reject_malformed_embedded_relay_urls(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelayEmbeddedURLs = []string{"https://relay.example.com"}

	err := c.Validate()

	assert.ErrorContains(t, err, "RELAY_EMBEDDED_URLS")
}

func TestValidate_should_reject_embedded_relay_urls_without_public_ip(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayEmbeddedURLs = []string{"turn:relay.example.com:3479?transport=udp"}

	err := c.Validate()

	assert.ErrorContains(t, err, "RELAY_PUBLIC_IP")
}

func TestValidate_should_reject_short_platform_admin_token(t *testing.T) {
	c := baseProd()
	c.PlatformAdminToken = "short"

	err := c.Validate()

	assert.ErrorContains(t, err, "PLATFORM_ADMIN_TOKEN")
}

func TestValidate_should_reject_short_relay_probe_token(t *testing.T) {
	c := baseProd()
	c.RelayProbeToken = "short"

	err := c.Validate()

	assert.ErrorContains(t, err, "RELAY_PROBE_TOKEN")
}

func TestValidateRejectsRelayHalfPortRange(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelayMinPort = 49200 // max unset
	err := c.Validate()
	assert.ErrorContains(t, err, "RELAY_MAX_PORT")
}

func TestValidateAcceptsRelayPortRange(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelayMinPort = 49200
	c.RelayMaxPort = 49300
	assert.NoError(t, c.Validate())
}

func TestValidate_should_reject_relay_allocations_above_port_range(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelayMinPort = 49200
	c.RelayMaxPort = 49300
	c.RelayMaxAllocations = 102

	err := c.Validate()

	assert.ErrorContains(t, err, "RELAY_MAX_ALLOCATIONS")
}

func TestValidateAcceptsSTUNSchemes(t *testing.T) {
	for _, stun := range []string{"stun:relay.example.com:3478", "stuns:relay.example.com:5349"} {
		t.Run(stun, func(t *testing.T) {
			c := baseProd()
			c.FeatureP2PRelayEnabled = true
			c.RelaySharedSecret = strings.Repeat("a", 32)
			c.RelayPublicIP = "203.0.113.10"
			c.RelaySTUNURLs = []string{stun}
			assert.NoError(t, c.Validate())
		})
	}
}

func TestValidateRejectsRelayMalformedSTUNURL(t *testing.T) {
	c := baseProd()
	c.FeatureP2PRelayEnabled = true
	c.RelaySharedSecret = strings.Repeat("a", 32)
	c.RelayPublicIP = "203.0.113.10"
	c.RelaySTUNURLs = []string{"https://relay.example.com"}
	err := c.Validate()
	assert.ErrorContains(t, err, "RELAY_STUN_URLS")
}

func TestValidateRejectsFleetBackendWhileFeatureOff(t *testing.T) {
	c := baseProd()
	c.FeatureFleetEnabled = false
	c.FleetBackend = "plugin:agones"
	err := c.Validate()
	assert.ErrorContains(t, err, "FEATURE_FLEET_ENABLED")
}

func TestValidate_should_refuse_agones_when_project_isolation_is_not_set(t *testing.T) {
	c := baseProd()
	c.AgonesProjectIsolationSet = false

	err := c.Validate()

	assert.ErrorContains(t, err, "AGONES_PROJECT_ISOLATION must be set")
}

func TestValidate_should_not_need_project_isolation_for_another_plugin(t *testing.T) {
	c := baseProd()
	c.FleetBackend = "plugin:example"
	c.AgonesProjectIsolationSet = false

	assert.NoError(t, c.Validate())
}

func TestValidate_should_refuse_the_old_agones_backend(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"should_name_the_new_value", "FLEET_BACKEND=plugin:agones"},
		{"should_name_the_plugin_binary", "ggscale-fleet-agones"},
		{"should_name_the_plugin_dir", "FLEET_PLUGIN_DIR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseProd()
			c.FleetBackend = "agones"

			err := c.Validate()

			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidate_should_refuse_the_old_agones_backend_also_when_fleets_are_off(t *testing.T) {
	c := baseProd()
	c.FeatureFleetEnabled = false
	c.FleetBackend = "agones"

	err := c.Validate()

	assert.ErrorContains(t, err, "FLEET_BACKEND=plugin:agones")
}

func TestValidate_agones_cluster_settings(t *testing.T) {
	cases := []struct {
		name    string
		backend string
		url     string
		kubecfg string
		want    string
	}{
		{"should_refuse_http_k3s_url_in_production", "plugin:agones", "http://k3s.example.com", "", "K3S_API_URL must use HTTPS"},
		{"should_refuse_k3s_values_with_a_kubeconfig", "plugin:agones", "https://k3s.example.com", "/etc/kube/config", "mutually exclusive"},
		{"should_accept_https_k3s_url", "plugin:agones", "https://k3s.example.com", "", ""},
		{"should_not_check_another_plugin", "plugin:example", "http://k3s.example.com", "/etc/kube/config", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseProd()
			c.FleetBackend = tc.backend
			c.K3sAPIURL, c.K3sSAToken, c.K3sCACertB64 = tc.url, "token", "Y2E="
			c.AgonesKubeconfig = tc.kubecfg

			err := c.Validate()

			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidate_should_refuse_a_part_of_the_k3s_values_for_agones(t *testing.T) {
	c := baseProd()
	c.K3sAPIURL = "https://k3s.example.com"

	err := c.Validate()

	assert.ErrorContains(t, err, "must all be set together")
}

func TestValidateAllowsDevWithoutCORS(t *testing.T) {
	c := &config.Config{
		Env:        "dev",
		DBMaxConns: 4,
	}
	assert.NoError(t, c.Validate())
}

func TestValidateSSO(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *config.Config)
		wantErr string
	}{
		{
			name: "player Google client ID without secret",
			mutate: func(c *config.Config) {
				c.PlayerSSOGoogleClientID = "id"
			},
			wantErr: "PLAYER_SSO_GOOGLE_CLIENT_ID and PLAYER_SSO_GOOGLE_CLIENT_SECRET must be set together",
		},
		{
			name: "control panel Google secret without client ID",
			mutate: func(c *config.Config) {
				c.ControlPanelSSOGoogleClientSecret = "secret"
			},
			wantErr: "CONTROL_PANEL_SSO_GOOGLE_CLIENT_ID and CONTROL_PANEL_SSO_GOOGLE_CLIENT_SECRET must be set together",
		},
		{
			name: "provider on without base URL",
			mutate: func(c *config.Config) {
				c.Env = "dev"
				c.ControlPanelBaseURL = ""
				c.PlayerSSOGoogleClientID = "id"
				c.PlayerSSOGoogleClientSecret = "secret"
			},
			wantErr: "CONTROL_PANEL_BASE_URL must be set",
		},
		{
			name: "provider on with relative base URL",
			mutate: func(c *config.Config) {
				c.Env = "dev"
				c.ControlPanelBaseURL = "/control-panel"
				c.PlayerSSOGoogleClientID = "id"
				c.PlayerSSOGoogleClientSecret = "secret"
			},
			wantErr: "must be an absolute http(s) URL",
		},
		{
			name: "both surfaces on",
			mutate: func(c *config.Config) {
				c.PlayerSSOGoogleClientID = "id"
				c.PlayerSSOGoogleClientSecret = "secret"
				c.ControlPanelSSOGoogleClientID = "id2"
				c.ControlPanelSSOGoogleClientSecret = "secret2"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := baseProd()
			tc.mutate(c)

			err := c.Validate()

			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestValidate_should_warn_when_probe_token_equals_lifecycle_token(t *testing.T) {
	logs := captureDefaultLog(t)
	c := baseProd()
	c.LifecycleToken = strings.Repeat("l", 32)
	c.RelayProbeToken = strings.Repeat("l", 32)

	require.NoError(t, c.Validate())

	assert.Contains(t, logs.String(), "RELAY_PROBE_TOKEN equals LIFECYCLE_TOKEN")
}

func TestValidate_should_not_warn_when_probe_token_differs(t *testing.T) {
	logs := captureDefaultLog(t)
	c := baseProd()
	c.LifecycleToken = strings.Repeat("l", 32)
	c.RelayProbeToken = strings.Repeat("p", 32)

	require.NoError(t, c.Validate())

	assert.NotContains(t, logs.String(), "RELAY_PROBE_TOKEN equals")
}

func TestValidate_trusted_proxy_warning(t *testing.T) {
	cases := []struct {
		name   string
		header string
		cidrs  []string
		want   string
	}{
		{"should_warn_and_start_when_no_proxy_is_trusted", "", nil,
			"TRUSTED_PROXY_HEADER and TRUSTED_PROXY_CIDRS are not set; rate limits use the TCP peer address"},
		{"should_warn_and_start_when_only_the_header_is_set", "CF-Connecting-IP", nil,
			"only one of TRUSTED_PROXY_HEADER and TRUSTED_PROXY_CIDRS is set; rate limits use the TCP peer address"},
		{"should_warn_and_start_when_only_the_cidrs_are_set", "", []string{"10.0.0.0/8"},
			"only one of TRUSTED_PROXY_HEADER and TRUSTED_PROXY_CIDRS is set; rate limits use the TCP peer address"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDefaultLog(t)
			c := baseProd()
			c.TrustedProxyHeader = tc.header
			c.TrustedProxyCIDRs = tc.cidrs

			require.NoError(t, c.Validate())

			assert.Contains(t, logs.String(), tc.want)
		})
	}
}

func TestValidate_should_not_warn_when_a_proxy_is_trusted(t *testing.T) {
	logs := captureDefaultLog(t)
	c := baseProd()
	c.TrustedProxyHeader = "CF-Connecting-IP"
	c.TrustedProxyCIDRs = []string{"10.0.0.0/8"}

	require.NoError(t, c.Validate())

	assert.NotContains(t, logs.String(), "TRUSTED_PROXY")
}

func TestValidate_agones_project_isolation_warning(t *testing.T) {
	cases := []struct {
		name      string
		backend   string
		isolation bool
		want      bool
	}{
		{"should_warn_when_agones_runs_without_isolation", "plugin:agones", false, true},
		{"should_not_warn_when_isolation_is_on", "plugin:agones", true, false},
		{"should_not_warn_for_a_plugin_backend", "plugin:demo", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDefaultLog(t)
			c := baseProd()
			c.FeatureFleetEnabled = true
			c.FleetBackend = tc.backend
			c.AgonesProjectIsolation = tc.isolation

			require.NoError(t, c.Validate())

			assert.Equal(t, tc.want, strings.Contains(logs.String(), "Agones project isolation is off"))
		})
	}
}

func TestValidate_should_not_show_the_user_info_of_an_http_k3s_url(t *testing.T) {
	c := baseProd()
	c.K3sAPIURL, c.K3sSAToken, c.K3sCACertB64 = "http://alice:s3cretpw@k3s.example.com", "token", "Y2E="

	err := c.Validate()

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cretpw")
}

func TestValidate_should_tell_how_to_turn_fleets_off_for_the_old_agones_backend(t *testing.T) {
	c := baseProd()
	c.FleetBackend = "agones"

	err := c.Validate()

	assert.ErrorContains(t, err, "or remove FLEET_BACKEND if you do not use fleets")
}

func TestValidate_should_refuse_a_k3s_url_with_user_info_without_showing_it(t *testing.T) {
	c := baseProd()
	c.K3sAPIURL, c.K3sSAToken, c.K3sCACertB64 = "https://alice:s3cretpw@k3s.example.com", "token", "Y2E="

	err := c.Validate()

	require.Error(t, err)
	assert.Equal(t, []bool{false, false}, []bool{strings.Contains(err.Error(), "alice"), strings.Contains(err.Error(), "s3cretpw")})
}
