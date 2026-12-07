package ratelimit_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/tenant"
)

func TestConnectionCapForClass_climbs_with_class(t *testing.T) {
	t0 := ratelimit.ConnectionCapForClass(tenant.Tier0)
	t1 := ratelimit.ConnectionCapForClass(tenant.Tier1)
	t2 := ratelimit.ConnectionCapForClass(tenant.Tier2)
	t3 := ratelimit.ConnectionCapForClass(tenant.Tier3)

	assert.Equal(t, int64(2500), t0.Sustained)
	assert.Equal(t, int64(10000), t1.Sustained)
	assert.Equal(t, int64(50000), t2.Sustained)
	assert.Equal(t, int64(100000), t3.Sustained)
}

func TestConnectionCapForClass_ceiling_is_double_sustained(t *testing.T) {
	for _, tier := range []tenant.Tier{tenant.Tier0, tenant.Tier1, tenant.Tier2, tenant.Tier3} {
		caps := ratelimit.ConnectionCapForClass(tier)
		assert.Equal(t, 2*caps.Sustained, caps.Ceiling, "tier=%s", tier)
	}
}

func TestConnectionCapForClass_unknown_class_falls_back_to_tier0(t *testing.T) {
	got := ratelimit.ConnectionCapForClass(tenant.Tier(99))
	t0 := ratelimit.ConnectionCapForClass(tenant.Tier0)

	assert.Equal(t, t0, got)
}
