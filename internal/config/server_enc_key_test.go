package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

func TestValidate_should_refuse_production_with_no_server_enc_key(t *testing.T) {
	// Arrange
	c := baseProd()
	c.ServerEncKey = ""

	// Act
	err := c.Validate()

	// Assert
	assert.ErrorContains(t, err, "SERVER_ENC_KEY must be set in production")
}

func TestValidate_should_accept_no_server_enc_key_outside_production(t *testing.T) {
	// Arrange
	c := baseProd()
	c.Env = "dev"
	c.AllowInsecureDevBind = true
	c.ServerEncKey = ""

	// Act
	err := c.Validate()

	// Assert
	assert.NoError(t, err)
}

func TestValidate_should_refuse_a_previous_server_enc_key_with_no_server_enc_key(t *testing.T) {
	// Arrange
	c := baseProd()
	c.Env = "dev"
	c.AllowInsecureDevBind = true
	c.ServerEncKey = ""
	c.ServerEncKeyPrevious = strings.Repeat("cd", 32)

	// Act
	err := c.Validate()

	// Assert
	assert.ErrorContains(t, err, "SERVER_ENC_KEY_PREVIOUS is set but SERVER_ENC_KEY is not")
}

func TestLoad_should_refuse_a_server_enc_key_that_is_not_32_bytes_of_hex(t *testing.T) {
	cases := []struct {
		name     string
		variable string
		value    string
	}{
		{name: "should_reject_non_hex", variable: "SERVER_ENC_KEY", value: "not-hex-at-all"},
		{name: "should_reject_short_key", variable: "SERVER_ENC_KEY", value: "abcd1234"},
		{name: "should_reject_long_key", variable: "SERVER_ENC_KEY", value: strings.Repeat("ab", 33)},
		{name: "should_reject_short_previous_key", variable: "SERVER_ENC_KEY_PREVIOUS", value: "abcd1234"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange
			devEnv(t)
			t.Setenv("DATABASE_URL", "postgres://localhost/test")
			t.Setenv("SERVER_ENC_KEY", strings.Repeat("ab", 32))
			t.Setenv(c.variable, c.value)

			// Act
			_, err := config.Load()

			// Assert
			assert.ErrorContains(t, err, c.variable+":")
		})
	}
}

func TestLoad_should_not_put_the_server_enc_key_in_the_error(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	key := strings.Repeat("ab", 33)
	t.Setenv("SERVER_ENC_KEY", key)

	// Act
	_, err := config.Load()

	// Assert
	assert.NotContains(t, err.Error(), key)
}

func TestLoad_should_read_the_server_enc_key_from_its_file(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	key := strings.Repeat("ab", 32)
	path := filepath.Join(t.TempDir(), "server-enc-key")
	require.NoError(t, os.WriteFile(path, []byte(key+"\n"), 0o600))
	t.Setenv("SERVER_ENC_KEY_FILE", path)

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t, key, cfg.ServerEncKey)
}

func TestLoad_should_read_the_previous_server_enc_key(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("SERVER_ENC_KEY", strings.Repeat("ab", 32))
	previous := strings.Repeat("cd", 32)
	t.Setenv("SERVER_ENC_KEY_PREVIOUS", previous)

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t, previous, cfg.ServerEncKeyPrevious)
}

func TestValidate_should_not_put_a_character_of_a_bad_server_enc_key_in_the_error(t *testing.T) {
	// Arrange
	c := baseProd()
	c.ServerEncKey = strings.Repeat("zq", 32)

	// Act
	err := c.Validate()

	// Assert
	assert.EqualError(t, err, "SERVER_ENC_KEY: must be 64 hex characters (32 bytes)")
}
