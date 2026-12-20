package playerauth

// pdd_spot
//@ ensures ok
func SpotCrossTenantDenied() (ok bool) {
	status, challenge := EvaluateAdmission(10, 20, false, 0, 0, true, false, false, 1, 1)
	return status == 403 && !challenge
}

// pdd_spot
//@ ensures ok
func SpotCrossProjectDenied() (ok bool) {
	status, challenge := EvaluateAdmission(10, 10, true, 7, 8, true, false, false, 1, 1)
	return status == 403 && !challenge
}

// pdd_spot
//@ ensures ok
func SpotStaleEpochRevokedWithChallenge() (ok bool) {
	status, challenge := EvaluateAdmission(10, 10, true, 7, 7, true, false, false, 1, 2)
	return status == 401 && challenge
}

// pdd_spot
//@ ensures ok
func SpotOptionalMapsForbiddenToUnauthorized() (ok bool) {
	admitted, out := ResolveOptionalStatus(true, 403)
	return !admitted && out == 401
}

// pdd_spot
//@ ensures ok
func SpotUnhealthyCacheAlwaysBypasses() (ok bool) {
	hit := CanUseCachedEpoch(60000000000, false, true, 100, 200, true, 1, 1)
	store := ShouldStoreCachedEpoch(false, 4, 4)
	return !hit && !store
}

// pdd_spot
//@ ensures ok
func SpotConcurrentInvalidationBlocksWriteback() (ok bool) {
	return !ShouldStoreCachedEpoch(true, 4, 5)
}

// pdd_spot
//@ ensures ok
func SpotCacheSizeEvictsAtCapacity() (ok bool) {
	evict, next := NextCacheSizeAfterInsert(10000, false, 10000)
	return evict && next == 10000
}
