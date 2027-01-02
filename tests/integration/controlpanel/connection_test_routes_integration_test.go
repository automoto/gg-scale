//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// healthAndAudits is the stored health and version of connection id and
// the count of connection audit rows.
func (p connPanel) healthAndAudits(t *testing.T, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT coalesce(health_class, '<nil>') || ' ' || version || ' ' ||
		        (SELECT count(*) FROM platform_audit_log WHERE action LIKE 'fleet_connection.%')
		   FROM fleet_connections WHERE id = $1`, id).Scan(&s))
	return s
}

// runServerOn adds a fleet on connection id with one live server.
func (p connPanel) runServerOn(t *testing.T, id int64) {
	t.Helper()
	ctx := context.Background()
	var fleetID int64
	require.NoError(t, p.raw.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'live', 'plugin:demo', $3) RETURNING id`,
		p.tenantA, p.a1, id).Scan(&fleetID))
	_, err := p.raw.Exec(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id)
		 VALUES ($1, $2, $3, 'plugin:demo', 'ref-1', 'ready', $4)`, p.tenantA, p.a1, fleetID, id)
	require.NoError(t, err)
}

func testRoutesOptions() connPanelOptions {
	o := defaultConnOptions()
	o.testsPerMinute = 6
	return o
}

// A change of a locked field while a server of the connection runs is
// refused before the plugin call, by "Test only" as by the save.
func TestTestChangeValues_should_refuse_a_locked_field_change_while_a_server_runs(t *testing.T) {
	// Arrange
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	p.runServerOn(t, id)
	calls := p.plugin.calls()
	form := changeForm(csrf, 1, "eu")
	form.Set("setting_namespace", "other")
	// A changed setting needs the secret again; typed, the locked field is
	// what the change meets.
	form.Set("secret_token", "tok-2")
	inUse := writeText(fleet.ErrConnectionInUse)

	// Act
	test, testBody := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test-values"), form)
	save, saveBody := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), form)

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, http.StatusConflict, true, calls},
		[]any{test.StatusCode, strings.Contains(testBody, inUse), save.StatusCode, strings.Contains(saveBody, inUse), p.plugin.calls()})
}

// A change test that did not pass shows the class and no typed secret.
func TestTestChangeValues_should_show_no_typed_secret_when_the_test_fails(t *testing.T) {
	// Arrange
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	p.plugin.setResult(unreachable)
	form := changeForm(csrf, 1, "eu")
	form.Set("secret_token", "tok-TYPED-9f8e")
	form.Set("secret_extra_token", "tok-EXTRA-1a2b")

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test-values"), form)

	// Assert
	assert.Equal(t, []any{http.StatusUnprocessableEntity, false, false, true},
		[]any{resp.StatusCode, strings.Contains(body, "tok-TYPED-9f8e"), strings.Contains(body, "tok-EXTRA-1a2b"),
			strings.Contains(body, fleet.ErrConnectionUnreachable.Error())})
}

// A clear key that is not a field of the plugin, or not a valid key, is a
// fixed error at the top of the form, with no key from the request in the
// page.
func TestTestChangeValues_should_show_a_bad_clear_key_at_the_top(t *testing.T) {
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	cases := map[string]string{"zzz_key": "A field is not a field of the plugin.", "<script>x</script>": "A field key is not valid."}
	for key, text := range cases {
		t.Run(key, func(t *testing.T) {
			form := changeForm(csrf, 1, "eu")
			form.Add("clear_secret", key)

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test-values"), form)

			// Assert
			assert.Equal(t, []any{http.StatusUnprocessableEntity, true, false, false},
				[]any{resp.StatusCode, strings.Contains(body, `role="alert">`+text),
					strings.Contains(body, "<script>x</script>"), strings.Contains(body, "zzz_key")})
		})
	}
}

// The test routes write no health, no version and no audit row.
func TestTestRoutes_should_write_no_health_version_or_audit_row(t *testing.T) {
	// Arrange
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	before, state := p.healthAndAudits(t, id), p.connState(t, id)
	change := changeForm(csrf, 1, "eu")
	change.Set("secret_token", "tok-2")

	// Act
	tfPostForm(t, c, p.url(p.tenantA, p.a1, "/test"), createForm(csrf, "x", "tok-1"))
	tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test-values"), change)

	// Assert
	assert.Equal(t, []any{before, state}, []any{p.healthAndAudits(t, id), p.connState(t, id)})
}

// The test limit is kept for each project: the tests of one project do not
// spend the limit of another.
func TestTestRoutes_should_keep_the_test_limit_for_each_project(t *testing.T) {
	// Arrange
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	for range 8 {
		tfPostForm(t, c, p.url(p.tenantA, p.a2, "/test"), createForm(csrf, "x", "tok-1"))
	}

	// Act
	a2, _ := tfPostForm(t, c, p.url(p.tenantA, p.a2, "/test"), createForm(csrf, "x", "tok-1"))
	a1, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/test"), createForm(csrf, "x", "tok-1"))

	// Assert
	assert.Equal(t, []int{http.StatusTooManyRequests, http.StatusOK}, []int{a2.StatusCode, a1.StatusCode})
}

// The test of the form values and the test of a saved connection spend the
// same limit.
func TestTestRoutes_should_share_the_test_limit_with_the_saved_test(t *testing.T) {
	// Arrange
	p := newConnPanel(t, testRoutesOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	for range 8 {
		tfPostForm(t, c, p.url(p.tenantA, p.a1, "/test"), createForm(csrf, "x", "tok-1"))
	}

	// Act
	resp, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test"), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
}
