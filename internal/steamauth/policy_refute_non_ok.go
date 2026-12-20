//go:build pdd_refute_non_ok

package steamauth

// Refuted SPOT: must fail Viper verification because a non-OK Valve verdict
// must never be accepted.
//@ ensures accepted
func RefuteNonOKVerdictAccepted() (accepted bool) {
	return ClassifySteamVerdict(200, false, true, true, false) == 0
}
