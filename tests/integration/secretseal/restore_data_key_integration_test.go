//go:build integration

package secretseal_test

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"github.com/automoto/gg-scale/internal/secretseal"
)

// inContainer runs a command of the Postgres image as the owner of the tables
// (the login of the migrations here, also a superuser).
func inContainer(t *testing.T, cmd ...string) {
	t.Helper()
	code, out, err := sharedCtr.Exec(context.Background(), cmd, tcexec.Multiplexed())
	require.NoError(t, err)
	text, _ := io.ReadAll(out)
	require.Equal(t, 0, code, string(text))
}

// The repair steps of the guide for the data key row: restore a backup into
// a scratch database, copy the row out with \copy to a file, and write it
// back into the live table. The sealed copy never appears on a command line.
func TestGuide_should_restore_the_data_key_row_from_a_backup(t *testing.T) {
	cases := []struct {
		name   string
		damage string
		write  string
	}{
		{"made_plain", `UPDATE server_secrets SET value = 'chosen', value_enc = NULL WHERE name = 'data_enc_key'`,
			`UPDATE server_secrets AS s SET value = NULL, value_enc = r.value_enc FROM restored AS r WHERE s.name = r.name AND s.name = 'data_enc_key'`},
		{"missing", `DELETE FROM server_secrets WHERE name = 'data_enc_key'`,
			`INSERT INTO server_secrets (name, value_enc) SELECT name, value_enc FROM restored WHERE name = 'data_enc_key'`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange: a converted store, a backup of it, and the row broken.
			ctx := context.Background()
			pool, owner := storeDB(t)
			want, err := secretseal.LoadDataKey(ctx, openStore(t, pool, keyring(t, rootKeyA)))
			require.NoError(t, err)
			inContainer(t, "pg_dump", "-U", "ggscale", "-Fc", "-f", "/tmp/backup.dump", "ggscale_test")
			inContainer(t, "dropdb", "-U", "ggscale", "--if-exists", "ggscale_restore")
			inContainer(t, "createdb", "-U", "ggscale", "ggscale_restore")
			inContainer(t, "pg_restore", "-U", "ggscale", "-d", "ggscale_restore", "/tmp/backup.dump")
			_, err = owner.Exec(ctx, c.damage)
			require.NoError(t, err)
			// The live table belongs to an owner that is not a superuser,
			// so the write below shows that the owner alone is enough.
			_, err = owner.Exec(ctx, `DO $$ BEGIN
				IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'repair_owner') THEN
					CREATE ROLE repair_owner LOGIN NOSUPERUSER NOBYPASSRLS;
				END IF; END $$`)
			require.NoError(t, err)
			_, err = owner.Exec(ctx, `ALTER TABLE server_secrets OWNER TO repair_owner`)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = owner.Exec(context.Background(), `ALTER TABLE server_secrets OWNER TO ggscale`)
			})

			// Act: the steps of the guide.
			inContainer(t, "psql", "-U", "ggscale", "-d", "ggscale_restore", "-v", "ON_ERROR_STOP=1",
				"-c", `\copy (SELECT name, value_enc FROM server_secrets WHERE name = 'data_enc_key') TO '/tmp/data_enc_key.csv' WITH (FORMAT csv)`)
			inContainer(t, "psql", "-U", "repair_owner", "-d", "ggscale_test", "-v", "ON_ERROR_STOP=1",
				"-c", `CREATE TEMP TABLE restored (name text, value_enc bytea)`,
				"-c", `\copy restored FROM '/tmp/data_enc_key.csv' WITH (FORMAT csv)`,
				"-c", c.write)

			// Assert: the next start opens the data key that the store had.
			got, err := secretseal.LoadDataKey(ctx, openStore(t, pool, keyring(t, rootKeyA)))
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}
