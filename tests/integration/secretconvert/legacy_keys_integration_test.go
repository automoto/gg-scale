//go:build integration

package secretconvert_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretconvert"
)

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

func TestLoad_should_stop_without_the_legacy_keys_while_a_legacy_value_is_left(t *testing.T) {
	// Arrange: a legacy Steam key frame, TOTP secret and fleet value that no
	// start converted yet, and no legacy key set. The Steam key is the case
	// that the previous release could read as plain text.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "legacy-left")
	d.setSteamKey(t, projectID, sealSteam(t, envCredential))
	d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
	before := d.snapshot(t)

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.ErrorIs(t, err, secretconvert.ErrCannotConvert)
	assert.Equal(t, before, d.snapshot(t))
}
