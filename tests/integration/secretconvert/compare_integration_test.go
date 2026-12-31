//go:build integration

package secretconvert_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// compareCase is a row that a request changes while the conversion waits on
// its lock.
type compareCase struct {
	name string
	// seed adds the row and returns the statement and the arguments of the
	// request, and the check that reads the result.
	seed func(t *testing.T, d *testDB) (sql string, args []any, check func(tf *twofactor.Cipher, cred *secretseal.Cipher) any, want any)
}

const newerSecret = "NEWERSECRETVALUE"
const newerSteamKey = "fedcba9876543210fedcba9876543210"

func compareCases() []compareCase {
	return []compareCase{
		{"control_panel_user_totp", func(t *testing.T, d *testDB) (string, []any, func(*twofactor.Cipher, *secretseal.Cipher) any, any) {
			id := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
			newer, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(newerSecret))
			require.NoError(t, err)
			return `UPDATE control_panel_user_totp SET secret_enc = $2 WHERE control_panel_user_id = $1`, []any{id, newer},
				func(tf *twofactor.Cipher, _ *secretseal.Cipher) any { return openTOTP(t, tf, d, id) }, newerSecret
		}},
		{"player_account_totp", func(t *testing.T, d *testDB) (string, []any, func(*twofactor.Cipher, *secretseal.Cipher) any, any) {
			first, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(totpSecretText))
			require.NoError(t, err)
			id := d.seedPlayerAccountTOTP(t, first)
			newer, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(newerSecret))
			require.NoError(t, err)
			return `UPDATE player_account_totp SET secret_enc = $2 WHERE player_account_id = $1::uuid`, []any{id, newer},
				func(tf *twofactor.Cipher, _ *secretseal.Cipher) any {
					plain, err := tf.DecryptFor(d.playerSecret(t, id), twofactor.PlayerAccountSecretAD(uuid.MustParse(id)))
					require.NoError(t, err)
					return string(plain)
				}, newerSecret
		}},
		{"projects", func(t *testing.T, d *testDB) (string, []any, func(*twofactor.Cipher, *secretseal.Cipher) any, any) {
			_, projectID := d.seedTenant(t, "compare")
			d.setSteamKey(t, projectID, sealSteam(t, envCredential))
			return `UPDATE projects SET steam_web_api_key = $2 WHERE id = $1`, []any{projectID, []byte(newerSteamKey)},
				func(_ *twofactor.Cipher, cred *secretseal.Cipher) any { return openSteam(t, cred, d, projectID) }, newerSteamKey
		}},
		{"fleets_same_key", func(t *testing.T, d *testDB) (string, []any, func(*twofactor.Cipher, *secretseal.Cipher) any, any) {
			tenantID, projectID := d.seedTenant(t, "compare")
			id := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
			return `UPDATE fleets SET config = jsonb_build_object('api_token', $2::text) WHERE id = $1`, []any{id, "tok-NEWER"},
				func(_ *twofactor.Cipher, cred *secretseal.Cipher) any {
					return readFleetToken(t, cred, d, tenantID, id)
				}, "tok-NEWER"
		}},
		{"fleets_other_key", func(t *testing.T, d *testDB) (string, []any, func(*twofactor.Cipher, *secretseal.Cipher) any, any) {
			tenantID, projectID := d.seedTenant(t, "compare")
			id := d.seedFleet(t, tenantID, projectID, "plugin:x", legacyFleetValue(t, envCredential, fleetToken))
			return `UPDATE fleets SET config = config || '{"region": "SBG"}'::jsonb WHERE id = $1`, []any{id},
				func(_ *twofactor.Cipher, cred *secretseal.Cipher) any {
					f := readFleet(t, cred, d, tenantID, id)
					raw, err := json.Marshal(f)
					require.NoError(t, err)
					return string(raw)
				}, `{"api_token":"` + fleetToken + `","region":"SBG"}`
		}},
	}
}

func TestLoad_should_keep_the_value_that_a_request_wrote_between_the_read_and_the_write(t *testing.T) {
	for _, tc := range compareCases() {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange: a transaction writes a newer value and holds the row
			// lock. The conversion reads the old committed value, and its
			// compare waits on the lock.
			d := newTestDB(t)
			sql, args, check, want := tc.seed(t, d)
			ctx := context.Background()
			tx, err := d.owner.Begin(ctx)
			require.NoError(t, err)
			// Runs before the pools close, so a failed wait does not hang
			// the test.
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			_, err = tx.Exec(ctx, sql, args...)
			require.NoError(t, err)
			type result struct {
				tf   *twofactor.Cipher
				cred *secretseal.Cipher
				err  error
			}
			done := make(chan result, 1)
			store := d.openRootStore(t)
			go func() {
				tf, cred, err := secretconvert.Load(ctx, d.app, store, secretconvert.Settings{
					TwoFactorEncKey: hexKey(envTwoFactor), CredentialEncKey: hexKey(envCredential), BatchSize: 50,
				}, quietLogger())
				done <- result{tf, cred, err}
			}()

			// Act
			d.waitForLockWait(t)
			require.NoError(t, tx.Commit(ctx))
			r := <-done

			// Assert
			require.NoError(t, r.err)
			assert.Equal(t, want, check(r.tf, r.cred))
		})
	}
}
