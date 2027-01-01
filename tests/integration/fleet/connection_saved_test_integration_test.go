//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A health write that fails after a test that did not pass does not hide
// the error of the test: the caller gets the class of the test, not a
// database error.
func TestTestSavedConnection_should_give_the_test_error_when_the_health_write_fails(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.asOwner(t, `UPDATE fleet_connections SET settings = '{"api_url": "https://203.0.113.10/fail/tls"}' WHERE id = $1`, c.ID)
	w.asOwner(t, `CREATE FUNCTION refuse_health() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the health write is refused by the test'; END $$`)
	w.asOwner(t, `CREATE TRIGGER refuse_health BEFORE UPDATE OF health_class ON fleet_connections FOR EACH ROW EXECUTE FUNCTION refuse_health()`)

	res, err := w.admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)

	assert.Equal(t, "tls", fleet.HealthClass(res, err), "%v", err)
}
