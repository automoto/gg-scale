//go:build pdd_refute_revoked

package controlpanel

// Refuted SPOT: must fail Viper verification because a revoked control panel
// session can never be valid.
//@ ensures valid
func RefuteRevokedSessionValid() (valid bool) {
	return IsSessionValid(true, true, true, 100, 200)
}
