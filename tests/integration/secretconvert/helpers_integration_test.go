//go:build integration

package secretconvert_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

const templateDB = "ggscale_secretconvert_template"

var testDBSeq atomic.Uint64

// sharedPostgres starts one migrated Postgres for the package. Each test
// copies the template database, so the tests do not share rows.
var sharedPostgres = sync.OnceValues(func() (string, error) {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx,
		"postgres:17",
		tcpostgres.WithDatabase(templateDB),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return "", err
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
	if err != nil {
		return "", err
	}
	r, err := migrate.New(dsn, dir)
	if err != nil {
		return "", err
	}
	return dsn, errors.Join(r.Up(), r.Close())
})

// statementHook sees each statement of the app pool before it runs.
type statementHook struct {
	mu sync.Mutex
	fn func(ctx context.Context, sql string)
}

func (h *statementHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	h.mu.Lock()
	fn := h.fn
	h.mu.Unlock()
	if fn != nil {
		fn(ctx, data.SQL)
	}
	return ctx
}

func (h *statementHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (h *statementHook) set(fn func(ctx context.Context, sql string)) {
	h.mu.Lock()
	h.fn = fn
	h.mu.Unlock()
}

// testDB is one copy of the migrated database: an app pool that runs as
// ggscale_app, as the server does, and an owner pool for the arrange and
// assert steps.
type testDB struct {
	app   *db.Pool
	owner *pgxpool.Pool
	hook  *statementHook
	dsn   string
}

func newTestDB(t *testing.T) *testDB {
	t.Helper()
	ctx := context.Background()
	templateDSN, err := sharedPostgres()
	require.NoError(t, err)
	admin, err := pgx.Connect(ctx, databaseDSN(t, templateDSN, "postgres"))
	require.NoError(t, err)
	defer func() { _ = admin.Close(ctx) }()
	name := fmt.Sprintf("ggscale_secretconvert_%d", testDBSeq.Add(1))
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name+" WITH TEMPLATE "+templateDB)
	require.NoError(t, err)
	dsn := databaseDSN(t, templateDSN, name)

	owner, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	d := &testDB{owner: owner, hook: &statementHook{}, dsn: dsn}
	d.app = d.appPool(t)
	return d
}

// appPool opens another pool that runs as ggscale_app, with the hook.
func (d *testDB) appPool(t *testing.T) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(d.dsn)
	require.NoError(t, err)
	cfg.ConnConfig.Tracer = d.hook
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app)
}

func databaseDSN(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

var (
	rootKey        = bytes.Repeat([]byte{0x11}, 32)
	envTwoFactor   = bytes.Repeat([]byte{0x21}, 32)
	dbTwoFactor    = bytes.Repeat([]byte{0x22}, 32)
	envCredential  = bytes.Repeat([]byte{0x31}, 32)
	dbCredential   = bytes.Repeat([]byte{0x32}, 32)
	otherKey       = bytes.Repeat([]byte{0x99}, 32)
	plainSteamKey  = "0123456789abcdef0123456789abcdef"
	fleetToken     = "tok-FLEET-7f3a"
	totpSecretText = "JBSWY3DPEHPK3PXP"
)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// openRootStore opens server_secrets under the root key, as a keyed start.
func (d *testDB) openRootStore(t *testing.T) *secretseal.Store {
	t.Helper()
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)
	s, err := secretseal.OpenStore(context.Background(), d.app, root)
	require.NoError(t, err)
	return s
}

func (d *testDB) openPlainStore(t *testing.T) *secretseal.Store {
	t.Helper()
	s, err := secretseal.OpenStore(context.Background(), d.app, nil)
	require.NoError(t, err)
	return s
}

// seedLegacyKeyRow writes a legacy key row as the previous release did:
// plain. A keyed start seals it.
func (d *testDB) seedLegacyKeyRow(t *testing.T, name string, key []byte) {
	t.Helper()
	_, err := d.owner.Exec(context.Background(), `INSERT INTO server_secrets (name, value) VALUES ($1, $2)`, name, key)
	require.NoError(t, err)
}

func legacyTwoFactor(t *testing.T, key []byte) *twofactor.Cipher {
	t.Helper()
	c, err := twofactor.NewCipherKeyring(key)
	require.NoError(t, err)
	return c
}

func legacyCredential(t *testing.T, key []byte) *secretseal.Cipher {
	t.Helper()
	c, err := secretseal.NewCipherKeyring(key)
	require.NoError(t, err)
	return c
}

func (d *testDB) seedTenant(t *testing.T, name string) (tenantID, projectID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, d.owner.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&tenantID))
	require.NoError(t, d.owner.QueryRow(ctx, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, tenantID).Scan(&projectID))
	return tenantID, projectID
}

// seedControlPanelTOTP adds a control panel user whose TOTP secret is
// sealedFor(userID).
func (d *testDB) seedControlPanelTOTP(t *testing.T, sealedFor func(userID int64) []byte) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	require.NoError(t, d.owner.QueryRow(ctx,
		`INSERT INTO control_panel_users (email, email_verified_at) VALUES ('u' || gen_random_uuid() || '@example.com', now()) RETURNING id`).Scan(&id))
	_, err := d.owner.Exec(ctx,
		`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at) VALUES ($1, $2, now())`, id, sealedFor(id))
	require.NoError(t, err)
	return id
}

func (d *testDB) seedPlayerAccountTOTP(t *testing.T, sealed []byte) string {
	t.Helper()
	ctx := context.Background()
	var id string
	require.NoError(t, d.owner.QueryRow(ctx,
		`INSERT INTO player_accounts (email, password_hash) VALUES ('p' || gen_random_uuid() || '@example.com', 'x'::bytea) RETURNING id::text`).Scan(&id))
	_, err := d.owner.Exec(ctx,
		`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at) VALUES ($1::uuid, $2, now())`, id, sealed)
	require.NoError(t, err)
	return id
}

func (d *testDB) setSteamKey(t *testing.T, projectID int64, stored []byte) {
	t.Helper()
	_, err := d.owner.Exec(context.Background(),
		`UPDATE projects SET steam_app_id = '480', steam_web_api_key = $2 WHERE id = $1`, projectID, stored)
	require.NoError(t, err)
}

// skipFleetIDs moves the fleet sequence past the ids of the projects of a
// new database, so that no fleet id equals its project id and a test sees a
// value sealed for the wrong one of the two.
func (d *testDB) skipFleetIDs(t *testing.T) {
	t.Helper()
	_, err := d.owner.Exec(context.Background(), `SELECT setval('public.fleets_id_seq', 1000)`)
	require.NoError(t, err)
}

func (d *testDB) seedFleet(t *testing.T, tenantID, projectID int64, backend, value string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		 VALUES ($1, $2, 'f' || gen_random_uuid(), $3, jsonb_build_object('api_token', $4::text)) RETURNING id`,
		tenantID, projectID, backend, value).Scan(&id))
	return id
}

// legacyFleetValue is a fleet config value as the previous release sealed it.
func legacyFleetValue(t *testing.T, key []byte, plain string) string {
	t.Helper()
	frame, err := legacyCredential(t, key).Encrypt([]byte(plain))
	require.NoError(t, err)
	return "ggseal1:" + base64Std(frame)
}

func (d *testDB) controlPanelSecret(t *testing.T, id int64) []byte {
	t.Helper()
	var b []byte
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT secret_enc FROM control_panel_user_totp WHERE control_panel_user_id = $1`, id).Scan(&b))
	return b
}

func (d *testDB) playerSecret(t *testing.T, id string) []byte {
	t.Helper()
	var b []byte
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT secret_enc FROM player_account_totp WHERE player_account_id = $1::uuid`, id).Scan(&b))
	return b
}

func (d *testDB) steamKey(t *testing.T, projectID int64) []byte {
	t.Helper()
	var b []byte
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT steam_web_api_key FROM projects WHERE id = $1`, projectID).Scan(&b))
	return b
}

func (d *testDB) fleetConfig(t *testing.T, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT config::text FROM fleets WHERE id = $1`, id).Scan(&s))
	return s
}

// snapshot is the bytes of each converted column, in key order.
func (d *testDB) snapshot(t *testing.T) string {
	t.Helper()
	var s string
	require.NoError(t, d.owner.QueryRow(context.Background(), `
		SELECT concat_ws('|',
			(SELECT string_agg(control_panel_user_id || ':' || encode(secret_enc, 'hex'), ',' ORDER BY control_panel_user_id) FROM control_panel_user_totp),
			(SELECT string_agg(player_account_id || ':' || encode(secret_enc, 'hex'), ',' ORDER BY player_account_id) FROM player_account_totp),
			(SELECT string_agg(id || ':' || coalesce(encode(steam_web_api_key, 'hex'), ''), ',' ORDER BY id) FROM projects),
			(SELECT string_agg(id || ':' || config::text, ',' ORDER BY id) FROM fleets))`).Scan(&s))
	return s
}

// load runs the keyed start: open the store under the root key, then the
// conversion.
func (d *testDB) load(t *testing.T, pool *db.Pool, s secretconvert.Settings) (*twofactor.Cipher, *secretseal.Cipher, error) {
	t.Helper()
	return d.loadLogged(t, pool, s, quietLogger())
}

// loadLogged is load with the logger of the conversion.
func (d *testDB) loadLogged(t *testing.T, pool *db.Pool, s secretconvert.Settings, logger *slog.Logger) (*twofactor.Cipher, *secretseal.Cipher, error) {
	t.Helper()
	if s.BatchSize == 0 {
		s.BatchSize = 50
	}
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)
	store, err := secretseal.OpenStore(context.Background(), pool, root)
	require.NoError(t, err)
	return secretconvert.Load(context.Background(), pool, store, s, logger)
}

// logBuffer collects the JSON log records of a logger.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// records returns the records of one level, as maps.
func (b *logBuffer) records(t *testing.T, level string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		if m["level"] == level {
			out = append(out, m)
		}
	}
	return out
}

func (b *logBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func capturedLogger() (*slog.Logger, *logBuffer) {
	b := &logBuffer{}
	return slog.New(slog.NewJSONHandler(b, nil)), b
}

func hexKey(key []byte) string { return hex.EncodeToString(key) }

// waitForLockWait waits until a session of this database waits on a row lock.
func (d *testDB) waitForLockWait(t *testing.T) {
	t.Helper()
	for range 400 {
		var n int
		require.NoError(t, d.owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		if n > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("no session waited on the row lock")
}

func isStatement(sql, name string) bool {
	return strings.HasPrefix(sql, "-- name: "+name+" ")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func openStoreOn(t *testing.T, pool *db.Pool) *secretseal.Store {
	t.Helper()
	root, err := secretseal.NewCipherKeyring(rootKey)
	require.NoError(t, err)
	s, err := secretseal.OpenStore(context.Background(), pool, root)
	require.NoError(t, err)
	return s
}

// keys builds the ciphers of the conversion as a keyed start does.
func (d *testDB) keys(t *testing.T, s secretconvert.Settings) secretconvert.Keys {
	t.Helper()
	ctx := context.Background()
	store := d.openRootStore(t)
	legacyTF, err := twofactor.LoadLegacy(ctx, store, s.TwoFactorEncKey)
	require.NoError(t, err)
	legacyCred, err := secretseal.LoadLegacy(ctx, store, s.CredentialEncKey)
	require.NoError(t, err)
	dataKey, err := secretseal.LoadDataKey(ctx, store)
	require.NoError(t, err)
	tf, err := twofactor.NewDataCipher(dataKey)
	require.NoError(t, err)
	cred, err := secretseal.NewDataCipher(dataKey)
	require.NoError(t, err)
	return secretconvert.Keys{LegacyTwoFactor: legacyTF, LegacyCredential: legacyCred, TwoFactor: tf, Credential: cred}
}

// seedManyControlPanelTOTP adds n control panel users with a TOTP secret
// sealed under key, in one copy.
func (d *testDB) seedManyControlPanelTOTP(t *testing.T, n int, key []byte) {
	t.Helper()
	ctx := context.Background()
	rows, err := d.owner.Query(ctx,
		`INSERT INTO control_panel_users (email, email_verified_at)
		 SELECT 'bulk' || g || '@example.com', now() FROM generate_series(1, $1) AS g RETURNING id`, n)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	c := legacyTwoFactor(t, key)
	data := make([][]any, 0, len(ids))
	for _, id := range ids {
		sealed, err := c.Encrypt([]byte(totpSecretText))
		require.NoError(t, err)
		data = append(data, []any{id, sealed})
	}
	_, err = d.owner.CopyFrom(ctx, pgx.Identifier{"control_panel_user_totp"},
		[]string{"control_panel_user_id", "secret_enc"}, pgx.CopyFromRows(data))
	require.NoError(t, err)
}

// countDataFrames counts the control panel TOTP secrets in the data format.
func (d *testDB) countDataFrames(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_user_totp WHERE substring(secret_enc FROM 1 FOR 1) = '\x02'::bytea`).Scan(&n))
	return n
}

func (d *testDB) hasSecretRow(t *testing.T, name string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM server_secrets WHERE name = $1)`, name).Scan(&ok))
	return ok
}

// isDataFleetConfig reports whether each value of a stored config is in the
// data format.
func isDataFleetConfig(raw string) bool {
	var m map[string]string
	if json.Unmarshal([]byte(raw), &m) != nil || len(m) == 0 {
		return false
	}
	for _, v := range m {
		if !strings.HasPrefix(v, "ggseal2:") {
			return false
		}
	}
	return true
}
