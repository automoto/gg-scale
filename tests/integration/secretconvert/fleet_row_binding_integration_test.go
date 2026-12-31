//go:build integration

package secretconvert_test

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// opensForFleet reports whether the stored api_token of a fleet opens as
// sealed for the given fleet id, apart from the code of the store.
func (d *testDB) opensForFleet(t *testing.T, cred *secretseal.Cipher, projectID, storedIn, fleetID int64) bool {
	t.Helper()
	var cfg map[string]string
	require.NoError(t, json.Unmarshal([]byte(d.fleetConfig(t, storedIn)), &cfg))
	encoded, found := strings.CutPrefix(cfg["api_token"], "ggseal2:")
	if !found {
		return false
	}
	frame, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	ad := secretseal.RowAD("fleets.config", strconv.FormatInt(projectID, 10), strconv.FormatInt(fleetID, 10), "api_token")
	plain, err := cred.OpenRow(frame, ad)
	return err == nil && string(plain) == fleetToken
}

// Two fleets of one project have the same config key: one plain value and
// one value under the legacy key. After the conversion each value opens only
// for its own fleet, and a second start changes nothing.
func TestLoad_should_seal_each_fleet_value_for_its_own_fleet(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "fleets")
	d.skipFleetIDs(t)
	plainFleet := d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)
	legacyFleet := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
	settings := secretconvert.Settings{CredentialEncKey: hexKey(envCredential)}

	// Act
	_, cred, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	afterFirst := d.snapshot(t)
	_, _, err = d.load(t, d.app, settings)
	require.NoError(t, err)

	// Assert
	assert.Equal(t,
		[]any{true, true, false, false, afterFirst},
		[]any{
			d.opensForFleet(t, cred, projectID, plainFleet, plainFleet),
			d.opensForFleet(t, cred, projectID, legacyFleet, legacyFleet),
			d.opensForFleet(t, cred, projectID, plainFleet, legacyFleet),
			d.opensForFleet(t, cred, projectID, legacyFleet, plainFleet),
			d.snapshot(t),
		})
}
