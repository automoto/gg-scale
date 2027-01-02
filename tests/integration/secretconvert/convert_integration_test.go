//go:build integration

package secretconvert_test

import (
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

func base64Std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// sealTOTP seals the test TOTP secret as the previous release did.
func sealTOTP(t *testing.T, key []byte) func(int64) []byte {
	return func(int64) []byte {
		sealed, err := legacyTwoFactor(t, key).Encrypt([]byte(totpSecretText))
		require.NoError(t, err)
		return sealed
	}
}

func sealSteam(t *testing.T, key []byte) []byte {
	t.Helper()
	sealed, err := legacyCredential(t, key).Encrypt([]byte(plainSteamKey))
	require.NoError(t, err)
	return sealed
}

func openTOTP(t *testing.T, tf *twofactor.Cipher, d *testDB, id int64) string {
	t.Helper()
	plain, err := tf.DecryptFor(d.controlPanelSecret(t, id), twofactor.ControlPanelSecretAD(id))
	require.NoError(t, err)
	return string(plain)
}

func openSteam(t *testing.T, cred *secretseal.Cipher, d *testDB, projectID int64) string {
	t.Helper()
	plain, err := projectadmin.OpenSteamKey(cred, projectID, d.steamKey(t, projectID))
	require.NoError(t, err)
	return string(plain)
}

func readFleetToken(t *testing.T, cred *secretseal.Cipher, d *testDB, tenantID, fleetID int64) string {
	t.Helper()
	f, err := fleet.NewPostgresFleetStore(d.app, cred).GetByID(db.WithTenant(context.Background(), tenantID), fleetID)
	require.NoError(t, err)
	return f.Config["api_token"]
}

func TestLoad_should_convert_a_totp_secret_under_the_environment_legacy_key(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	id := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))

	// Act
	tf, _, err := d.load(t, d.app, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, totpSecretText, openTOTP(t, tf, d, id))
}

func TestLoad_should_convert_a_totp_secret_under_the_database_legacy_key(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedLegacyKeyRow(t, "two_factor_enc_key", dbTwoFactor)
	id := d.seedControlPanelTOTP(t, sealTOTP(t, dbTwoFactor))

	// Act
	tf, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, totpSecretText, openTOTP(t, tf, d, id))
}

func TestLoad_should_convert_rows_under_each_legacy_key_when_both_are_present(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedLegacyKeyRow(t, "two_factor_enc_key", dbTwoFactor)
	d.seedLegacyKeyRow(t, "credential_enc_key", dbCredential)
	envTOTP := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	dbTOTP := d.seedControlPanelTOTP(t, sealTOTP(t, dbTwoFactor))
	_, envProject := d.seedTenant(t, "env")
	_, dbProject := d.seedTenant(t, "db")
	d.setSteamKey(t, envProject, sealSteam(t, envCredential))
	d.setSteamKey(t, dbProject, sealSteam(t, dbCredential))

	// Act
	tf, cred, err := d.load(t, d.app, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), CredentialEncKey: hexKey(envCredential)})

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]string{totpSecretText, totpSecretText, plainSteamKey, plainSteamKey},
		[]string{openTOTP(t, tf, d, envTOTP), openTOTP(t, tf, d, dbTOTP), openSteam(t, cred, d, envProject), openSteam(t, cred, d, dbProject)})
}

func TestLoad_should_convert_a_player_account_totp_secret(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	sealed, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(totpSecretText))
	require.NoError(t, err)
	id := d.seedPlayerAccountTOTP(t, sealed)

	// Act
	tf, _, err := d.load(t, d.app, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)})

	// Assert
	require.NoError(t, err)
	plain, err := tf.DecryptFor(d.playerSecret(t, id), twofactor.PlayerAccountSecretAD(uuid.MustParse(id)))
	require.NoError(t, err)
	assert.Equal(t, totpSecretText, string(plain))
}

func TestLoad_should_convert_plain_and_legacy_steam_keys_and_fleet_values(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "plain")
	_, sealedProject := d.seedTenant(t, "sealed")
	d.setSteamKey(t, projectID, []byte(plainSteamKey))
	d.setSteamKey(t, sealedProject, sealSteam(t, envCredential))
	plainFleet := d.seedFleet(t, tenantID, projectID, "plugin", fleetToken)
	sealedFleet := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))

	// Act
	_, cred, err := d.load(t, d.app, secretconvert.Settings{CredentialEncKey: hexKey(envCredential)})

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]string{plainSteamKey, plainSteamKey, fleetToken, fleetToken},
		[]string{openSteam(t, cred, d, projectID), openSteam(t, cred, d, sealedProject), readFleetToken(t, cred, d, tenantID, plainFleet), readFleetToken(t, cred, d, tenantID, sealedFleet)})
}

func TestLoad_should_not_change_an_agones_fleet(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "agones")
	id := d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "plain-name")
	before := d.fleetConfig(t, id)

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, before, d.fleetConfig(t, id))
}

func TestLoad_should_change_nothing_at_a_second_run_with_nothing_left(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "again")
	d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	d.setSteamKey(t, projectID, sealSteam(t, envCredential))
	d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)
	settings := secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), CredentialEncKey: hexKey(envCredential)}
	_, _, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	before := d.snapshot(t)

	// Act
	_, _, err = d.load(t, d.app, settings)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, before, d.snapshot(t))
}

func TestLoad_should_keep_a_fleet_value_that_a_host_of_the_previous_release_wrote_again(t *testing.T) {
	// Arrange: the first start converts the value. A host of the previous
	// release that still runs then renames the fleet. It reads the converted
	// value as plain text, because the value has no ggseal1: prefix, and seals
	// that text again under the legacy key.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "old-host")
	d.skipFleetIDs(t)
	id := d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)
	settings := secretconvert.Settings{CredentialEncKey: hexKey(envCredential)}
	_, _, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	var converted string
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT config->>'api_token' FROM fleets WHERE id = $1`, id).Scan(&converted))
	_, err = d.owner.Exec(context.Background(),
		`UPDATE fleets SET config = jsonb_build_object('api_token', $2::text) WHERE id = $1`,
		id, legacyFleetValue(t, envCredential, converted))
	require.NoError(t, err)

	// Act: the next start converts again, then a server is allocated.
	_, cred, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	backend := &configRecorder{}
	mgr := fleet.NewManager(fleet.NewPostgresStore(d.app), fleet.NewPostgresFleetStore(d.app, cred), backend,
		fleet.ManagerOptions{Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{}})
	_, err = mgr.Allocate(db.WithTenant(context.Background(), tenantID), fleet.AllocationRequest{
		TenantID: tenantID, ProjectID: projectID, FleetID: id, Region: "local", Capacity: 1,
	})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, fleetToken, backend.got["api_token"])
}

// configRecorder is a plugin backend that keeps the config of the last
// allocation.
type configRecorder struct{ got map[string]string }

func (*configRecorder) Name() string { return "plugin:x" }

func (b *configRecorder) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.got = req.Config
	return &fleet.Allocation{BackendRef: "ref-1", Address: "127.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func (*configRecorder) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

func (*configRecorder) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return fleet.StatusAllocated, nil
}

func (*configRecorder) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (*configRecorder) HealthCheck(context.Context, *fleet.Connection) error { return nil }

func TestRun_should_count_nothing_at_a_second_run_with_nothing_left(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	settings := secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)}
	_, _, err := d.load(t, d.app, settings)
	require.NoError(t, err)
	keys := d.keys(t, settings)

	// Act
	got, err := secretconvert.Run(context.Background(), d.app, keys, secretconvert.Options{BatchSize: 50}, quietLogger())

	// Assert
	require.NoError(t, err)
	assert.Equal(t, secretconvert.Result{"control_panel_user_totp": 0, "player_account_totp": 0, "projects": 0, "fleets": 0}, got)
}

func TestLoad_should_stop_when_the_row_changes_at_each_read(t *testing.T) {
	// Arrange: a trigger turns each write of the row into no change, so each
	// compare changes 0 rows.
	d := newTestDB(t)
	id := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	ctx := context.Background()
	_, err := d.owner.Exec(ctx, `
		CREATE FUNCTION keep_totp() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
		CREATE TRIGGER keep_totp BEFORE UPDATE ON control_panel_user_totp FOR EACH ROW EXECUTE FUNCTION keep_totp();`)
	require.NoError(t, err)
	before := d.snapshot(t)

	// Act
	_, _, err = d.load(t, d.app, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)})

	// Assert
	require.EqualError(t, err, "secret conversion: table control_panel_user_totp row "+itoa(id)+": the row changed at each read")
	assert.Equal(t, before, d.snapshot(t))
}

func TestLoad_should_end_complete_after_a_crash_in_the_middle(t *testing.T) {
	// Arrange: the first run stops at the start of its second batch write.
	d := newTestDB(t)
	var ids []int64
	for range 25 {
		ids = append(ids, d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor)))
	}
	settings := secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), BatchSize: 10}
	ctx, cancel := context.WithCancel(context.Background())
	writes := 0
	d.hook.set(func(_ context.Context, sql string) {
		if isStatement(sql, "ConvertControlPanelTOTPSecrets") {
			writes++
			if writes == 2 {
				cancel()
			}
		}
	})
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)
	store, err := secretseal.OpenStore(context.Background(), d.app, root)
	require.NoError(t, err)
	_, _, err = secretconvert.Load(ctx, d.app, store, settings, quietLogger())
	require.Error(t, err)
	d.hook.set(nil)
	require.Equal(t, 10, d.countDataFrames(t), "the first batch is written, the second is not")

	// Act
	tf, _, err := d.load(t, d.app, settings)

	// Assert
	require.NoError(t, err)
	opened := 0
	for _, id := range ids {
		if openTOTP(t, tf, d, id) == totpSecretText {
			opened++
		}
	}
	assert.Equal(t, 25, opened)
}

func TestLoad_should_end_correct_when_two_hosts_start_at_the_same_time(t *testing.T) {
	// Arrange: no lock is taken; the compare of each write gives the safety.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "both")
	var ids []int64
	for range 120 {
		ids = append(ids, d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor)))
	}
	d.setSteamKey(t, projectID, sealSteam(t, envCredential))
	fleetID := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
	settings := secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), CredentialEncKey: hexKey(envCredential), BatchSize: 7}
	other := d.appPool(t)
	type result struct {
		tf   *twofactor.Cipher
		cred *secretseal.Cipher
		err  error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, pool := range []*db.Pool{d.app, other} {
		store := openStoreOn(t, pool)
		go func() {
			<-start
			tf, cred, err := secretconvert.Load(context.Background(), pool, store, settings, quietLogger())
			results <- result{tf, cred, err}
		}()
	}

	var mu sync.Mutex
	rereads, lists := 0, 0
	d.hook.set(func(_ context.Context, sql string) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case isStatement(sql, "GetControlPanelTOTPSecrets"):
			rereads++
		case isStatement(sql, "ListControlPanelTOTPToConvert"):
			lists++
		}
	})

	// Act
	close(start)
	a, b := <-results, <-results
	d.hook.set(nil)

	// Assert
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	opened := 0
	for _, id := range ids {
		if openTOTP(t, a.tf, d, id) == totpSecretText && openTOTP(t, b.tf, d, id) == totpSecretText {
			opened++
		}
	}
	// A batch whose compare lost is read again in one statement, not one
	// statement for each row.
	assert.Equal(t,
		[]any{120, plainSteamKey, fleetToken, true},
		[]any{opened, openSteam(t, b.cred, d, projectID), readFleetToken(t, a.cred, d, tenantID, fleetID), rereads <= lists})
}

func TestLoad_should_convert_a_few_thousand_rows_in_batches(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedManyControlPanelTOTP(t, 2500, envTwoFactor)
	writes, lists := 0, 0
	d.hook.set(func(_ context.Context, sql string) {
		switch {
		case isStatement(sql, "ConvertControlPanelTOTPSecrets"):
			writes++
		case isStatement(sql, "ListControlPanelTOTPToConvert"):
			lists++
		}
	})

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), BatchSize: 500})

	// Assert
	require.NoError(t, err)
	d.hook.set(nil)
	assert.Equal(t, []int{5, 6, 2500}, []int{writes, lists, d.countDataFrames(t)})
}

func TestLoad_should_make_new_writes_in_the_data_format(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "new")
	_, cred, err := d.load(t, d.app, secretconvert.Settings{})
	require.NoError(t, err)
	ctx := db.WithTenant(context.Background(), tenantID)
	actor := projectadmin.Actor{TokenID: 1, TokenCreatorID: 1}

	// Act
	require.NoError(t, projectadmin.SetSteamAuth(ctx, d.app, cred, tenantID, projectID, "480", plainSteamKey, actor))
	f, err := fleet.NewPostgresFleetStore(d.app, cred).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "new", Backend: "plugin:x", Config: map[string]string{"api_token": fleetToken},
	}, actor)
	require.NoError(t, err)

	// Assert
	assert.Equal(t,
		[]any{true, true, plainSteamKey, fleetToken},
		[]any{secretseal.IsDataFrame(d.steamKey(t, projectID)), isDataFleetConfig(d.fleetConfig(t, f.ID)), openSteam(t, cred, d, projectID), readFleetToken(t, cred, d, tenantID, f.ID)})
}

func TestLoad_should_not_read_a_plain_value_after_the_conversion(t *testing.T) {
	// Arrange: a plain value written after the conversion, as a host that
	// must not run would write it.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "late")
	_, cred, err := d.load(t, d.app, secretconvert.Settings{})
	require.NoError(t, err)
	d.setSteamKey(t, projectID, []byte(plainSteamKey))
	fleetID := d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)

	// Act
	_, steamErr := projectadmin.OpenSteamKey(cred, projectID, d.steamKey(t, projectID))
	token := readFleetToken(t, cred, d, tenantID, fleetID)

	// Assert
	assert.Equal(t, []any{true, ""}, []any{steamErr != nil, token})
}

func TestLoad_should_keep_the_previous_behavior_with_no_root_key(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "plain")
	id := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	d.setSteamKey(t, projectID, []byte(plainSteamKey))
	fleetID := d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)
	before := d.snapshot(t)

	// Act
	tf, cred, err := secretconvert.Load(context.Background(), d.app, d.openPlainStore(t),
		secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor), BatchSize: 50}, quietLogger())

	// Assert
	require.NoError(t, err)
	secret, err := tf.Decrypt(d.controlPanelSecret(t, id))
	require.NoError(t, err)
	assert.Equal(t,
		[]any{before, totpSecretText, plainSteamKey, fleetToken, false},
		[]any{d.snapshot(t), string(secret), openSteam(t, cred, d, projectID), readFleetToken(t, cred, d, tenantID, fleetID), d.hasSecretRow(t, secretseal.DataKeySecretName)})
}

func TestLoad_should_not_make_a_legacy_key_row_with_a_root_key(t *testing.T) {
	// Arrange
	d := newTestDB(t)

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []bool{false, false, true},
		[]bool{d.hasSecretRow(t, "two_factor_enc_key"), d.hasSecretRow(t, "credential_enc_key"), d.hasSecretRow(t, secretseal.DataKeySecretName)})
}

func TestLoad_should_not_open_a_tenant_transaction_when_nothing_is_left(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	for _, name := range []string{"a", "b", "c"} {
		tenantID, projectID := d.seedTenant(t, name)
		d.setSteamKey(t, projectID, []byte(plainSteamKey))
		d.seedFleet(t, tenantID, projectID, "plugin:x", fleetToken)
	}
	_, _, err := d.load(t, d.app, secretconvert.Settings{})
	require.NoError(t, err)
	tenantLists, tableLists := 0, 0
	d.hook.set(func(_ context.Context, sql string) {
		switch {
		case isStatement(sql, "ListSecretConversionTenants"):
			tenantLists++
		case isStatement(sql, "ListProjectSteamKeysToConvert"), isStatement(sql, "ListFleetConfigsToConvert"):
			tableLists++
		}
	})

	// Act
	_, _, err = d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	d.hook.set(nil)
	assert.Equal(t, []int{1, 0}, []int{tenantLists, tableLists})
}

func readFleet(t *testing.T, cred *secretseal.Cipher, d *testDB, tenantID, fleetID int64) map[string]string {
	t.Helper()
	f, err := fleet.NewPostgresFleetStore(d.app, cred).GetByID(db.WithTenant(context.Background(), tenantID), fleetID)
	require.NoError(t, err)
	return f.Config
}
