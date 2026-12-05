//go:build integration

package players_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
)

// switchMailer fails every send while failing is true.
type switchMailer struct{ failing atomic.Bool }

func (m *switchMailer) Send(context.Context, mailer.Message) error {
	if m.failing.Load() {
		return errors.New("smtp: 451")
	}
	return nil
}

func TestPlayerAccountSignup_mail_failure(t *testing.T) {
	pool, raw := startPlayersDB(t)
	m := &switchMailer{}
	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{
		Pool:             pool,
		Mailer:           m,
		MailFrom:         "noreply@test",
		Config:           players.Config{Mount: true},
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	signup := func() *http.Response {
		c := newBrowser(t)
		csrf := primeCSRF(t, c, srv.URL)
		resp, _ := tfPostForm(t, c, srv.URL+accountBasePath+"/signup", url.Values{
			"_csrf": {csrf}, "email": {"new@example.com"}, "password": {"correct-horse-battery"},
		})
		return resp
	}
	accounts := func() int {
		var n int
		require.NoError(t, raw.QueryRow(context.Background(),
			`SELECT count(*) FROM player_accounts WHERE email = 'new@example.com'`).Scan(&n))
		return n
	}

	t.Run("should_not_keep_the_account_when_the_send_fails", func(t *testing.T) {
		m.failing.Store(true)

		resp := signup()

		assert.Equal(t, []int{http.StatusServiceUnavailable, 0}, []int{resp.StatusCode, accounts()})
	})

	t.Run("should_create_the_account_on_retry_once_mail_works", func(t *testing.T) {
		m.failing.Store(false)

		resp := signup()

		assert.Equal(t, []int{http.StatusSeeOther, 1}, []int{resp.StatusCode, accounts()})
	})
}
