package auth

// pdd_spot
//@ ensures ok
func SpotShortSigningKeyRejected() (ok bool) {
	return !IsValidSigningKeyLength(31) && IsValidSigningKeyLength(32)
}

// pdd_spot
//@ ensures ok
func SpotNonFutureExpiryRejected() (ok bool) {
	return !CanSignAt(1000, 1000) && !CanSignAt(1000, 999) && CanSignAt(1000, 1001)
}

// pdd_spot
//@ ensures ok
func SpotLeewayBoundaryChecked() (ok bool) {
	zeroLeeway := !IsExpiredAt(1000, 1000, 0) && IsExpiredAt(1001, 1000, 0)
	withLeeway := !IsExpiredAt(1030, 1000, 30) && IsExpiredAt(1031, 1000, 30)
	maxBound := !IsExpiredAt(9223372036854775807, 9223372036854775807, 0)
	return zeroLeeway && withLeeway && maxBound
}
