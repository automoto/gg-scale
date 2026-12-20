package controlpanel

import "testing"

func TestSessionPolicySPOTs(t *testing.T) {
	if !SpotRevokedOrExpiredSessionRejected() {
		t.Fatal("SpotRevokedOrExpiredSessionRejected failed")
	}
	if !SpotSlidingWindowExtendsOnlyNearExpiry() {
		t.Fatal("SpotSlidingWindowExtendsOnlyNearExpiry failed")
	}
}
