package playerauth

const (
	statusAdmitted     = 0
	statusUnauthorized = 401
	statusForbidden    = 403
	statusServerError  = 500
)

// EvaluateAdmission decides whether verified JWT claims may be admitted for a
// request's tenant context, optional project pin, and optional session-epoch
// check. It returns (0, false) iff every active check passes; otherwise it
// returns a fail-closed HTTP status (401, 403, or 500) and whether a revoked
// session WWW-Authenticate challenge should be attached.
//
//@ ensures status == 0 || status == 401 || status == 403 || status == 500
//@ ensures (status == 0) == (claimTenantID == reqTenantID && (!hasProjectPin || claimProjectID == pinnedProjectID) && (!hasValidator || (!revoked && !lookupErr && claimEpoch == currentEpoch)))
//@ ensures claimTenantID != reqTenantID ==> (status == 403 && !hasChallenge)
//@ ensures (claimTenantID == reqTenantID && hasProjectPin && claimProjectID != pinnedProjectID) ==> (status == 403 && !hasChallenge)
//@ ensures (claimTenantID == reqTenantID && (!hasProjectPin || claimProjectID == pinnedProjectID) && hasValidator && revoked) ==> (status == 401 && !hasChallenge)
//@ ensures (claimTenantID == reqTenantID && (!hasProjectPin || claimProjectID == pinnedProjectID) && hasValidator && !revoked && lookupErr) ==> (status == 500 && !hasChallenge)
//@ ensures hasChallenge == (claimTenantID == reqTenantID && (!hasProjectPin || claimProjectID == pinnedProjectID) && hasValidator && !revoked && !lookupErr && claimEpoch != currentEpoch)
//@ ensures hasChallenge ==> status == 401
func EvaluateAdmission(
	reqTenantID int64,
	claimTenantID int64,
	hasProjectPin bool,
	pinnedProjectID int64,
	claimProjectID int64,
	hasValidator bool,
	revoked bool,
	lookupErr bool,
	claimEpoch int64,
	currentEpoch int64,
) (status int, hasChallenge bool) {
	if claimTenantID != reqTenantID {
		return statusForbidden, false
	}
	if hasProjectPin && claimProjectID != pinnedProjectID {
		return statusForbidden, false
	}
	if hasValidator {
		if revoked {
			return statusUnauthorized, false
		}
		if lookupErr {
			return statusServerError, false
		}
		if claimEpoch != currentEpoch {
			return statusUnauthorized, true
		}
	}
	return statusAdmitted, false
}

// ResolveOptionalStatus applies Optional middleware's fail-closed rule:
// requests without a session header pass anonymously; requests with a session
// header that failed admission never continue anonymously, and 403 is mapped
// to 401.
//
//@ requires status == 0 || status == 401 || status == 403 || status == 500
//@ ensures admitted == (!headerPresent || status == 0)
//@ ensures admitted ==> outStatus == 0
//@ ensures !admitted ==> (outStatus == 401 || outStatus == 500)
//@ ensures (headerPresent && status == 403) ==> (!admitted && outStatus == 401)
//@ ensures (headerPresent && status != 0 && status != 403) ==> (!admitted && outStatus == status)
func ResolveOptionalStatus(headerPresent bool, status int) (admitted bool, outStatus int) {
	if !headerPresent {
		return true, statusAdmitted
	}
	if status == statusForbidden {
		return false, statusUnauthorized
	}
	if status != statusAdmitted {
		return false, status
	}
	return true, statusAdmitted
}

// CanUseCachedEpoch decides whether a cached session epoch may be returned
// without querying Postgres. Caching is disabled when ttlNanos <= 0 or when
// the invalidation listener is unhealthy, expired entries never hit, and a
// token carrying a higher epoch forces a reload.
//
//@ ensures hit == (ttlNanos > 0 && healthy && found && nowUnix < expiresAtUnix && (!hasTokenEpoch || tokenEpoch <= cachedEpoch))
//@ ensures !healthy ==> !hit
//@ ensures ttlNanos <= 0 ==> !hit
//@ ensures nowUnix >= expiresAtUnix ==> !hit
//@ ensures (hasTokenEpoch && tokenEpoch > cachedEpoch) ==> !hit
func CanUseCachedEpoch(
	ttlNanos int64,
	healthy bool,
	found bool,
	nowUnix int64,
	expiresAtUnix int64,
	hasTokenEpoch bool,
	tokenEpoch int64,
	cachedEpoch int64,
) (hit bool) {
	if ttlNanos <= 0 || !healthy || !found {
		return false
	}
	if !(nowUnix < expiresAtUnix) {
		return false
	}
	if hasTokenEpoch && tokenEpoch > cachedEpoch {
		return false
	}
	return true
}

// ShouldStoreCachedEpoch decides whether a fresh DB epoch read may be stored
// in the cache. Writes are suppressed whenever the listener is unhealthy or
// the cache generation advanced during the read (concurrent Invalidate or
// SetHealthy transition).
//
//@ ensures store == (healthy && snapshotGen == currentGen)
//@ ensures !healthy ==> !store
//@ ensures snapshotGen != currentGen ==> !store
func ShouldStoreCachedEpoch(healthy bool, snapshotGen uint64, currentGen uint64) (store bool) {
	return healthy && snapshotGen == currentGen
}

// NextCacheSizeAfterInsert computes whether inserting into the bounded epoch
// cache requires evicting one entry and returns the resulting entry count,
// proving the cache never exceeds maxEntries and never overflows int.
//
//@ requires 0 < maxEntries && maxEntries <= 1000000
//@ requires 0 <= currentLen && currentLen <= maxEntries
//@ ensures evictOne == (!keyExists && currentLen == maxEntries)
//@ ensures 0 <= nextLen && nextLen <= maxEntries
//@ ensures keyExists ==> nextLen == currentLen
//@ ensures (!keyExists && currentLen < maxEntries) ==> nextLen == currentLen + 1
//@ ensures (!keyExists && currentLen == maxEntries) ==> nextLen == maxEntries
func NextCacheSizeAfterInsert(currentLen int, keyExists bool, maxEntries int) (evictOne bool, nextLen int) {
	if keyExists {
		return false, currentLen
	}
	if currentLen == maxEntries {
		return true, currentLen
	}
	return false, currentLen + 1
}
