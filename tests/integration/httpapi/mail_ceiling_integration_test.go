//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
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

// resultCounter counts mail send results by label.
type resultCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *resultCounter) MailSend(result string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[result]++
}

// The ceiling allows one mail: the signup uses it, so the reset and the
// resend are refused by the ceiling and must keep their uniform 202.
func TestMailCeiling_should_keep_202_on_sdk_reset_and_resend_when_a_send_is_refused(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "mail-cap")
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	rec := &mailer.Recorder{}
	results := &resultCounter{n: map[string]int{}}
	srv := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test",
		Pool: pool, Lookup: tenant.NewSQLLookup(c.appPool), Limiter: branchAllowAllLimiter{},
		Signer: signer, Cache: c.cache, RBAC: authorizer,
		Mailer: mailer.Metered(mailer.Capped(rec, 1), results), MailFrom: "noreply@example.test",
	}))
	t.Cleanup(srv.Close)
	body := map[string]string{"email": "capped@example.test", "password": "playerpass1"}
	resp, raw := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "mail-cap", body)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(raw))
	// Move the last send out of the one-minute resend cooldown.
	_, err = c.bootstrapPool.Exec(context.Background(), `UPDATE project_players
		SET email_verification_last_sent_at = now() - interval '2 minutes' WHERE email = 'capped@example.test'`)
	require.NoError(t, err)
	email := map[string]string{"email": "capped@example.test"}
	// A reset mails only a verified address, a resend only an unverified one.
	setVerified := func(at string) {
		_, err := c.bootstrapPool.Exec(context.Background(),
			`UPDATE project_players SET email_verified_at = `+at+` WHERE email = 'capped@example.test'`)
		require.NoError(t, err)
	}

	setVerified("now()")
	reset, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "mail-cap", email)
	setVerified("NULL")
	resend, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify/resend", "mail-cap", email)

	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted, 1, 2},
		[]int{reset.StatusCode, resend.StatusCode, len(rec.Snapshot()), results.n["limited"]})
}
