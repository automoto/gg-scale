//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Rows made in one transaction have the same created_at. Without a second sort
// key, two page queries can order them differently, so a row shows twice or
// on no page. An index on (created_at, id) hides that while the planner uses it,
// so this drops the index: the query itself must give the order.
func TestPagedLists_should_show_each_row_once_when_created_at_is_equal(t *testing.T) {
	srv, raw, userID, tenantID, projectID, _ := newLeaderboardServer(t)
	admin, _ := loginAsAdmin(t, srv, raw, userID, "lb-admin@example.com")
	ctx := context.Background()
	const rows = 40
	_, err := raw.Exec(ctx, `DROP INDEX project_players_project_created_id_idx, control_panel_users_created_id_idx`)
	require.NoError(t, err)
	_, err = raw.Exec(ctx, `
		INSERT INTO project_players (tenant_id, project_id, external_id, created_at)
		SELECT $1, $2, 'paged-' || lpad(n::text, 2, '0'), '2026-01-01' FROM generate_series(1, $3) n ORDER BY n`,
		tenantID, projectID, rows)
	require.NoError(t, err)
	_, err = raw.Exec(ctx, `
		INSERT INTO control_panel_users (email, email_verified_at, created_at)
		SELECT 'paged-' || lpad(n::text, 2, '0') || '@example.com', now(), '2026-01-01' FROM generate_series(1, $1) n ORDER BY n`,
		rows)
	require.NoError(t, err)
	want := make([]string, 0, rows)
	for n := rows; n > 0; n-- {
		want = append(want, fmt.Sprintf("paged-%02d", n))
	}
	lists := map[string]struct {
		path string
		row  *regexp.Regexp
	}{
		"players": {
			pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) + "/projects/" + strconv.FormatInt(projectID, 10) + "/players",
			regexp.MustCompile(`<code title="(paged-\d\d)">`),
		},
		"users": {pathControlPanel + "/admin/users", regexp.MustCompile(`(paged-\d\d)<wbr>@example\.com`)},
	}

	for name, list := range lists {
		t.Run(name, func(t *testing.T) {
			var got []string
			for page := 1; page <= 2; page++ {
				resp, body := tfGet(t, admin, srv.URL+list.path+"?page="+strconv.Itoa(page))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				for _, m := range list.row.FindAllStringSubmatch(body, -1) {
					got = append(got, m[1])
				}
			}

			assert.Equal(t, want, got)
		})
	}
}
