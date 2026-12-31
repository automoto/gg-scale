//go:build integration

package secretconvert_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretconvert"
)

// argsRecorder keeps the arguments of each statement of one name. Postgres
// writes the arguments of a statement to its log with log_min_duration_statement,
// log_statement = mod or auto_explain, so a secret must never be one.
type argsRecorder struct {
	mu   sync.Mutex
	name string
	args [][]any
}

func (r *argsRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if isStatement(data.SQL, r.name) {
		r.mu.Lock()
		r.args = append(r.args, data.Args)
		r.mu.Unlock()
	}
	return ctx
}

func (r *argsRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// sentSecret reports whether secret is in an argument of a recorded
// statement, also inside an array or a JSON text. It fails the test when no
// statement of the name ran, so the check is never empty.
func (r *argsRecorder) sentSecret(t *testing.T, secret []byte) bool {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.args, "no %s statement ran", r.name)
	for _, args := range r.args {
		for _, a := range args {
			if containsSecret(a, secret) {
				return true
			}
		}
	}
	return false
}

func containsSecret(arg any, secret []byte) bool {
	switch v := arg.(type) {
	case []byte:
		return bytes.Contains(v, secret)
	case string:
		return strings.Contains(v, string(secret))
	case [][]byte:
		for _, b := range v {
			if bytes.Contains(b, secret) {
				return true
			}
		}
		return false
	case []string:
		for _, s := range v {
			if strings.Contains(s, string(secret)) {
				return true
			}
		}
		return false
	default:
		return strings.Contains(fmt.Sprint(v), string(secret))
	}
}

// recordingPool opens a pool that runs as ggscale_app and records the
// arguments of the statement name.
func (d *testDB) recordingPool(t *testing.T, name string) (*db.Pool, *argsRecorder) {
	t.Helper()
	rec := &argsRecorder{name: name}
	cfg, err := pgxpool.ParseConfig(d.dsn)
	require.NoError(t, err)
	cfg.ConnConfig.Tracer = rec
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app), rec
}

func TestConvertProjectSteamKeys_should_not_send_the_plain_key_as_an_argument(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	_, projectID := d.seedTenant(t, "bind-steam")
	d.setSteamKey(t, projectID, []byte(plainSteamKey))
	pool, rec := d.recordingPool(t, "ConvertProjectSteamKeys")

	// Act
	_, _, err := d.load(t, pool, secretconvert.Settings{})
	require.NoError(t, err)

	// Assert
	assert.False(t, rec.sentSecret(t, []byte(plainSteamKey)))
}

func TestConvertFleetConfigs_should_not_send_a_plain_config_value_as_an_argument(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "bind-fleet")
	d.seedFleet(t, tenantID, projectID, "plugin", fleetToken)
	pool, rec := d.recordingPool(t, "ConvertFleetConfigs")

	// Act
	_, _, err := d.load(t, pool, secretconvert.Settings{})
	require.NoError(t, err)

	// Assert
	assert.False(t, rec.sentSecret(t, []byte(fleetToken)))
}

func TestConvertControlPanelTOTPSecrets_should_not_send_the_old_value_as_an_argument(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	id := d.seedControlPanelTOTP(t, sealTOTP(t, envTwoFactor))
	old := d.controlPanelSecret(t, id)
	pool, rec := d.recordingPool(t, "ConvertControlPanelTOTPSecrets")

	// Act
	_, _, err := d.load(t, pool, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)})
	require.NoError(t, err)

	// Assert
	assert.False(t, rec.sentSecret(t, old))
}

func TestConvertPlayerAccountTOTPSecrets_should_not_send_the_old_value_as_an_argument(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	sealed, err := legacyTwoFactor(t, envTwoFactor).Encrypt([]byte(totpSecretText))
	require.NoError(t, err)
	d.seedPlayerAccountTOTP(t, sealed)
	pool, rec := d.recordingPool(t, "ConvertPlayerAccountTOTPSecrets")

	// Act
	_, _, err = d.load(t, pool, secretconvert.Settings{TwoFactorEncKey: hexKey(envTwoFactor)})
	require.NoError(t, err)

	// Assert
	assert.False(t, rec.sentSecret(t, sealed))
}

func TestLoad_should_convert_a_fleet_config_whose_stored_text_jsonb_normalized(t *testing.T) {
	// Arrange: jsonb sorts the keys and drops the spaces of this text, and
	// the values hold a quote, a backslash and a character that is not
	// ASCII. The compare hashes the stored text that the read returned.
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "bind-jsonb")
	var id int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		 VALUES ($1, $2, 'jsonb-text', 'plugin', $3::jsonb) RETURNING id`,
		tenantID, projectID, `{ "zone" :  "gra-\u00e9t\u00e9",   "api_token":"tok-\"quoted\"-back\\slash" }`).Scan(&id))

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.True(t, isDataFleetConfig(d.fleetConfig(t, id)))
}
