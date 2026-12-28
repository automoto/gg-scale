//go:build integration

// e2e:bucket a

package players_test

// The first verification code of a player account: a second sign-up, and a
// mail server that does not answer.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/middleware"
	"github.com/automoto/gg-scale/internal/players"
)

// modeMailer delivers, fails at once, or does not answer until the request ends.
type modeMailer struct {
	mailer.Recorder
	mu   sync.Mutex
	mode string
}

func (m *modeMailer) set(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mode = mode
}

func (m *modeMailer) Send(ctx context.Context, msg mailer.Message) error {
	m.mu.Lock()
	mode := m.mode
	m.mu.Unlock()
	switch mode {
	case "refuse":
		return errors.New("smtp: 451")
	case "hang":
		<-ctx.Done()
		return ctx.Err()
	default:
		return m.Recorder.Send(ctx, msg)
	}
}

type verifySite struct {
	url  string
	raw  *pgxpool.Pool
	mail *modeMailer
}

func startVerifySite(t *testing.T) verifySite {
	t.Helper()
	pool, raw := startPlayersDB(t)
	mail := &modeMailer{}
	root := chi.NewRouter()
	// The deadline of the production router, with a shorter time.
	root.Use(middleware.NewRequestDeadline(5 * time.Second))
	root.Mount("/v1/players", players.New(players.Deps{
		Pool: pool, Mailer: mail, MailFrom: "noreply@test", Config: players.Config{Mount: true},
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return verifySite{url: srv.URL, raw: raw, mail: mail}
}

func (s verifySite) signUp(t *testing.T) (*http.Client, string) {
	t.Helper()
	c := newBrowser(t)
	csrf := primeCSRF(t, c, s.url)
	form := loginForm(codeAccountEmail, csrf)
	resp, body := tfPostForm(t, c, s.url+accountBasePath+"/signup", form)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))
	return c, csrf
}

func (s verifySite) endCooldown(t *testing.T) {
	t.Helper()
	_, err := s.raw.Exec(context.Background(),
		`UPDATE player_accounts SET email_verification_last_sent_at = now() - interval '5 minutes' WHERE email = $1`, codeAccountEmail)
	require.NoError(t, err)
}

func (s verifySite) lastCode(t *testing.T) string {
	t.Helper()
	sent := s.mail.Snapshot()
	require.NotEmpty(t, sent)
	m := mailedCode.FindStringSubmatch(sent[len(sent)-1].Body)
	require.Len(t, m, 2, "the last mail has no code")
	return m[1]
}

func (s verifySite) typeCode(t *testing.T, c *http.Client, csrf, code string) int {
	t.Helper()
	resp, _ := tfPostForm(t, c, s.url+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {code}})
	return resp.StatusCode
}

func TestSignup_should_say_where_the_code_works_when_a_person_signs_up_again(t *testing.T) {
	s := startVerifySite(t)
	s.signUp(t)
	s.endCooldown(t)

	s.signUp(t)

	sent := s.mail.Snapshot()
	require.Len(t, sent, 2, "the second sign-up mails the owner")
	assert.Contains(t, sent[1].Body, "Log in with the password of your first sign-up")
}

func TestSignup_should_mail_a_code_that_works_after_a_login_when_a_person_signs_up_again(t *testing.T) {
	s := startVerifySite(t)
	s.signUp(t)
	s.endCooldown(t)
	c, csrf := s.signUp(t)

	tfPostForm(t, c, s.url+accountBasePath+"/login", loginForm(codeAccountEmail, csrf))

	assert.Equal(t, http.StatusSeeOther, s.typeCode(t, c, csrf, s.lastCode(t)))
}

func oldCodeAfterFailedResend(t *testing.T, mode string) int {
	t.Helper()
	s := startVerifySite(t)
	c, csrf := s.signUp(t)
	code := s.lastCode(t)
	s.endCooldown(t)
	s.mail.set(mode)
	resp, _ := tfPostForm(t, c, s.url+accountBasePath+"/verify/resend", url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	// The late part of the request, after the deadline answered.
	time.Sleep(500 * time.Millisecond)
	require.Len(t, s.mail.Snapshot(), 1, "no second code reached the person")
	return s.typeCode(t, c, csrf, code)
}

func TestResend_should_keep_the_old_code_when_the_mail_server_does_not_answer(t *testing.T) {
	assert.Equal(t, http.StatusSeeOther, oldCodeAfterFailedResend(t, "hang"))
}

// Control: the mail server refuses at once.
func TestResend_control_should_keep_the_old_code_when_the_mail_server_refuses(t *testing.T) {
	assert.Equal(t, http.StatusSeeOther, oldCodeAfterFailedResend(t, "refuse"))
}
