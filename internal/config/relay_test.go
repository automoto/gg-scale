package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

func setRelayEnv(t *testing.T, secret, publicIP string) {
	t.Helper()
	t.Setenv("RELAY_SHARED_SECRET", secret)
	t.Setenv("RELAY_PUBLIC_IP", publicIP)
}

func TestLoadRelayParsesDefaults(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")

	rc, err := config.LoadRelay()

	require.NoError(t, err)
	assert.Equal(t, "203.0.113.10", rc.PublicIP)
	assert.Equal(t, "0.0.0.0", rc.BindAddr)
	assert.Equal(t, 3478, rc.UDPPort)
	assert.Equal(t, "ggscale", rc.Realm)
	assert.Equal(t, 5*time.Minute, rc.CredTTL)
	assert.Equal(t, 24*time.Hour, rc.MaxSession)
}

func TestRelayConfig_should_refuse_a_max_session_shorter_than_the_credential_ttl(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MAX_SESSION", "1m")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_MAX_SESSION")
}

func TestLoadRelayRejectsShortSecret(t *testing.T) {
	setRelayEnv(t, "short", "203.0.113.10")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_SHARED_SECRET")
}

func TestLoadRelayRejectsMissingPublicIP(t *testing.T) {
	t.Setenv("RELAY_SHARED_SECRET", strings.Repeat("a", 32))

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_PUBLIC_IP")
}

func TestLoadRelayRejectsBadPublicIP(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "not-an-ip")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_PUBLIC_IP")
}

func TestLoadRelayRejectsIPv6PublicIP(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "2001:db8::1")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "IPv4")
}

func TestLoadRelayDefaultsMaxAllocations(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")

	rc, err := config.LoadRelay()

	require.NoError(t, err)
	assert.Equal(t, 4000, rc.MaxAllocations)
}

func TestLoadRelayAcceptsPortRange(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MIN_PORT", "49200")
	t.Setenv("RELAY_MAX_PORT", "49300")
	t.Setenv("RELAY_MAX_ALLOCATIONS", "101")

	rc, err := config.LoadRelay()

	require.NoError(t, err)
	assert.Equal(t, 49200, rc.MinPort)
	assert.Equal(t, 49300, rc.MaxPort)
}

func TestLoadRelay_should_reject_more_allocations_than_ports_in_range(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MIN_PORT", "49152")
	t.Setenv("RELAY_MAX_PORT", "53150")
	t.Setenv("RELAY_MAX_ALLOCATIONS", "4000")

	_, err := config.LoadRelay()

	require.Error(t, err)
	for _, name := range []string{"RELAY_MAX_ALLOCATIONS", "RELAY_MIN_PORT", "RELAY_MAX_PORT"} {
		assert.ErrorContains(t, err, name)
	}
}

func TestLoadRelay_should_skip_allocation_check_without_port_range(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MAX_ALLOCATIONS", "100000")

	_, err := config.LoadRelay()

	assert.NoError(t, err)
}

func TestLoadRelayRejectsHalfPortRange(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MIN_PORT", "49200")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_MAX_PORT")
}

func TestLoadRelayRejectsInvertedPortRange(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")
	t.Setenv("RELAY_MIN_PORT", "49300")
	t.Setenv("RELAY_MAX_PORT", "49200")

	_, err := config.LoadRelay()

	assert.ErrorContains(t, err, "RELAY_MIN_PORT")
}

func TestLoadRelay_should_default_abuse_limits(t *testing.T) {
	setRelayEnv(t, strings.Repeat("a", 32), "203.0.113.10")

	rc, err := config.LoadRelay()

	require.NoError(t, err)
	assert.Equal(t, []int64{32, 2000, 2000000},
		[]int64{int64(rc.MaxAllocationsPerPlayer), int64(rc.MaxAllocationsPerTenant), rc.AllocationMaxBPS})
}

func TestLoad_should_default_relay_abuse_limits_and_leave_tenant_cap_credentials_off(t *testing.T) {
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, []any{32, 2000, int64(2000000), false},
		[]any{cfg.RelayMaxAllocationsPerPlayer, cfg.RelayMaxAllocationsPerTenant, cfg.RelayAllocationMaxBPS, cfg.RelayCredTenantCap})
}
