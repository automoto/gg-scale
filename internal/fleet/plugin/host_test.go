package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaunchConfigBinaryPathDefaultsToEtcGgscalePlugins(t *testing.T) {
	cfg := LaunchConfig{Name: "ovh"}

	got := cfg.BinaryPath()

	assert.Equal(t, "/etc/ggscale/plugins/ggscale-fleet-ovh", got)
}

func TestLaunchConfigBinaryPathHonoursDir(t *testing.T) {
	cfg := LaunchConfig{Dir: "/opt/plugins", Name: "ovh"}

	got := cfg.BinaryPath()

	assert.Equal(t, "/opt/plugins/ggscale-fleet-ovh", got)
}

func TestValidPluginName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{"simple", "ovh", true},
		{"with_underscore", "my_plugin", true},
		{"with_hyphen", "my-plugin", true},
		{"digit_in_middle", "ovh1", true},
		{"starts_with_digit", "1ovh", true},
		{"empty", "", false},
		{"uppercase_rejected", "OVH", false},
		{"path_traversal_dotdot", "../etc/passwd", false},
		{"path_separator", "etc/passwd", false},
		{"leading_hyphen", "-x", false},
		{"leading_underscore", "_x", false},
		{"spaces", "ovh plugin", false},
		{"too_long", "a234567890123456789012345678901234567890123456789012345678901234x", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := validPluginName.MatchString(tc.input)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCommandEnv_should_drop_an_extra_value_whose_name_looks_like_a_secret(t *testing.T) {
	cfg := LaunchConfig{Env: []string{"PLUGIN_TOKEN=t"}}

	assert.NotContains(t, cfg.CommandEnv(), "PLUGIN_TOKEN=t")
}

func TestCommandEnv_should_pass_a_secret_value_that_the_host_names(t *testing.T) {
	cfg := LaunchConfig{SecretEnv: []string{"K3S_SA_TOKEN=t"}}

	assert.Contains(t, cfg.CommandEnv(), "K3S_SA_TOKEN=t")
}

func TestCommandEnv_should_not_pass_the_environment_of_the_host(t *testing.T) {
	t.Setenv("JWT_SIGNING_KEY", "host-key")

	assert.NotContains(t, LaunchConfig{}.CommandEnv(), "JWT_SIGNING_KEY=host-key")
}

func TestLaunchRejectsInvalidPluginName(t *testing.T) {
	_, err := Launch(LaunchConfig{Dir: t.TempDir(), Name: "../escape"})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid plugin name")
}

func TestVerifyPluginPathRejectsWritableDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o777))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	bin := filepath.Join(dir, "ggscale-fleet-ovh")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))

	err := verifyPluginPath(bin)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "group/world writable")
}

func TestVerifyPluginPathRejectsSymlinkedBinary(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755))
	link := filepath.Join(dir, "ggscale-fleet-ovh")
	require.NoError(t, os.Symlink(target, link))

	err := verifyPluginPath(link)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")
}

func TestPluginCloseIsNilSafe(t *testing.T) {
	var p *Plugin

	assert.NoError(t, p.Close())
}

func TestStartError_should_print_only_the_cause(t *testing.T) {
	err := startFailure("agones", "AGONES_PROJECT_ISOLATION must be set", errors.New("Unrecognized remote plugin message"))

	assert.Equal(t, `fleet plugin "agones" stopped at start: AGONES_PROJECT_ISOLATION must be set`, err.Error())
}

func TestStartError_should_keep_the_connect_error_reachable(t *testing.T) {
	connect := errors.New("Unrecognized remote plugin message")

	err := startFailure("agones", "cause", connect)

	assert.ErrorIs(t, err, connect)
}

func TestStartError_should_keep_the_connect_text_when_there_is_no_cause(t *testing.T) {
	err := startFailure("agones", "", errors.New("Unrecognized remote plugin message"))

	assert.Equal(t, `fleet plugin "agones": connect: Unrecognized remote plugin message`, err.Error())
}
