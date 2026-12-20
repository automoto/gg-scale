package steamauth

import "testing"

func TestSteamPolicySPOTs(t *testing.T) {
	if !SpotOnlyExplicitOKAccepted() {
		t.Fatal("SpotOnlyExplicitOKAccepted failed")
	}
}
