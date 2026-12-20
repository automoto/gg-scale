//go:build pdd_refute_short_key

package auth

// Refuted SPOT: must fail Viper verification because a 16-byte key must never
// be accepted for HMAC-SHA256 signing.
//@ ensures ok
func RefuteShortKeyAccepted() (ok bool) {
	return IsValidSigningKeyLength(16)
}
