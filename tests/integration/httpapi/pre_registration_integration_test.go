//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
)

// latestVerifyCode returns the code from the most recent verification email,
// skipping any "account exists" notice that carries no code.
func latestVerifyCode(t *testing.T, rec *mailer.Recorder) string {
	t.Helper()
	for i := len(rec.Sent) - 1; i >= 0; i-- {
		if strings.Contains(rec.Sent[i].Body, "code is ") {
			return extractVerifyToken(t, rec.Sent[i].Body)
		}
	}
	t.Fatalf("no verification code email found in %d messages", len(rec.Sent))
	return ""
}

// AUTH-1: an attacker who pre-registers a victim's email must not keep their
// password once the victim signs up and verifies.
func TestAuthSignup_should_refuse_first_password_after_second_signup_and_verify(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "prehijack")
	srv, rec := newFullStackServer(t, c)
	email := "victim@example.test"
	attackerPW, victimPW := "attacker-password-1", "victim-password-2"

	// 1. Attacker pre-registers the victim's email.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "prehijack",
		map[string]string{"email": email, "password": attackerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// 2. The victim signs up later with their own password.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "prehijack",
		map[string]string{"email": email, "password": victimPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// 3. The victim verifies with the newest code.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "prehijack",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// 4. The attacker's password must not work; the victim's must.
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "prehijack", email, attackerPW),
		"attacker's pre-registered password still logs in")
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "prehijack", email, victimPW),
		"victim cannot log in with their own password")
}

// A duplicate signup for an already-verified account must never change its
// password — otherwise anyone could reset a real account to a chosen password.
func TestAuthSignup_should_not_overwrite_a_verified_account_password(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "verified-keep")
	srv, rec := newFullStackServer(t, c)
	email := "owner@example.test"
	ownerPW, attackerPW := "owner-password-1", "attacker-password-2"

	signupVerifiedPlayer(t, srv.URL, "verified-keep", rec, email, ownerPW)
	before := len(rec.Sent)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "verified-keep",
		map[string]string{"email": email, "password": attackerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// Any mail sent after the duplicate signup is a notice, never a code.
	for _, m := range rec.Sent[before:] {
		assert.NotContains(t, m.Body, "code is ", "duplicate signup on a verified account mailed a verification code")
	}
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "verified-keep", email, attackerPW),
		"attacker overwrote a verified account's password")
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "verified-keep", email, ownerPW),
		"owner can no longer log in after a duplicate signup")
}

// Refreshing an existing unverified row must not consume a second quota slot.
func TestAuthSignup_should_not_consume_a_second_slot_on_duplicate_unverified_signup(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "slot-once")
	srv, _ := newFullStackServer(t, c)
	email := "dup@example.test"

	for _, pw := range []string{"first-password-1", "second-password-2"} {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "slot-once",
			map[string]string{"email": email, "password": pw})
		require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	}

	var players, slots int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM project_players WHERE email = $1`, email).Scan(&players))
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_count FROM tenants WHERE id = $1`, tenantID).Scan(&slots))
	assert.Equal(t, []int{1, 1}, []int{players, slots}, "duplicate unverified signup created a second row or slot")
}
