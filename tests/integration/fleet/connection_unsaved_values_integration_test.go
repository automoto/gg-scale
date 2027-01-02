//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// savedState is what a test of unsaved values must not change: the stored
// settings, the version, the health and the audit rows of the connection.
func (w adminWorld) savedState(t *testing.T, id int64) []any {
	t.Helper()
	var settings string
	var version int64
	var health bool
	var audits int
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT settings::text, version, health_checked_at IS NOT NULL FROM fleet_connections WHERE id = $1`, id).Scan(&settings, &version, &health))
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE target = $1`, itoa(id)).Scan(&audits))
	return []any{settings, version, health, audits}
}

func TestTestCreateValues_should_test_the_values_and_save_nothing(t *testing.T) {
	w := startAdminWorld(t, 5)
	before := w.liveConnections(t)

	res, err := w.admin.TestCreateValues(context.Background(), w.tenantA, exampleCreate(w.a1, "own"))

	require.NoError(t, err)
	assert.Equal(t, []any{true, before}, []any{res.Passed(), w.liveConnections(t)})
}

func TestTestCreateValues_should_give_the_class_of_a_test_that_did_not_pass(t *testing.T) {
	w := startAdminWorld(t, 5)
	in := exampleCreate(w.a1, "own")
	in.Settings["api_url"] = "https://203.0.113.10/fail/credentials"

	res, err := w.admin.TestCreateValues(context.Background(), w.tenantA, in)

	assert.Equal(t, []any{"credentials", 0}, []any{fleet.HealthClass(res, err), w.liveConnections(t)})
}

func TestTestCreateValues_should_refuse_a_missing_required_secret_before_the_test(t *testing.T) {
	w := startAdminWorld(t, 5)
	in := exampleCreate(w.a1, "own")
	in.Secrets = nil
	callsBefore := len(w.calls(t))

	_, err := w.admin.TestCreateValues(context.Background(), w.tenantA, in)

	var fe fleet.ConnectionFieldError
	assert.Equal(t, []any{true, callsBefore}, []any{errors.As(err, &fe), len(w.calls(t))})
}

// An empty secret input keeps the stored secret: the test sends it.
func TestTestChangeValues_should_use_the_stored_secret_for_an_empty_input(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	res, err := w.admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": ""}})

	require.NoError(t, err)
	assert.True(t, res.Passed())
}

// The typed values go to the test over the stored ones, and nothing of the
// connection is written: no setting, no version, no health, no audit row.
func TestTestChangeValues_should_test_the_typed_values_and_write_nothing(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	before := w.savedState(t, c.ID)

	res, err := w.admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID,
		fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://203.0.113.10/fail/tls"}, Secrets: fleet.Secrets{"token": replacedToken}})

	assert.Equal(t, []any{"tls", before}, []any{fleet.HealthClass(res, err), w.savedState(t, c.ID)})
}

// ClearSecrets has the rules of the update: a required secret is not
// cleared.
func TestTestChangeValues_should_refuse_to_clear_a_required_secret(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	callsBefore := len(w.calls(t))

	_, err := w.admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID,
		fleet.ConnectionChange{ClearSecrets: []string{"token"}})

	var fe fleet.ConnectionFieldError
	assert.Equal(t, []any{true, callsBefore}, []any{errors.As(err, &fe), len(w.calls(t))})
}
