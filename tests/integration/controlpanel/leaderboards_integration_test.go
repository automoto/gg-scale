//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

func leaderboardsPath(tenantID, projectID int64) string {
	return pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/leaderboards"
}

func createPlatformAdminUser(t *testing.T, raw *pgxpool.Pool, email string) int64 {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(tfTestPassword), bcrypt.MinCost)
	require.NoError(t, err)
	var id int64
	require.NoError(t, raw.QueryRow(context.Background(),
		`INSERT INTO control_panel_users (email, password_hash, is_platform_admin, email_verified_at)
		 VALUES ($1, $2, true, now()) RETURNING id`, email, hash).Scan(&id))
	_, err = raw.Exec(context.Background(),
		`INSERT INTO casbin_rule (ptype, v0, v1, v2)
		 VALUES ('g', 'control_panel:user:' || $1::bigint, 'role:platform_admin', '*')
		 ON CONFLICT DO NOTHING`, id)
	require.NoError(t, err)
	return id
}

func createLeaderboardProject(t *testing.T, raw *pgxpool.Pool, tenantID int64, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, raw.QueryRow(context.Background(),
		`INSERT INTO projects (tenant_id, name) VALUES ($1, $2) RETURNING id`, tenantID, name).Scan(&id))
	return id
}

func boardID(t *testing.T, raw *pgxpool.Pool, projectID int64, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT id FROM leaderboards WHERE project_id = $1 AND name = $2 AND deleted_at IS NULL`,
		projectID, name).Scan(&id))
	return id
}

// newLeaderboardServer brings up a migrated Postgres seeded with one
// platform-admin control panel user and two projects under the same tenant,
// then mounts the real control panel router in front of it. Platform admins
// get tenant-scope access from their "*"-domain casbin grouping row, so no
// membership rows need seeding.
func newLeaderboardServer(t *testing.T) (srv *httptest.Server, raw *pgxpool.Pool, userID, tenantID, projectA, projectB int64) {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()

	userID = createPlatformAdminUser(t, raw, "lb-admin@example.com")
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO tenants (name) VALUES ('lb-test') RETURNING id`).Scan(&tenantID))
	projectA = createLeaderboardProject(t, raw, tenantID, "p1")
	projectB = createLeaderboardProject(t, raw, tenantID, "p2")

	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)

	credCipher, err := secretseal.Load(ctx, pool, "")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, RBAC: authorizer,
		CredentialCipher: credCipher,
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv = httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv, raw, userID, tenantID, projectA, projectB
}

func loginAsAdmin(t *testing.T, srv *httptest.Server, raw *pgxpool.Pool, userID int64, email string) (*http.Client, string) {
	t.Helper()
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, srv.URL+tfLoginPath, loginForm(email))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	require.NotNil(t, jarCookie(t, c, srv.URL, sessionCookieName))
	return c, latestCSRF(t, raw, userID)
}

func tfGet(t *testing.T, c *http.Client, rawURL string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(rawURL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(body)
}

func createBoardViaHTTP(t *testing.T, c *http.Client, csrf, base string, tenantID, projectID int64, name, sortOrder string) (*http.Response, string) {
	t.Helper()
	return tfPostForm(t, c, base+leaderboardsPath(tenantID, projectID), url.Values{
		"_csrf": {csrf}, "name": {name}, "sort_order": {sortOrder},
	})
}

// sortBadgeForRow extracts the rendered sort-order badge text ("High score
// first" / "Low score first") for the list-page row matching name.
func sortBadgeForRow(t *testing.T, body, name string) string {
	t.Helper()
	re := regexp.MustCompile(`<td[^>]*>` + regexp.QuoteMeta(name) + `</td>\s*<td[^>]*>\s*<span class="badge[^"]*">([^<]+)</span>`)
	m := re.FindStringSubmatch(body)
	require.Len(t, m, 2, "row for %q not found in list page:\n%s", name, body)
	return m[1]
}

func TestLeaderboards_create_list_and_sort_order_roundtrip(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "weekly", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	resp, _ = createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "fastest-lap", "asc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	listResp, body := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectA))
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	assert.Equal(t, "High score first", sortBadgeForRow(t, body, "weekly"))
	assert.Equal(t, "Low score first", sortBadgeForRow(t, body, "fastest-lap"))
}

func TestLeaderboards_get_is_project_scoped(t *testing.T) {
	srv, raw, userID, tenantID, projectA, projectB := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "board")

	sameProjectResp, _ := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(id, 10))
	assert.Equal(t, http.StatusOK, sameProjectResp.StatusCode)

	// The same id under the sibling project must not resolve.
	crossProjectResp, _ := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectB)+"/"+strconv.FormatInt(id, 10))
	assert.Equal(t, http.StatusNotFound, crossProjectResp.StatusCode)
}

func TestLeaderboards_update_changes_name_and_sort_order(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "board")

	updateResp, _ := tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(id, 10),
		url.Values{"_csrf": {csrf}, "name": {"renamed"}, "sort_order": {"asc"}})
	require.Equal(t, http.StatusSeeOther, updateResp.StatusCode)

	editResp, editBody := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(id, 10))
	require.Equal(t, http.StatusOK, editResp.StatusCode)
	assert.Contains(t, editBody, `<input name="name" value="renamed"`)
	assert.Contains(t, editBody, `<option value="asc" selected>`)

	_, listBody := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectA))
	assert.Equal(t, "Low score first", sortBadgeForRow(t, listBody, "renamed"))
}

func TestLeaderboards_update_and_delete_of_soft_deleted_id_returns_not_found(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "board")
	boardPath := leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)

	deleteResp, _ := tfPostForm(t, admin, srv.URL+boardPath+"/delete", url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, deleteResp.StatusCode)

	updateResp, _ := tfPostForm(t, admin, srv.URL+boardPath,
		url.Values{"_csrf": {csrf}, "name": {"renamed"}, "sort_order": {"desc"}})
	assert.Equal(t, http.StatusNotFound, updateResp.StatusCode, "updating a soft-deleted leaderboard must 404")

	redeleteResp, _ := tfPostForm(t, admin, srv.URL+boardPath+"/delete", url.Values{"_csrf": {csrf}})
	assert.Equal(t, http.StatusNotFound, redeleteResp.StatusCode, "deleting an already-deleted leaderboard must 404")
}

func TestLeaderboards_soft_delete_hides_and_frees_name(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "board")

	deleteResp, _ := tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(id, 10)+"/delete",
		url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, deleteResp.StatusCode)

	_, listBody := tfGet(t, admin, srv.URL+leaderboardsPath(tenantID, projectA))
	// The board moves to the deleted section, so the live list is empty.
	assert.Contains(t, listBody, "No leaderboards yet.")

	// The partial unique index only covers live rows, so the name is reusable.
	recreateResp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	assert.Equal(t, http.StatusSeeOther, recreateResp.StatusCode)
}

func TestLeaderboards_feature_fields_roundtrip_and_operator_is_immutable(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA), url.Values{
		"_csrf":              {csrf},
		"name":               {"arcade"},
		"sort_order":         {"asc"},
		"score_operator":     {"incr"},
		"client_submissions": {"on"},
		"score_min":          {"0"},
		"score_max":          {"100000"},
		"reset_schedule":     {"weekly"},
		"attempt_cap":        {"3"},
		"metadata":           {`{"icon": "gold"}`},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "arcade")

	var (
		operator, schedule    string
		clientSubs            bool
		scoreMin, scoreMax    int64
		attemptCap            int32
		metadata              string
		periodStarted, nextAt *string
	)
	readRow := func() {
		t.Helper()
		require.NoError(t, raw.QueryRow(context.Background(),
			`SELECT score_operator, reset_schedule, client_submissions, score_min, score_max,
			        attempt_cap, metadata::text, period_started_at::text, next_reset_at::text
			 FROM leaderboards WHERE id = $1`, id).Scan(
			&operator, &schedule, &clientSubs, &scoreMin, &scoreMax,
			&attemptCap, &metadata, &periodStarted, &nextAt))
	}
	readRow()
	assert.Equal(t, "incr", operator)
	assert.Equal(t, "weekly", schedule)
	assert.True(t, clientSubs)
	assert.Equal(t, int64(0), scoreMin)
	assert.Equal(t, int64(100000), scoreMax)
	assert.Equal(t, int32(3), attemptCap)
	assert.JSONEq(t, `{"icon":"gold"}`, metadata)
	assert.NotNil(t, periodStarted, "an active schedule needs a period start")
	assert.NotNil(t, nextAt, "an active schedule needs a next reset boundary")

	// The edit form cannot change the operator, and turning the schedule off
	// clears the pending boundary while the period number persists.
	resp, _ = tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(id, 10), url.Values{
		"_csrf":              {csrf},
		"name":               {"arcade"},
		"sort_order":         {"asc"},
		"score_operator":     {"set"},
		"client_submissions": {"on"},
		"score_min":          {"0"},
		"score_max":          {"100000"},
		"reset_schedule":     {"none"},
		"attempt_cap":        {"3"},
		"metadata":           {`{"icon": "gold"}`},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	readRow()
	assert.Equal(t, "incr", operator, "operator is fixed at creation")
	assert.Equal(t, "none", schedule)
	assert.Nil(t, nextAt, "schedule off clears the boundary")
	assert.NotNil(t, periodStarted, "the running period persists")
}

func TestLeaderboards_sort_order_locked_once_scores_exist(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id := boardID(t, raw, projectA, "board")
	boardPath := leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)

	var playerID int64
	require.NoError(t, raw.QueryRow(context.Background(),
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1, $2, 'anon_lock') RETURNING id`,
		tenantID, projectA).Scan(&playerID))
	_, err := raw.Exec(context.Background(),
		`INSERT INTO leaderboard_entries (tenant_id, leaderboard_id, player_id, score) VALUES ($1, $2, $3, 100)`,
		tenantID, id, playerID)
	require.NoError(t, err)

	// Collapsed bests are frozen under the order they were written with, so
	// the flip must be refused once any entry exists.
	flipResp, flipBody := tfPostForm(t, admin, srv.URL+boardPath,
		url.Values{"_csrf": {csrf}, "name": {"board"}, "sort_order": {"asc"}})
	assert.Equal(t, http.StatusUnprocessableEntity, flipResp.StatusCode)
	assert.Contains(t, flipBody, "fixed once scores exist")
	var sortOrder string
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT sort_order FROM leaderboards WHERE id = $1`, id).Scan(&sortOrder))
	assert.Equal(t, "desc", sortOrder)

	// An edit that keeps the direction still works.
	renameResp, _ := tfPostForm(t, admin, srv.URL+boardPath,
		url.Values{"_csrf": {csrf}, "name": {"renamed"}, "sort_order": {"desc"}})
	assert.Equal(t, http.StatusSeeOther, renameResp.StatusCode)
}

func TestLeaderboards_invalid_metadata_is_rejected_and_persists_nothing(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, body := tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA), url.Values{
		"_csrf": {csrf}, "name": {"broken"}, "metadata": {`[1,2,3]`},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, "JSON object")

	var count int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM leaderboards WHERE project_id = $1`, projectA).Scan(&count))
	assert.Zero(t, count)
}

func TestLeaderboards_duplicate_name_on_create_and_rename(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")

	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	dupResp, dupBody := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	assert.Equal(t, http.StatusConflict, dupResp.StatusCode, "duplicate create should 409")
	assert.Contains(t, dupBody, "already exists")

	otherResp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "other", "desc")
	require.Equal(t, http.StatusSeeOther, otherResp.StatusCode)
	otherID := boardID(t, raw, projectA, "other")

	renameResp, renameBody := tfPostForm(t, admin, srv.URL+leaderboardsPath(tenantID, projectA)+"/"+strconv.FormatInt(otherID, 10),
		url.Values{"_csrf": {csrf}, "name": {"board"}, "sort_order": {"desc"}})
	assert.Equal(t, http.StatusConflict, renameResp.StatusCode, "rename collision should 409")
	assert.Contains(t, renameBody, "already exists")
}

func TestLeaderboards_restore_returns_conflict_when_name_in_use(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	id := boardID(t, raw, projectA, "board")
	boardURL := srv.URL + leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)
	tfPostForm(t, admin, boardURL+"/delete", url.Values{"_csrf": {csrf}})
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")

	// Act
	resp, _ := tfPostForm(t, admin, boardURL+"/restore", url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestLeaderboards_restore_brings_back_deleted_board(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	id := boardID(t, raw, projectA, "board")
	boardURL := srv.URL + leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)
	tfPostForm(t, admin, boardURL+"/delete", url.Values{"_csrf": {csrf}})

	resp, _ := tfPostForm(t, admin, boardURL+"/restore", url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	assert.Equal(t, id, boardID(t, raw, projectA, "board"))
}

func TestLeaderboards_rollback_restores_old_name(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	id := boardID(t, raw, projectA, "board")
	boardURL := srv.URL + leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)
	tfPostForm(t, admin, boardURL, url.Values{"_csrf": {csrf}, "name": {"renamed"}, "sort_order": {"desc"}})

	resp, _ := tfPostForm(t, admin, boardURL+"/rollback", url.Values{
		"_csrf": {csrf}, "revision": {"1"}, "expected_revision": {"2"},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	assert.Equal(t, id, boardID(t, raw, projectA, "board"))
}

func TestLeaderboards_rollback_from_stale_page_returns_conflict(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "board", "desc")
	id := boardID(t, raw, projectA, "board")
	boardURL := srv.URL + leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)
	tfPostForm(t, admin, boardURL, url.Values{"_csrf": {csrf}, "name": {"renamed"}, "sort_order": {"desc"}})

	resp, _ := tfPostForm(t, admin, boardURL+"/rollback", url.Values{
		"_csrf": {csrf}, "revision": {"1"}, "expected_revision": {"1"},
	})

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestRemoteConfig_settings_page_shows_history_after_save(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	projectURL := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectA, 10)
	tfPostForm(t, admin, projectURL+"/config", url.Values{"_csrf": {csrf}, "config": {`{"a":1}`}})

	_, body := tfGet(t, admin, projectURL+"/settings/remote-config")

	assert.Contains(t, body, `name="expected_revision" value="2"`)
}

func storedOrigins(t *testing.T, raw *pgxpool.Pool, projectID int64) []string {
	t.Helper()
	var out []string
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT allowed_origins FROM projects WHERE id = $1`, projectID).Scan(&out))
	return out
}

func TestAllowedOrigins_form_saves_normalized_list(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	path := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectA, 10) + "/allowed-origins"

	resp, _ := tfPostForm(t, admin, path, url.Values{"_csrf": {csrf}, "origins": {"HTTPS://Game.Example/\r\nhttp://localhost:5173\n"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	assert.Equal(t, []string{"https://game.example", "http://localhost:5173"}, storedOrigins(t, raw, projectA))
}

func TestAllowedOrigins_form_refuses_wildcard(t *testing.T) {
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	path := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectA, 10) + "/allowed-origins"

	resp, body := tfPostForm(t, admin, path, url.Values{"_csrf": {csrf}, "origins": {"https://*.example"}})

	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, "must not contain a wildcard")
	assert.Empty(t, storedOrigins(t, raw, projectA))
}

// setLeaderboardOverride sets the tenant's leaderboards quota override
// directly, so a test can use a small limit.
func setLeaderboardOverride(t *testing.T, raw *pgxpool.Pool, tenantID, limit int64) {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		`INSERT INTO tenant_quota_overrides (tenant_id, axis, "limit") VALUES ($1, 'leaderboards', $2)
		 ON CONFLICT (tenant_id, axis) DO UPDATE SET "limit" = EXCLUDED."limit"`, tenantID, limit)
	require.NoError(t, err)
}

func TestLeaderboards_create_at_limit_is_refused_with_message(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	setLeaderboardOverride(t, raw, tenantID, 1)
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "first", "desc")

	// Act
	resp, body := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "second", "desc")

	// Assert
	assert.Equal(t, []any{http.StatusConflict, true},
		[]any{resp.StatusCode, strings.Contains(body, "maximum number of leaderboards")})
}

func TestLeaderboards_limit_applies_when_quotas_are_not_enforced(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	_, err := raw.Exec(context.Background(), `UPDATE tenants SET enforce_quotas = false WHERE id = $1`, tenantID)
	require.NoError(t, err)
	setLeaderboardOverride(t, raw, tenantID, 1)
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "first", "desc")

	// Act
	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "second", "desc")

	// Assert
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestLeaderboards_limit_counts_each_project_alone(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, projectB := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	setLeaderboardOverride(t, raw, tenantID, 1)
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "first", "desc")

	// Act
	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectB, "first", "desc")

	// Assert
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
}

func TestLeaderboards_platform_admin_override_raises_limit(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	setLeaderboardOverride(t, raw, tenantID, 1)
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "first", "desc")
	quotaURL := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) + "/rate-limits/quotas"
	set, _ := tfPostForm(t, admin, quotaURL, url.Values{"_csrf": {csrf}, "axis": {"leaderboards"}, "limit": {"2"}})
	require.Equal(t, http.StatusSeeOther, set.StatusCode)

	// Act
	resp, _ := createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "second", "desc")

	// Assert
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
}

func TestLeaderboards_platform_admin_cannot_set_unlimited_leaderboards(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, _, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	quotaURL := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) + "/rate-limits/quotas"

	// Act
	tfPostForm(t, admin, quotaURL, url.Values{"_csrf": {csrf}, "axis": {"leaderboards"}, "limit": {"-1"}})

	// Assert
	var n int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM tenant_quota_overrides WHERE tenant_id = $1 AND axis = 'leaderboards'`, tenantID).Scan(&n))
	assert.Equal(t, 0, n)
}

func TestLeaderboards_restore_at_limit_is_refused(t *testing.T) {
	// Arrange
	srv, raw, userID, tenantID, projectA, _ := newLeaderboardServer(t)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	setLeaderboardOverride(t, raw, tenantID, 1)
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "old", "desc")
	id := boardID(t, raw, projectA, "old")
	boardURL := srv.URL + leaderboardsPath(tenantID, projectA) + "/" + strconv.FormatInt(id, 10)
	tfPostForm(t, admin, boardURL+"/delete", url.Values{"_csrf": {csrf}})
	createBoardViaHTTP(t, admin, csrf, srv.URL, tenantID, projectA, "new", "desc")

	// Act
	resp, body := tfPostForm(t, admin, boardURL+"/restore", url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t, []any{http.StatusConflict, true},
		[]any{resp.StatusCode, strings.Contains(body, "maximum number of leaderboards")})
}
