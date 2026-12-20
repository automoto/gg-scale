//go:build pdd_refute_unhealthy_cache

package playerauth

// Refuted SPOT: must fail Viper verification because an unhealthy cache must
// never return a cache hit.
//@ ensures hit
func RefuteUnhealthyCacheHit() (hit bool) {
	return CanUseCachedEpoch(60000000000, false, true, 100, 200, true, 1, 1)
}
