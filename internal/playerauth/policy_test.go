package playerauth

import "testing"

func TestPolicySPOTs(t *testing.T) {
	if !SpotCrossTenantDenied() {
		t.Fatal("SpotCrossTenantDenied failed")
	}
	if !SpotCrossProjectDenied() {
		t.Fatal("SpotCrossProjectDenied failed")
	}
	if !SpotStaleEpochRevokedWithChallenge() {
		t.Fatal("SpotStaleEpochRevokedWithChallenge failed")
	}
	if !SpotOptionalMapsForbiddenToUnauthorized() {
		t.Fatal("SpotOptionalMapsForbiddenToUnauthorized failed")
	}
	if !SpotUnhealthyCacheAlwaysBypasses() {
		t.Fatal("SpotUnhealthyCacheAlwaysBypasses failed")
	}
	if !SpotConcurrentInvalidationBlocksWriteback() {
		t.Fatal("SpotConcurrentInvalidationBlocksWriteback failed")
	}
	if !SpotCacheSizeEvictsAtCapacity() {
		t.Fatal("SpotCacheSizeEvictsAtCapacity failed")
	}
}
