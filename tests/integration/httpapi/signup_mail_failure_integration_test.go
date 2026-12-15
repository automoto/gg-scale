//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/tenant"
)

// failingMailer fails every send.
type failingMailer struct{}

func (failingMailer) Send(context.Context, mailer.Message) error {
	return errors.New("smtp: 451")
}

func newMailFailureServer(t *testing.T, c *cluster, m mailer.Mailer) *httptest.Server {
	t.Helper()
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	srv := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test",
		Pool: pool, Lookup: tenant.NewSQLLookup(c.appPool), Limiter: branchAllowAllLimiter{},
		Signer: signer, Cache: c.cache, RBAC: authorizer,
		Mailer: m, MailFrom: "noreply@example.test",
	}))
	t.Cleanup(srv.Close)
	return srv
}

// playersAndSlots counts the signup's player rows and the tenant's used slots.
func playersAndSlots(t *testing.T, c *cluster, tenantID int64) (int, int) {
	t.Helper()
	var players, slots int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM project_players WHERE email = 'new@example.test'`).Scan(&players))
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_count FROM tenants WHERE id = $1`, tenantID).Scan(&slots))
	return players, slots
}

func TestAuthSignup_should_answer_202_without_keeping_the_player_when_the_send_fails(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "mail-fail")
	srv := newMailFailureServer(t, c, failingMailer{})

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "mail-fail",
		map[string]string{"email": "new@example.test", "password": "playerpass1"})

	players, slots := playersAndSlots(t, c, tenantID)
	assert.Equal(t, []int{http.StatusAccepted, 0, 0}, []int{resp.StatusCode, players, slots}, string(body))
}
