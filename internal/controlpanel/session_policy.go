package controlpanel

// IsSessionValid checks whether a control panel session row is currently active
// for an authenticated request: cookie non-empty, not revoked, valid expiry,
// and current clock strictly before expiry.
//
//@ ensures valid == (cookieNonEmpty && !revoked && hasExpiry && nowUnix < expiresAtUnix)
//@ ensures !cookieNonEmpty ==> !valid
//@ ensures revoked ==> !valid
//@ ensures !hasExpiry ==> !valid
//@ ensures nowUnix >= expiresAtUnix ==> !valid
func IsSessionValid(
	cookieNonEmpty bool,
	revoked bool,
	hasExpiry bool,
	nowUnix int64,
	expiresAtUnix int64,
) (valid bool) {
	if !cookieNonEmpty || revoked || !hasExpiry {
		return false
	}
	return nowUnix < expiresAtUnix
}

// ShouldSlideSession decides whether an active session is within its sliding
// window and returns the new expiry without int64 overflow.
//
//@ requires 0 <= nowUnix && nowUnix < expiresAtUnix
//@ requires 0 <= slideAfterNanos && slideAfterNanos <= ttlNanos
//@ requires nowUnix <= 9223372036854775807 - ttlNanos
//@ ensures slide == (expiresAtUnix - nowUnix <= slideAfterNanos)
//@ ensures slide ==> (nextExpiryUnix == nowUnix + ttlNanos && nextExpiryUnix > nowUnix)
//@ ensures !slide ==> (nextExpiryUnix == expiresAtUnix && nextExpiryUnix > nowUnix)
func ShouldSlideSession(
	nowUnix int64,
	expiresAtUnix int64,
	slideAfterNanos int64,
	ttlNanos int64,
) (slide bool, nextExpiryUnix int64) {
	if expiresAtUnix-nowUnix > slideAfterNanos {
		return false, expiresAtUnix
	}
	return true, nowUnix + ttlNanos
}
