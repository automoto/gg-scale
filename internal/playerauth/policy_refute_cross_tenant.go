//go:build pdd_refute_cross_tenant

package playerauth

// Refuted SPOT: must fail Viper verification because a token from tenant 20
// can never be admitted under tenant 10.
//@ ensures admitted
func RefuteCrossTenantAdmitted() (admitted bool) {
	status, _ := EvaluateAdmission(10, 20, false, 0, 0, true, false, false, 1, 1)
	return status == 0
}
