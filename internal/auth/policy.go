package auth

// IsValidSigningKeyLength enforces RFC 2104's 32-byte minimum HMAC-SHA256 key
// length so weak keys are rejected at Signer construction.
//
//@ ensures ok == (keyLen >= 32)
func IsValidSigningKeyLength(keyLen int) (ok bool) {
	return keyLen >= 32
}

// CanSignAt enforces that a token's expiry timestamp is strictly in the future
// relative to the signing clock.
//
//@ ensures ok == (expiresAtUnix > nowUnix)
func CanSignAt(nowUnix int64, expiresAtUnix int64) (ok bool) {
	return expiresAtUnix > nowUnix
}

// IsExpiredAt checks whether a token with expiresAtUnix has passed nowUnix
// after accounting for a non-negative clock-skew leeway without int64 overflow.
//
//@ requires 0 <= leewaySeconds
//@ requires expiresAtUnix <= 9223372036854775807 - leewaySeconds
//@ ensures expired == (nowUnix > expiresAtUnix + leewaySeconds)
func IsExpiredAt(nowUnix int64, expiresAtUnix int64, leewaySeconds int64) (expired bool) {
	return nowUnix > expiresAtUnix+leewaySeconds
}
