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

func TestValidate_should_refuse_a_server_enc_key_that_equals_another_key(t *testing.T) {
	key := strings.Repeat("ab", 32)
	cases := []struct {
		name    string
		arrange func(c *config.Config)
		want    string
	}{
		{
			name:    "previous_equals_server_enc_key",
			arrange: func(c *config.Config) { c.ServerEncKey = key; c.ServerEncKeyPrevious = strings.ToUpper(key) },
			want:    "SERVER_ENC_KEY_PREVIOUS must differ from SERVER_ENC_KEY",
		},
		{
			name:    "server_enc_key_equals_two_factor_key",
			arrange: func(c *config.Config) { c.ServerEncKey = key; c.TwoFactorEncKey = key },
			want:    "SERVER_ENC_KEY must differ from TWO_FACTOR_ENC_KEY",
		},
		{
			name:    "server_enc_key_equals_credential_key",
			arrange: func(c *config.Config) { c.ServerEncKey = key; c.CredentialEncKey = key },
			want:    "SERVER_ENC_KEY must differ from CREDENTIAL_ENC_KEY",
		},
		{
			name: "previous_equals_two_factor_key",
			arrange: func(c *config.Config) {
				c.ServerEncKeyPrevious = key
				c.TwoFactorEncKey = key
			},
			want: "SERVER_ENC_KEY_PREVIOUS must differ from TWO_FACTOR_ENC_KEY",
		},
		{
			name: "previous_equals_credential_key",
			arrange: func(c *config.Config) {
				c.ServerEncKeyPrevious = key
				c.CredentialEncKey = key
			},
			want: "SERVER_ENC_KEY_PREVIOUS must differ from CREDENTIAL_ENC_KEY",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			c := baseProd()
			tc.arrange(c)

			// Act
			err := c.Validate()

			// Assert
			assert.EqualError(t, err, tc.want)
		})
	}
}

func TestValidate_should_accept_different_server_enc_and_legacy_keys(t *testing.T) {
	// Arrange
	c := baseProd()
	c.ServerEncKeyPrevious = strings.Repeat("cd", 32)
	c.TwoFactorEncKey = strings.Repeat("ef", 32)
	c.CredentialEncKey = strings.Repeat("12", 32)

	// Act
	err := c.Validate()

	// Assert
	assert.NoError(t, err)
}

func TestLoad_should_default_the_secret_conversion_batch_size(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t, 500, cfg.SecretConversionBatchSize)
}

func TestLoad_should_read_the_secret_conversion_batch_size(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("SECRET_CONVERSION_BATCH_SIZE", "7")

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.SecretConversionBatchSize)
}

func TestLoad_should_refuse_a_secret_conversion_batch_size(t *testing.T) {
	cases := []struct {
		name, value, want string
	}{
		{"zero", "0", "SECRET_CONVERSION_BATCH_SIZE: must be a positive integer"},
		{"above_the_limit", "10001", "SECRET_CONVERSION_BATCH_SIZE: must be 10000 or less"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange
			devEnv(t)
			t.Setenv("DATABASE_URL", "postgres://localhost/test")
			t.Setenv("SECRET_CONVERSION_BATCH_SIZE", c.value)

			// Act
			_, err := config.Load()

			// Assert
			assert.ErrorContains(t, err, c.want)
		})
	}
}

func TestLoad_should_not_skip_unreadable_rows_by_default(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.False(t, cfg.SecretConversionSkipUnreadable)
}

func TestLoad_should_read_the_skip_of_unreadable_rows(t *testing.T) {
	// Arrange
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("SECRET_CONVERSION_SKIP_UNREADABLE", "true")

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.True(t, cfg.SecretConversionSkipUnreadable)
}
