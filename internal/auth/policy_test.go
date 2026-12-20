package auth

import "testing"

func TestAuthPolicySPOTs(t *testing.T) {
	if !SpotShortSigningKeyRejected() {
		t.Fatal("SpotShortSigningKeyRejected failed")
	}
	if !SpotNonFutureExpiryRejected() {
		t.Fatal("SpotNonFutureExpiryRejected failed")
	}
	if !SpotLeewayBoundaryChecked() {
		t.Fatal("SpotLeewayBoundaryChecked failed")
	}
}
