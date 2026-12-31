//go:build integration

package secretconvert_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretconvert"
)

func TestLoad_should_convert_each_row_at_the_start_with_the_legacy_keys(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedEachKind(t)
	seeded := d.snapshot(t)

	// Act
	_, _, err := d.load(t, d.app, unreadableSettings)

	// Assert
	require.NoError(t, err)
	assert.NotEqual(t, seeded, d.snapshot(t))
}

func TestLoad_should_start_without_the_legacy_keys_when_nothing_is_left_to_convert(t *testing.T) {
	// Arrange: a start with the legacy keys converted each row.
	d := newTestDB(t)
	d.seedEachKind(t)
	_, _, err := d.load(t, d.app, unreadableSettings)
	require.NoError(t, err)
	before := d.snapshot(t)

	// Act
	_, _, err = d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, before, d.snapshot(t))
}

// One kind for each case, so that a row of another kind cannot stop the
// start first and hide a value that is read as plain text. The Steam key is
// the case that the previous release could read as plain text.
func TestLoad_should_stop_without_the_legacy_keys_while_a_legacy_value_is_left(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, d *testDB)
	}{
		{"steam_key", func(t *testing.T, d *testDB) {
			_, projectID := d.seedTenant(t, "legacy-steam")
			d.setSteamKey(t, projectID, sealSteam(t, envCredential))
		}},
		{"control_panel_totp", func(t *testing.T, d *testDB) {
			d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
		}},
		{"fleet_value", func(t *testing.T, d *testDB) {
			tenantID, projectID := d.seedTenant(t, "legacy-fleet")
			d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: a legacy value that no start converted yet, and no
			// legacy key set.
			d := newTestDB(t)
			tc.seed(t, d)
			before := d.snapshot(t)

			// Act
			_, _, err := d.load(t, d.app, secretconvert.Settings{})

			// Assert
			require.ErrorIs(t, err, secretconvert.ErrCannotConvert)
			assert.Equal(t, before, d.snapshot(t))
		})
	}
}
