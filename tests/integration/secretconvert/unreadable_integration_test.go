//go:build integration

package secretconvert_test

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// unreadableSeed has a readable and an unreadable row in two tables.
type unreadableSeed struct {
	goodTOTP, badTOTP     int64
	badTOTPBytes          []byte
	tenantID, goodProject int64
	badFleet              int64
	badFleetConfig        string
}

func seedUnreadable(t *testing.T, d *testDB) unreadableSeed {
	t.Helper()
	var s unreadableSeed
	s.goodTOTP = d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	s.badTOTP = d.seedControlPanelTOTP(t, sealTOTP(t, otherKey))
	s.badTOTPBytes = d.controlPanelSecret(t, s.badTOTP)
	s.tenantID, s.goodProject = d.seedTenant(t, "mixed")
	d.setSteamKey(t, s.goodProject, sealSteam(t, envCredential))
	s.badFleet = d.seedFleet(t, s.tenantID, s.goodProject, "plugin:x", legacyFleetValue(t, otherKey, fleetToken))
	s.badFleetConfig = d.fleetConfig(t, s.badFleet)
	return s
}

var unreadableSettings = secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), CredentialEncKey: hexKey(envCredential)}

func TestLoad_should_stop_after_converting_each_readable_row_when_rows_do_not_convert(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	s := seedUnreadable(t, d)
	logger, logs := capturedLogger()

	// Act
	_, _, err := d.loadLogged(t, d.app, unreadableSettings, logger)

	// Assert
	require.ErrorIs(t, err, secretconvert.ErrCannotConvert)
	msg := err.Error()
	assert.Equal(t,
		[]any{true, true, true, true, true, true, true, true, false, false, true, true, 2, false},
		[]any{
			strings.Contains(msg, "control_panel_user_totp: 1 row (ids "+itoa(s.badTOTP)+";"),
			strings.Contains(msg, "fleets: 1 row (ids "+itoa(s.badFleet)+";"),
			strings.Contains(msg, "TWO_FACTOR_ENC_KEY"),
			strings.Contains(msg, "CREDENTIAL_ENC_KEY"),
			strings.Contains(msg, "SECRET_CONVERSION_SKIP_UNREADABLE"),
			strings.Contains(msg, "message authentication failed"),
			secretseal.IsDataFrame(d.controlPanelSecret(t, s.goodTOTP)),
			secretseal.IsDataFrame(d.steamKey(t, s.goodProject)),
			strings.Contains(msg, hex.EncodeToString(s.badTOTPBytes)) || strings.Contains(msg, fleetToken),
			strings.Contains(logs.text(), fleetToken),
			assert.ObjectsAreEqual(s.badTOTPBytes, d.controlPanelSecret(t, s.badTOTP)),
			s.badFleetConfig == d.fleetConfig(t, s.badFleet),
			len(logs.records(t, "ERROR")),
			// The config key is tenant text: no cause names it.
			strings.Contains(msg, "api_token") || strings.Contains(logs.text(), "api_token"),
		})
}

func TestLoad_should_start_and_leave_rows_that_do_not_convert_when_told_to_skip_them(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	s := seedUnreadable(t, d)
	logger, logs := capturedLogger()
	settings := unreadableSettings
	settings.SkipUnreadable = true

	// Act
	_, _, err := d.loadLogged(t, d.app, settings, logger)

	// Assert
	require.NoError(t, err)
	var warned []string
	for _, r := range logs.records(t, "WARN") {
		warned = append(warned, r["table"].(string)+":"+r["ids"].(string))
	}
	assert.Equal(t,
		[]any{s.badTOTPBytes, s.badFleetConfig, []string{"control_panel_user_totp:" + itoa(s.badTOTP), "fleets:" + itoa(s.badFleet)}},
		[]any{d.controlPanelSecret(t, s.badTOTP), d.fleetConfig(t, s.badFleet), warned})
}

func TestLoad_should_refuse_a_skipped_row_at_request_time(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	s := seedUnreadable(t, d)
	_, badProject := d.seedTenant(t, "bad-steam")
	d.setSteamKey(t, badProject, sealSteam(t, otherKey))
	settings := unreadableSettings
	settings.SkipUnreadable = true
	tf, cred, err := d.load(t, d.app, settings)
	require.NoError(t, err)

	// Act
	_, totpErr := tf.DecryptFor(d.controlPanelSecret(t, s.badTOTP), twofactor.ControlPanelSecretAD(s.badTOTP))
	steamKey, steamErr := projectadmin.OpenSteamKey(cred, badProject, d.steamKey(t, badProject))
	ctx := db.WithTenant(context.Background(), s.tenantID)
	f, err := fleet.NewPostgresFleetStore(d.app, cred).GetByID(ctx, s.badFleet)
	require.NoError(t, err)
	// An allocation and a plugin cleanup read the config through
	// OpenedConfig, so the plugin is not called with an empty value.
	_, fleetErr := f.OpenedConfig(ctx)

	// Assert
	assert.Equal(t,
		[]any{true, true, 0, "", true},
		[]any{totpErr != nil, steamErr != nil, len(steamKey), f.Config["api_token"], errors.Is(fleetErr, fleet.ErrConfigNotOpened)})
}

func TestLoad_should_report_the_class_of_a_fleet_value_that_is_not_a_string(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "number")
	var id int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config) VALUES ($1, $2, 'n', 'plugin:x', '{"tenant_typed_key": 7}') RETURNING id`,
		tenantID, projectID).Scan(&id))

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.Error(t, err)
	assert.Equal(t, []bool{true, false},
		[]bool{strings.Contains(err.Error(), "a value is not a string"), strings.Contains(err.Error(), "tenant_typed_key")})
}

// The skip setting is read by the conversion, and OpenStore opens each
// server_secrets row before it, so no setting can skip such a row.
func TestOpenStore_should_stop_on_a_server_secrets_row_that_does_not_open_before_the_conversion(t *testing.T) {
	// Arrange: a data key row that the root key does not open.
	d := newTestDB(t)
	d.openRootStore(t)
	sealed, err := legacyCredential(t, otherKey).EncryptWithAD(otherKey, secretseal.ServerSecretAD(secretseal.DataKeySecretName))
	require.NoError(t, err)
	_, err = d.owner.Exec(context.Background(), `INSERT INTO server_secrets (name, value_enc) VALUES ($1, $2)`, secretseal.DataKeySecretName, sealed)
	require.NoError(t, err)

	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)

	// Act: the store opens each server_secrets row before the conversion
	// and its setting exist.
	_, err = secretseal.OpenStore(context.Background(), d.app, root)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
}

func TestLoad_should_convert_soft_deleted_projects_and_fleets(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "deleted")
	d.setSteamKey(t, projectID, sealSteam(t, envCredential))
	fleetID := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
	_, err := d.owner.Exec(context.Background(), `UPDATE fleets SET deleted_at = now() WHERE id = $1`, fleetID)
	require.NoError(t, err)
	_, err = d.owner.Exec(context.Background(), `UPDATE projects SET deleted_at = now() WHERE id = $1`, projectID)
	require.NoError(t, err)

	// Act
	_, _, err = d.load(t, d.app, unreadableSettings)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true}, []bool{secretseal.IsDataFrame(d.steamKey(t, projectID)), isDataFleetConfig(d.fleetConfig(t, fleetID))})
}

func TestLoad_should_not_change_an_agones_value_that_looks_sealed(t *testing.T) {
	// Arrange: a tenant can type any text in an Agones config.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "typed")
	one := d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "ggseal1:typed")
	two := d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "ggseal2:typed")
	before := []string{d.fleetConfig(t, one), d.fleetConfig(t, two)}

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, before, []string{d.fleetConfig(t, one), d.fleetConfig(t, two)})
}

func TestLoad_should_stop_before_any_write_when_the_tenant_function_owner_cannot_bypass_row_level_security(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	_, projectID := d.seedTenant(t, "hidden")
	d.setSteamKey(t, projectID, sealSteam(t, envCredential))
	_, err := d.owner.Exec(context.Background(), `
		DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'no_bypass_owner') THEN
				CREATE ROLE no_bypass_owner NOLOGIN NOSUPERUSER NOBYPASSRLS;
			END IF;
		END $$;
		ALTER FUNCTION secret_conversion_tenants(bigint, integer) OWNER TO no_bypass_owner;`)
	require.NoError(t, err)
	d.openRootStore(t)
	before := d.snapshot(t)

	// Act
	_, _, err = d.load(t, d.app, unreadableSettings)

	// Assert
	require.ErrorContains(t, err, "ALTER ROLE no_bypass_owner BYPASSRLS")
	// OpenStore has sealed server_secrets by then, so the text must not say
	// that nothing was written.
	require.ErrorContains(t, err, "no row data was written")
	assert.Equal(t, []any{before, false}, []any{d.snapshot(t), d.hasSecretRow(t, secretseal.DataKeySecretName)})
}
