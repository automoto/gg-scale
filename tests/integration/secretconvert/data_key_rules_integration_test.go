//go:build integration

package secretconvert_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// seedEachKind adds one TOTP secret of each kind, a Steam key and a fleet
// config value, as the previous release stored them.
func (d *testDB) seedEachKind(t *testing.T) {
	t.Helper()
	tenantID, projectID := d.seedTenant(t, "each-kind")
	d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	sealed, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(totpSecretText))
	require.NoError(t, err)
	d.seedPlayerAccountTOTP(t, sealed)
	d.setSteamKey(t, projectID, []byte(plainSteamKey))
	d.seedFleet(t, tenantID, projectID, "plugin:test", legacyFleetValue(t, envCredential, fleetToken))
}

func TestOpenStore_should_convert_no_row_data_when_a_plain_data_key_row_was_planted(t *testing.T) {
	// Arrange: a writer with the rights of the server role and no root key
	// put a data key of its choice in the store before the first start.
	ctx := context.Background()
	d := newTestDB(t)
	d.seedEachKind(t)
	require.NoError(t, d.app.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO server_secrets (name, value) VALUES ($1, $2)`,
			secretseal.DataKeySecretName, bytes.Repeat([]byte{0x41}, 32))
		return err
	}))
	before := d.snapshot(t)
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(ctx, d.app, root)

	// Assert
	require.ErrorIs(t, err, secretseal.ErrPlainDataKey)
	assert.Equal(t, before, d.snapshot(t))
}

func TestOpenStore_should_stop_the_start_after_the_conversion_when_the_data_key_row_is_lost(t *testing.T) {
	// Arrange
	ctx := context.Background()
	d := newTestDB(t)
	settings := secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)}
	d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	_, _, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	_, err = d.owner.Exec(ctx, `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(ctx, d.app, root)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrDataKeyMissing)
}
