package controlpanel

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

func TestEmitBootstrapToken_writes_token_to_file(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "bootstrap.token")
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))

	err := emitBootstrapToken("testtoken123", config.BootstrapTokenOutputFile, tokenFile, logger, &bytes.Buffer{})
	require.NoError(t, err)

	content, err := os.ReadFile(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, "testtoken123\n", string(content))
}

func TestEmitBootstrapToken_file_has_owner_only_permissions(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "bootstrap.token")
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputFile, tokenFile, logger, &bytes.Buffer{}))

	info, err := os.Stat(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestEmitBootstrapToken_token_absent_from_log_when_file_set(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "bootstrap.token")
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputFile, tokenFile, logger, &bytes.Buffer{}))

	assert.NotContains(t, logBuf.String(), "testtoken123")
	assert.Contains(t, logBuf.String(), tokenFile)
}

func TestEmitBootstrapToken_should_write_nothing_to_stderr_when_output_is_file(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "bootstrap.token")
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	var out bytes.Buffer

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputFile, tokenFile, logger, &out))

	assert.Empty(t, out.String())
}

func TestEmitBootstrapToken_should_refuse_file_output_with_no_path(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	var out bytes.Buffer

	err := emitBootstrapToken("testtoken123", config.BootstrapTokenOutputFile, "", logger, &out)

	assert.ErrorContains(t, err, "CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE")
}

func TestEmitBootstrapToken_should_refuse_an_unknown_output(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	var out bytes.Buffer

	err := emitBootstrapToken("testtoken123", "stderr", "", logger, &out)

	assert.ErrorContains(t, err, "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT")
}

func TestEmitBootstrapToken_log_output_writes_token_to_writer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	var out bytes.Buffer

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputLog, "", logger, &out))

	assert.Contains(t, out.String(), "testtoken123")
}

func TestEmitBootstrapToken_log_output_keeps_token_out_of_the_log_record(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputLog, "", logger, &bytes.Buffer{}))

	assert.NotContains(t, logBuf.String(), "testtoken123")
}

func TestEmitBootstrapToken_log_output_should_warn(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputLog, "", logger, &bytes.Buffer{}))

	assert.Contains(t, logBuf.String(), "level=WARN")
}

func TestEmitBootstrapToken_log_output_warning_should_name_the_file_output(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	require.NoError(t, emitBootstrapToken("testtoken123", config.BootstrapTokenOutputLog, "", logger, &bytes.Buffer{}))

	assert.Contains(t, logBuf.String(), "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file")
}
