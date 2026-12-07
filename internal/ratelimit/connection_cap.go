package ratelimit

import (
	"context"
	"time"

	"github.com/automoto/gg-scale/internal/tenant"
)

// CloseCodeTenantConnectionCap is reserved for post-upgrade enforcement of the
// tenant concurrency cap. Admission is currently checked before the WebSocket
// upgrade, so rejected handshakes receive HTTP 503 with Retry-After instead.
// 1013 ("Try Again Later") remains the close code if enforcement moves onto an
// established WebSocket.
const CloseCodeTenantConnectionCap = 1013

// CloseReasonTenantConnectionCap is the reason string reserved for a future
// post-upgrade close alongside CloseCodeTenantConnectionCap.
const CloseReasonTenantConnectionCap = "tenant_connection_cap"

// ConnectionBurstBudget is how much full-2× wall time a tenant may sustain
// above its sustained cap before the burst bucket clamps it back. Brief
// reconnect storms and short traffic spikes fit; extended launch traffic does
// not. The budget refills over cache.BurstRefillWindow at/below sustained.
const ConnectionBurstBudget = 10 * time.Minute

// MaxCustomConnectionLimit is the hard safety wall for a persisted tenant
// override. Raising it requires a capacity review and a code change; an
// operator typo must never turn admission control into an int64-sized no-op.
const MaxCustomConnectionLimit int64 = 500_000

// CapLimits is a class's connection envelope: the sustained cap that is always
// available and the hard ceiling (at most 2× sustained) reachable only while
// burst budget remains. Compiled class defaults use exactly 2×; persisted
// overrides may choose a lower ceiling.
type CapLimits struct {
	Sustained int64
	Ceiling   int64
}

// ConnectionCapForClass maps a tenant class to its connection envelope. CCU is
// deliberately generous everywhere — idle sockets cost ~nothing; projects,
// storage, and registered players are the upgrade levers. tier_3 is the
// operator's starting point before per-axis overrides. Unknown/out-of-range
// classes fall back to tier_0 — fail-closed.
func ConnectionCapForClass(t tenant.Tier) CapLimits {
	var sustained int64
	switch t {
	case tenant.Tier1:
		sustained = 10000
	case tenant.Tier2:
		sustained = 50000
	case tenant.Tier3:
		sustained = 100000
	default:
		sustained = 2500
	}
	return CapLimits{Sustained: sustained, Ceiling: 2 * sustained}
}

// Reject reasons distinguish which wall a connection hit, so operators can see
// whether tenants are camping at the ceiling or burning their burst budget.
const (
	CapRejectCeiling     = "ceiling"
	CapRejectBudget      = "budget"
	CapRejectUnavailable = "unavailable"
)

// CapDecision is the outcome of a single Acquire call.
type CapDecision struct {
	Allowed bool
	// Current is the post-decision counter value. Useful for logging and
	// emitting "X-Open-Connections" headers.
	Current int64
	// Reason is set on rejection to CapRejectCeiling, CapRejectBudget, or
	// CapRejectUnavailable.
	Reason string
	// Emergency reports an admission made from the bounded process-local
	// allowance while the shared grant store was unavailable.
	Emergency bool
}

// ConnectionCap is the interface the WebSocket handler calls before upgrade.
// Implementations keep long-lived reservation renewal out of socket heartbeats.
type ConnectionCap interface {
	Acquire(ctx context.Context, tenantID int64, caps CapLimits) (CapDecision, error)
	Release(ctx context.Context, tenantID int64) error
}
