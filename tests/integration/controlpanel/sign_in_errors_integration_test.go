//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogin_should_not_blame_the_password_when_the_database_fails(t *testing.T) {
	s := startSSOPanel(t)
	createVerifiedUser(t, s.raw, "owner@example.com")
	_, err := s.raw.Exec(t.Context(), `ALTER TABLE control_panel_users RENAME TO control_panel_users_gone`)
	require.NoError(t, err)

	resp, body := tfPostForm(t, newBrowser(t), s.url+"/v1/control-panel/login", loginForm("owner@example.com"))

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "Invalid email or password")
}

func TestPasswordChange_length(t *testing.T) {
	for name, tc := range map[string]struct{ length, want int }{
		"should accept 72 bytes": {72, http.StatusSeeOther},
		"should refuse 73 bytes": {73, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			s := startSSOPanel(t)
			userID := createVerifiedUser(t, s.raw, "owner@example.com")
			browser, csrf := s.passwordSession(t, "owner@example.com", userID)

			resp, body := tfPostForm(t, browser, s.url+"/v1/control-panel/account/password", url.Values{
				"_csrf": {csrf}, "current_password": {tfTestPassword}, "new_password": {strings.Repeat("a", tc.length)},
			})

			assert.Equal(t, tc.want, resp.StatusCode, body)
		})
	}
}
