package controlpanel

// pdd_spot
//@ ensures ok
func SpotRevokedOrExpiredSessionRejected() (ok bool) {
	revoked := IsSessionValid(true, true, true, 100, 200)
	expired := IsSessionValid(true, false, true, 200, 200)
	active := IsSessionValid(true, false, true, 100, 200)
	return !revoked && !expired && active
}

// pdd_spot
//@ ensures ok
func SpotSlidingWindowExtendsOnlyNearExpiry() (ok bool) {
	slideFar, expFar := ShouldSlideSession(1000, 5000, 3600, 43200)
	slideNear, expNear := ShouldSlideSession(1000, 4600, 3600, 43200)
	return !slideFar && expFar == 5000 && slideNear && expNear == 44200
}
