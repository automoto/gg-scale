package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudAgentDockerfileExposesGoOnDefaultPath(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, ".cursor", "Dockerfile"))
	require.NoError(t, err)

	found := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.Contains(line, "/usr/local/bin/go") {
			continue
		}
		if strings.Contains(line, "golangci-lint") {
			continue
		}
		found = true
		break
	}

	assert.True(t, found, "Dockerfile must put go on /usr/local/bin; Cloud Agent install does not inherit image ENV PATH")
}

func TestCloudAgentDockerfileDoesNotCopyRepository(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, ".cursor", "Dockerfile"))
	require.NoError(t, err)

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "COPY ") {
			continue
		}
		assert.Contains(t, line, "--from=", line)
	}
}

func TestCloudAgentInstallIsIdempotent(t *testing.T) {
	repoDir := t.TempDir()
	cursorDir := filepath.Join(repoDir, ".cursor")
	require.NoError(t, os.Mkdir(cursorDir, 0o755))
	copyFile(t, repoPath(t, ".cursor", "install.sh"), filepath.Join(cursorDir, "install.sh"), 0o755)
	copyFile(t, repoPath(t, ".env.example"), filepath.Join(repoDir, ".env.example"), 0o644)

	binDir := t.TempDir()
	goLog := filepath.Join(repoDir, "go.log")
	writeExecutable(t, filepath.Join(binDir, "go"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CLOUD_AGENT_GO_LOG\"\n")

	for range 2 {
		cmd := exec.Command("/bin/bash", filepath.Join(cursorDir, "install.sh"))
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "CLOUD_AGENT_GO_LOG="+goLog)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
	}

	environment, err := os.ReadFile(filepath.Join(repoDir, ".env"))
	require.NoError(t, err)
	environmentExample, err := os.ReadFile(filepath.Join(repoDir, ".env.example"))
	require.NoError(t, err)
	assert.Equal(t, environmentExample, environment)

	goCalls, err := os.ReadFile(goLog)
	require.NoError(t, err)
	assert.Equal(t, "mod download\nbuild ./...\nmod download\nbuild ./...\n", string(goCalls))
}

func TestCloudAgentStartAvoidsWorldWritablePaths(t *testing.T) {
	for _, name := range []string{
		filepath.Join(".cursor", "start.sh"),
		filepath.Join("scripts", "bootstrap-token.sh"),
	} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(repoPath(t, name))
			require.NoError(t, err)
			script := string(data)

			for _, forbidden := range []string{"chmod 666", "chmod 0777"} {
				assert.NotContains(t, script, forbidden)
			}
		})
	}
}

func TestBootstrapTokenScriptPrintsReadableFile(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)
	tokenFile := filepath.Join(repoDir, "data", "bootstrap.token")
	require.NoError(t, os.Mkdir(filepath.Join(repoDir, "data"), 0o755))
	require.NoError(t, os.WriteFile(tokenFile, []byte("secret\n"), 0o600))

	output := runBootstrapTokenScript(t, repoDir, nil)

	assert.Equal(t, "secret\n", output)
	info, err := os.Stat(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	_, statErr := os.Stat(filepath.Join(repoDir, "sudo.log"))
	assert.Error(t, statErr)
}

func TestBootstrapTokenScriptUsesSudoCatWhenUnreadable(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)
	tokenFile := filepath.Join(repoDir, "data", "bootstrap.token")
	require.NoError(t, os.Mkdir(filepath.Join(repoDir, "data"), 0o755))
	require.NoError(t, os.WriteFile(tokenFile, []byte("secret\n"), 0o000))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "sudo-cat-source"), []byte("secret\n"), 0o600))

	output := runBootstrapTokenScript(t, repoDir, map[string]string{
		"SUDO_CAT_SOURCE": filepath.Join(repoDir, "sudo-cat-source"),
	})

	assert.Equal(t, "secret\n", output)
	info, err := os.Stat(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o000), info.Mode().Perm())
	sudoCalls, err := os.ReadFile(filepath.Join(repoDir, "sudo.log"))
	require.NoError(t, err)
	assert.Contains(t, string(sudoCalls), "cat ./data/bootstrap.token")
	assert.NotContains(t, string(sudoCalls), "chown")
}

func TestBootstrapTokenScriptReportsMissingFile(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)

	output, err := runBootstrapTokenScriptResult(t, repoDir, map[string]string{
		"BOOTSTRAP_TOKEN_WAIT": "0",
	})

	require.Error(t, err)
	assert.Contains(t, output, "make up")
}

func TestBootstrapTokenScriptReportsLogOutputFromEnvironment(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)

	output, err := runBootstrapTokenScriptResult(t, repoDir, map[string]string{
		"CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT": "log",
	})

	require.Error(t, err)
	assert.Contains(t, output, "docker compose logs ggscale-server")
}

func TestBootstrapTokenScriptReportsLogOutputFromEnvFile(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".env"),
		[]byte("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file\nCONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=\"log\"\n"), 0o600))

	output, err := runBootstrapTokenScriptResult(t, repoDir, nil)

	require.Error(t, err)
	assert.Contains(t, output, "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log")
}

// The script reads .env as Compose does (checked with docker compose config).
func TestBootstrapTokenScriptReadsEnvFileLikeCompose(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		wantLog bool
	}{
		{name: "comment after the value", line: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log # tokens in logs", wantLog: true},
		{name: "export in front", line: "export CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log", wantLog: true},
		{name: "double quotes", line: `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT="log"`, wantLog: true},
		{name: "single quotes", line: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT='log'", wantLog: true},
		{name: "double quotes and a comment", line: `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT="log" # c`, wantLog: true},
		{name: "spaces around the equals sign", line: "  CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT = log  ", wantLog: true},
		{name: "hash with no space before it is part of the value", line: "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log#x", wantLog: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := setupBootstrapTokenRepo(t)
			require.NoError(t, os.Mkdir(filepath.Join(repoDir, "data"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repoDir, "data", "bootstrap.token"), []byte("secret\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".env"), []byte(tc.line+"\n"), 0o600))

			output, _ := runBootstrapTokenScriptResult(t, repoDir, nil)

			assert.Equal(t, tc.wantLog, strings.Contains(output, "docker compose logs ggscale-server"), output)
		})
	}
}

// Compose takes a shell value that is set but empty over .env.
func TestBootstrapTokenScriptPrefersEmptyEnvironmentOverEnvFile(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(repoDir, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "data", "bootstrap.token"), []byte("secret\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".env"),
		[]byte("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log\n"), 0o600))

	output := runBootstrapTokenScript(t, repoDir, map[string]string{
		"CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT": "",
	})

	assert.Equal(t, "secret\n", output)
}

func TestBootstrapTokenScriptPrefersEnvironmentOverEnvFile(t *testing.T) {
	repoDir := setupBootstrapTokenRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(repoDir, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "data", "bootstrap.token"), []byte("secret\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".env"),
		[]byte("CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log\n"), 0o600))

	output := runBootstrapTokenScript(t, repoDir, map[string]string{
		"CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT": "file",
	})

	assert.Equal(t, "secret\n", output)
}

// The server does not start with the log output and a file path, so only the
// file output may get the default path in the compose stack.
func TestComposeLogOutputHasNoDefaultTokenFile(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "compose", "bootstrap-token", "log.env"))
	require.NoError(t, err)

	assert.NotContains(t, string(data), "/run/ggscale")
}

// Through the include of compose/full.yml, Compose fills a ${...} in an env
// file from the shell only, not from the root .env, so a token file path set
// in .env was lost there.
func TestComposeTokenEnvFilesHaveNoInterpolation(t *testing.T) {
	for _, name := range []string{"file.env", "log.env"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(repoPath(t, "compose", "bootstrap-token", name))
			require.NoError(t, err)

			assert.NotContains(t, string(data), "${")
		})
	}
}

// With no default path, a compose user who sets nothing gets the token in the logs.
func TestComposeFileOutputKeepsTheDefaultTokenFile(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "compose", "bootstrap-token", "file.env"))
	require.NoError(t, err)

	assert.Contains(t, string(data), "\nCONTROL_PANEL_BOOTSTRAP_TOKEN_FILE=/run/ggscale/bootstrap.token\n")
}

// Text check only. Without this entry, a path and the log output give the
// server only the path, and it selects file with no message.
func TestComposePassesTheTokenOutputToTheServer(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "docker-compose.yml"))
	require.NoError(t, err)

	assert.Contains(t, string(data), "\n      - CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=${CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT:-}\n")
}

// Text check only: make test can run with no Docker, so it cannot call docker compose config.
func TestComposeLetsASetTokenFileWinOverTheEnvFileDefault(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "docker-compose.yml"))
	require.NoError(t, err)

	assert.Contains(t, string(data), `- "${CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE:+CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE=}${CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE:-CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=${CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT:-}}"`)
}

// Text check only. The UI stack sets a token file path, so it must also set
// the file output: a log output in .env then cannot stop its server.
func TestUIComposeSetsTheFileOutputWithItsTokenFile(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "tests", "ui", "compose.yml"))
	require.NoError(t, err)

	assert.Contains(t, string(data), "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT: file\n      CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE: /tmp/ggscale-bootstrap.token")
}

// Text check only: make test can run with no Docker, so it cannot call docker compose config.
func TestComposeSelectsTokenFileSettingsByOutput(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, "docker-compose.yml"))
	require.NoError(t, err)

	assert.Contains(t, string(data), "env_file: ./compose/bootstrap-token/${CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT:-file}.env\n")
}

func TestCloudAgentStartLeavesTokenOwnedByServer(t *testing.T) {
	data, err := os.ReadFile(repoPath(t, ".cursor", "start.sh"))
	require.NoError(t, err)
	script := string(data)

	assert.Contains(t, script, `install -d -m 0755 -o "$SERVER_UID" -g "$SERVER_GID" data`)
	assert.NotContains(t, script, "bootstrap-token.sh")
}

func repoPath(t *testing.T, elements ...string) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(append([]string{filepath.Dir(filename), ".."}, elements...)...)
}

func copyFile(t *testing.T, source, destination string, mode os.FileMode) {
	t.Helper()
	contents, err := os.ReadFile(source)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(destination, contents, mode))
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o755))
}

func setupBootstrapTokenRepo(t *testing.T) string {
	t.Helper()
	repoDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repoDir, "scripts"), 0o755))
	copyFile(t, repoPath(t, "scripts", "bootstrap-token.sh"), filepath.Join(repoDir, "scripts", "bootstrap-token.sh"), 0o755)
	writeExecutable(t, filepath.Join(repoDir, "sudo"), `#!/bin/sh
printf '%s\n' "$*" >> "$SUDO_LOG"
if [ "$1" = "cat" ] && [ -n "$SUDO_CAT_SOURCE" ]; then
  cat "$SUDO_CAT_SOURCE"
  exit $?
fi
exec "$@"
`)
	return repoDir
}

func runBootstrapTokenScript(t *testing.T, repoDir string, extraEnv map[string]string, args ...string) string {
	t.Helper()
	output, err := runBootstrapTokenScriptResult(t, repoDir, extraEnv, args...)
	require.NoError(t, err, output)
	return output
}

func runBootstrapTokenScriptResult(t *testing.T, repoDir string, extraEnv map[string]string, args ...string) (string, error) {
	t.Helper()
	cmdArgs := append([]string{filepath.Join(repoDir, "scripts", "bootstrap-token.sh")}, args...)
	cmd := exec.Command("/bin/bash", cmdArgs...)
	cmd.Dir = repoDir
	// The output of the caller's shell must not change the result: only
	// extraEnv may set it.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=")
	})
	env = append(env,
		"PATH="+repoDir+":"+os.Getenv("PATH"),
		"SUDO_LOG="+filepath.Join(repoDir, "sudo.log"),
	)
	for key, value := range extraEnv {
		env = append(env, key+"="+value)
	}
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	return string(output), err
}
