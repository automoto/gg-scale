package controlpanel_test

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
)

var (
	csrfKeyA      = []byte("0123456789abcdef0123456789abcdef")
	csrfKeyB      = []byte("fedcba9876543210fedcba9876543210")
	csrfCreatedAt = time.Date(2026, 12, 30, 10, 0, 0, 123456000, time.UTC)
)

func refreshHash(cookie string) []byte {
	h := sha256.Sum256([]byte(cookie))
	return h[:]
}

func TestCSRFToken_should_differ_for_two_sessions(t *testing.T) {
	// Arrange
	a := controlpanel.CSRFToken(csrfKeyA, 1, csrfCreatedAt, refreshHash("a"))

	// Act
	b := controlpanel.CSRFToken(csrfKeyA, 2, csrfCreatedAt, refreshHash("b"))

	// Assert
	assert.NotEqual(t, a, b)
}

func TestCSRFToken_should_differ_for_another_key(t *testing.T) {
	// Arrange
	a := controlpanel.CSRFToken(csrfKeyA, 1, csrfCreatedAt, refreshHash("a"))

	// Act
	b := controlpanel.CSRFToken(csrfKeyB, 1, csrfCreatedAt, refreshHash("a"))

	// Assert
	assert.NotEqual(t, a, b)
}

func TestCSRFToken_should_be_the_same_for_the_same_session_and_key(t *testing.T) {
	// Arrange: two hosts, or one host before and after a restart, read the
	// same row. The time zone of the read does not change the token.
	first := controlpanel.CSRFToken(csrfKeyA, 7, csrfCreatedAt, refreshHash("s"))

	// Act
	second := controlpanel.CSRFToken(append([]byte(nil), csrfKeyA...), 7, csrfCreatedAt.In(time.FixedZone("x", 3600)), refreshHash("s"))

	// Assert
	assert.Equal(t, first, second)
}

func TestCSRFToken_should_differ_for_each_field_of_the_session(t *testing.T) {
	// Arrange
	base := controlpanel.CSRFToken(csrfKeyA, 1, csrfCreatedAt, refreshHash("a"))

	// Act
	got := []string{
		controlpanel.CSRFToken(csrfKeyA, 2, csrfCreatedAt, refreshHash("a")),
		controlpanel.CSRFToken(csrfKeyA, 1, csrfCreatedAt.Add(time.Microsecond), refreshHash("a")),
		controlpanel.CSRFToken(csrfKeyA, 1, csrfCreatedAt, refreshHash("b")),
	}

	// Assert
	assert.NotContains(t, got, base)
}

func TestCSRFToken_should_give_no_token_for_a_key_of_the_wrong_size(t *testing.T) {
	// Act
	got := controlpanel.CSRFToken([]byte("short"), 1, csrfCreatedAt, refreshHash("a"))

	// Assert
	assert.Empty(t, got)
}

// No query reads or writes csrf_secret: the token is computed, and the
// column is cleared and dropped in a later release.
func TestQueries_should_not_use_the_stored_csrf_secret(t *testing.T) {
	// Arrange
	var users []string
	for _, dir := range []string{"../db/queries", "../db/sqlc"} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.Name() == "models.go" {
				continue
			}
			// Act
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			require.NoError(t, err)
			if strings.Contains(string(data), "csrf_secret") {
				users = append(users, e.Name())
			}
		}
	}

	// Assert
	assert.Empty(t, users)
}
